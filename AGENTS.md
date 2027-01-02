# tee-node（tee-provider — TEE 子网）

Go 项目，独立 go.mod。基于 **TEE（Trusted Execution Environment）** 的去中心化子网：多 TEE 节点经 **CometBFT** 共识维护状态一致，用 **DKG（阈值签名）+ 代理重加密（Proxy Re-Encryption）+ TEE 远程证明** 提供安全密钥管理与秘密分发。可作任意公链的子网，将链下安全计算、认证服务（Web3Auth）和 API 网关能力带入生态。

> 完整设计见 `Readme.md`（架构 / 合约层 Auth+Gateway / DKG 密钥生命周期 / 部署 / 安全模型）。

## 技术栈
- **Go**（独立 `go.mod`）
- **共识**：`tee-chain/`（CometBFT ABCI 应用、纪元管理、HubCall 主链同步、多链连接、交易管线）
- **密码学**：`pkg/dkg`（kyber 阈值签名）、`pkg/proxy-reenc`（代理重加密）、`pkg/chains`（公链接口抽象）、`pkg/util`
- **GraphQL**：`pkg/api/graphql/`（`gqlgen.yml` 生成；`contractCall` / `contractDryRun` / 秘密管理 / TEE 报告 / 链信息）
- **TEE 远程证明**：Edgeless ego（Intel SGX）/ go-sev-guest（AMD SEV）；Vote Extensions 嵌入证明
- 服务层：Web3Auth（OTP/社交 OAuth/钱包/交易签名）+ API 网关（Token/多供应商 Relay/速率限制/计费）+ 秘密管理

## 目录结构
- `main.go` — 入口
- `tee-chain/` — 侧链/共识核心
- `pkg/` — 密码学与链抽象层（`pkg/storage` 存储、`pkg/crypto` 密钥、`pkg/contract` 合约桥接、`pkg/services/{auth,wallet,crypto,gateway,...}` 服务）
- `pkg/api/graphql/` — GraphQL API（`pkg/api/gateway` 已并入 `pkg/services/gateway/api`）
- `config/` — 配置
- `ext/` — 扩展
- `tools/` `tools.go` `sdkgen` — 工具与 SDK 生成
- `hack/` — 运维脚本；`docs/` — 文档
- `Dockerfile` — 容器镜像

## 启动方式
```bash
cd apps/tee-node
export CHAIN_ENV=local            # 主链环境: local / test / main
export GQL_PORT=61000             # GraphQL 端口（c2c 默认指向 :8080；生产 :30118）
export SIDE_CHAIN_PORT=61001       # P2P 端口
export OE_MODE=SIM                # TEE 模式: SIM（开发）/ HW（生产）
# 邮箱（Web3Auth 服务）: SMTP_HOST/PORT/FROM/USER/PASSWORD，MOCK_EMAIL=true 开发模式控制台打印 OTP
# OAuth: GOOGLE/GITHUB/TWITTER_CLIENT_ID/SECRET
# Base 主链（积分充值/提现 relay + BaseBLS 网关，链类型 evm）：
#   RPC 与合约地址全部写死在 config（不接受环境变量覆盖，防止注入非法 RPC/地址）：
#   test: ⚠️ 当前禁用（config/test.go 的 Token/BLS 地址注释中，GetChainConfigs("test") 返回空）。
#         合约重新部署后取消注释恢复：sepolia.base.org + Token 0xC7701fC65125C0a5cdBc760806F8fCf33D2aD2E0 + BaseBLS 0xA063B04Ff5895B36237A358a7369351cF551e156。
#   main: mainnet.base.org（合约未部署，地址空 → 不启用；主网部署后把地址填进 config/main.go 同风格写死）。
#   ⚠️ 公共 RPC 限速，上线前需改成私有节点地址（改代码重新编译）。
#   relay 扫描起点默认用 Token 部署块自动探测（CodeAt 二分），可用 RELAY_FROM_BLOCK_<chainID> 覆盖。
#   Token 地址未设置则不连 Base（config.GetChainConfigs 过滤）；RPC 必须私有节点（公共 RPC 限速）。
#   relay 扫描起点默认用 Token 部署块自动探测（CodeAt 二分），可用 RELAY_FROM_BLOCK_<chainID> 覆盖。
#   hack/node-v2-deploy-docker.sh / hack/node-v2-run.sh 配置节点容器的 docker -e 环境变量。
# LOG_API_TOKEN  /api/logs 日志查询端点 token（供 tee-node-monitor 远程拉取日志；未设置则端点 404 关闭）
# 用户通知（actives 消息中心）: NOTIFY_ENABLED（总开关，默认 true）/ NOTIFY_ACTIVES_URL / NOTIFY_PUSH_SECRET
#   TEE_USAGE_SETTLEMENT_ENABLED — 「Usage settlement」结算通知子开关，**默认 false（暂停）**：
#   结算消息量过大，默认不生成/不推送该类型通知；置 "true" 即恢复发送，无需改代码。
#   仅暂停消息，不影响结算/计费主链路，也不影响 model_offline/restored/listed/delisted 等其它通知。
# ⚠️ 编译/运行必须用 ego 工具链（不能用 go build / go run 调用编译；普通 go 产物无法在 TEE 中运行）
GOCACHE="$HOME/.cache/ego-go-build" ego-go build -o ./hack/build/dsecret ./main.go
ego sign ./hack/build/dsecret      # 签名（TEE 校验，生成 dsecret.sig）
OE_SIMULATION=1 ego run ./hack/build/dsecret
# 一键构建（ego-go build + ego sign + 打 docker 镜像）：./hack/build.sh
# 仅语法/单测检查（不产出 TEE 二进制）：go vet ./... && go test ./...
```

## 与各项目的关系
| 项目 | 关系 |
|------|------|
| **web3auth** | `web3auth/back` 功能已全部迁移到 tee-provider（`services/auth` + `services/wallet`）；`web3auth/src` 前端 SDK 保持不变，API 地址指向 tee-provider |
| **dapp / minishop** | 前端 API 基地址指向 tee-provider 节点（`contractDryRun` 读链） |
| **c2c** | 鉴权（`checkSession`）+ 读取合约经济策略（`c2cFxConfig`） |
| **actives / tee-node-monitor** | 链上数据源（合约调用） |
| **contract-deploy** | 合约部署在目标链上，tee-provider 经 `pkg/chains` 交互 |

## 脚本

脚本按用途分组。以下命令默认在 `apps/tee-node` 下执行（`cd apps/tee-node`）；脚本会按自身位置定位项目根；v2 节点数据目录为 `cache/node{0,1,2}`（`cache/` 被 `.gitignore` 忽略）。

### 构建与代码生成

| 脚本 | 用途 | 用法 |
|------|------|------|
| `hack/build.sh` | 用 ego 工具链编译并签名 TEE 二进制 `dsecret`，同时编译 `sgx-verify-service`，构建并**推送**镜像 `wetee/tee-provider:<YYYY-MM-DD-HH_MM>`，版本写入 `hack/.version`；需 `ego-go`、`docker` 且已登录镜像仓库。 | `./hack/build.sh` |
| `hack/prebuild.sh` | evolve 链路预构建：仅编译 + 签名 `dsecret` / `sgx-verify-service` 到 `hack/build/`，不构建/推送镜像；固定使用 `/opt/ego/bin/ego-go`，可用 `GOCACHE` 覆盖缓存目录。 | `./hack/prebuild.sh` |
| `hack/gen.sh` | 在项目根执行 `go generate ./...`，运行源码里的 `//go:generate` 指令。 | `./hack/gen.sh` |
| `hack/gen_codec.sh` | 为 `tee-chain/runtime/store`、`gov`/`auth`/`gateway`/`batch`/`c2c` 模块与 `pkg/chaintypes` 生成 SCALE codec，并修复 `store/codec_gen.go` 的自引用 import。 | `./hack/gen_codec.sh`（可选 `store` / `gov` / `auth` / `gateway` / `batch` / `c2c` / `all`） |
| `hack/gen_local_contract_abi.sh` | 用 `tools/contractgen` 生成 `gov`/`auth`/`gateway`/`batch`/`c2c` 的 `*_gen.go` 和 `tee-chain/runtime/abis/*.json`，并把 4 个 ABI 同步到 `apps/dapp/public/contract/`；会覆盖已生成文件。 | `./hack/gen_local_contract_abi.sh` |
| `hack/gen_tx_proto.sh` | 在 `pkg/model` 用 `protoc` 生成 `tx.pb.go`（go + vtproto），并复制到 `apps/libos-entry/model/`；需 `protoc`、`protoc-gen-go`、`protoc-gen-go-vtproto`。 | `./hack/gen_tx_proto.sh` |
| `tools/ink-abi-ts-gen/gen.sh` | 把 ink! ABI JSON 生成 TypeScript 类型；生成器缺失或 `main.go` 更新时先 `go build`；不传输出路径时在生成器目录生成 `<abi名>.ts`。 | `(cd tools/ink-abi-ts-gen && ./gen.sh ../../tee-chain/abis/gov.json ./gov.ts)` |

### 本地链初始化

| 脚本 | 用途 | 用法 |
|------|------|------|
| `hack/chain_v2_init.sh` | v2 测试链创世种子：在 `cache/node0/token_chain_data` 直接 `cometbft init`（产物落节点目录，不落 `_chain_init/`）。需 cometbft（建议从 `go.mod` replace 指向的 patched 本地 cometbft `go install ./cmd/cometbft`，带 tee-attestation 补丁，与链上二进制同源）。⚠️ 覆盖 node0 的 genesis/node_key/priv_validator_key 与 priv_validator_state。 | `./hack/chain_v2_init.sh` |
| `hack/chain_v2_gen_node.sh <N>` | v2 测试链追加节点：以 `cache/node0` 的 genesis 为创世，在 `cache/node<N>/token_chain_data` 生成独立 node/validator 密钥（genesis 后置覆盖，保证三节点字节一致）。N=0 会拒绝。⚠️ 覆盖该节点同名 genesis/密钥文件。 | `./hack/chain_v2_gen_node.sh 1`；`./hack/chain_v2_gen_node.sh 2` |

### 节点部署与运行

| 脚本 | 用途 | 用法 |
|------|------|------|
| `hack/node-v2-deploy-docker.sh` | v2 本地三节点（Docker，硬件 SGX）：数据目录 `cache/node{0,1,2}/token_chain_data`，容器 `tee-provider-v2-{0,1,2}`，端口 node0=30150/51/52 + local_tunnel 19000、node1=30153/54/55、node2=30156/57/58（可 `BASE_P2P_PORT` / `LOCAL_TUNNEL_PORT` 覆盖）；镜像取 `hack/.version`。`--fresh` 先清空三节点链数据/密钥 seal 并调用同目录的 `hack/chain_v2_init.sh` + `hack/chain_v2_gen_node.sh` 重新初始化（需 cometbft 在 PATH）。⚠️ `--fresh` 清空 v2 链数据不可逆；⚠️ 多 validator 需先收齐各节点 pub_key 写进 genesis；节点间发现依赖主链 boot peers 或手工写 persistent_peers。 | `./hack/node-v2-deploy-docker.sh`；`./hack/node-v2-deploy-docker.sh 0 1`；`./hack/node-v2-deploy-docker.sh all --fresh`；`./hack/node-v2-deploy-docker.sh 0 --logs` |
| `hack/node-v2-run.sh [节点...] [--no-build]` | 重新编译 + 签名 + 构建镜像（`hack/build.sh`）并重启指定 v2 节点容器（默认 node0），随后跟随日志；`--no-build` 用当前 `hack/.version` 镜像。node0 默认发布 `19000` local_tunnel。⚠️ 覆盖容器并重启节点；Ctrl-C 只退出日志跟随。 | `./hack/node-v2-run.sh`；`./hack/node-v2-run.sh 1 --no-build`；`./hack/node-v2-run.sh all` |
| `hack/node-v2-stop.sh [节点...]` | 停止 `tee-provider-v2-*` 容器（只 stop，不删除容器、不动数据）。 | `./hack/node-v2-stop.sh`；`./hack/node-v2-stop.sh 0 1` |
| `hack/nodeproxy-deploy.sh` | 部署 nodeproxy L7 转发到主网 VPS（computeflux）：**仅支持 NP_ENV=main**（默认；原 test 环境 computefluxtest 已下线，deploy-to-test.sh 与入口包装脚本 nodeproxy-deploy-to-main.sh 均已删除，NP_ENV=test 会报错退出）。**默认开启双域名合并转发、零环境变量**：一台 server、两个 agent 各自建立独立隧道——:8443=api.computeflux.ai→node-01（主 agent）、:443=test-api.computeflux.ai→test-node-01（第二 agent，`deploy-test-agent` 安装到本机：服务 `nodeproxy-agent-test.service`、配置目录 `/etc/nodeproxy-test`、二进制 `/usr/local/bin/proxy-agent-test`——与主 agent 的 `/usr/local/bin/proxy-agent` 独立、部署互不影响；证书由主 CA 签发 CN=test-node-01，回源默认同主 agent、可用 `NP_TEST_LOCAL_TARGET` 改指。第二 agent 命名已全面 extra→test（2026-12-31）：旧服务/目录/二进制（nodeproxy-agent-extra.service、/etc/nodeproxy-extra、proxy-agent-extra）在 `deploy-test-agent` 时自动停止并清理；旧 `NP_EXTRA_*` / `NP_PUBLIC_TLS_EXTRA_*` 环境变量已改名 `NP_TEST_*` / `NP_PUBLIC_TLS_TEST_*`，设置旧名直接报错）；business_tls 为 certs 池按 SNI 自动选证书，第二域名证书取 `hack/ssl/test/<域名>-{fullchain,privkey}.pem`——gitignored 不入库、新机器需自备；`NP_TEST_DOMAIN=""`（显式空值）可关闭合并回单域名。本地暂存 `hack/build/proxy-main/` **按组件拆目录**：`certs/` 为证书母本（`ca.key` 只在这里、不外发），`server/`、`agent-main/`、`agent-test/` 分别是三个组件的完整部署包（binary + certs，deploy-* 命令只从自己目录取件安装，build/ca 时自动拆分同步防漂移）。**各组件独立部署，无链式 deploy 命令**（deploy-server 只装 server，不连带安装任何 agent；误用旧 `deploy` 会报错提示）：server 在 VPS `/etc/nodeproxy-main` + `nodeproxy-server-main.service`；主 agent 在本机 `/etc/nodeproxy-main` + `/usr/local/bin/proxy-agent` + `nodeproxy-agent-main.service`；命令含 build/ca/deploy-server/deploy-main-agent/deploy-test-agent/status/logs/restart/stop（旧名 deploy-agent/deploy-agent-extra 已改名，误用会报错提示新命令）（status/logs/restart/stop 覆盖所有已安装组件，含第二 agent）。隧道信道可切 TCP(yamux)/QUIC(UDP)：server 默认双信道监听（`NP_TUNNEL_UDP=0` 仅 TCP）；**agent 默认 UDP 为主 + TCP 兜底**（agent.env `NP_SERVER_URLS=quic://url,url` 按偏好顺序：排前的优先、拨不通自动落下一个、主信道恢复后下次重连自动接管），`NP_TUNNEL_TRANSPORT=tcp` 切回纯 TCP（旧行为）、`quic-only` 仅 QUIC 无兜底；帧协议两信道一致、旧 agent 不受影响（见 `tools/proxy/design.md` §14） | `./hack/nodeproxy-deploy.sh deploy-server`（agent 另行 `deploy-main-agent` / `deploy-test-agent`；可用 `NP_*` 环境变量覆盖） |
| `hack/sgx-verify-service-deploy.sh` | 编译 `sgx-verify-service`（cgo 链接 `/opt/ego` 的 `liboehostverify`），安装到 `/usr/local/bin`，写 systemd 单元并以 `0.0.0.0:8004` 启动，健康检查并确认日志含 `verifier=eclient`。⚠️ 覆盖系统二进制/unit 并重启服务，需 `sudo`。 | `./hack/sgx-verify-service-deploy.sh` |

### genesis 与运行时

| 脚本 | 用途 | 用法 |
|------|------|------|
| `hack/update-genesis-eth.sh [选项] [ETH地址...]` | 用 `ext/eth2uniaddr` 把 ETH 地址转成 UniAddr，写入节点 genesis 的 `app_state.sudo`；多地址时**只取第一个**。⚠️ 直接修改默认三节点 `cache/node{0,1,2}/token_chain_data/config/genesis.json`，需重启链。 | `./hack/update-genesis-eth.sh 0xAb5801a7D398351b8bE11C439e05C5B3259aeC9B`；`./hack/update-genesis-eth.sh --addresses addrs.txt --nodes cache/node0 cache/node1` |
| `hack/update-genesis-validator.sh <ADDRESS> <PUBKEY> [选项]` / `--from-nodes` | 把 validator 写入节点 genesis 的 `validators` 数组（**整体替换**，所有节点字节一致）；`--power` 默认 10、`--name` 默认空，`-n/--nodes` 指定节点目录（默认三节点 `cache/node{0,1,2}`）。`--from-nodes` 批量模式：从各节点 `priv_validator_key.json` 自动收集 address/pub_key 一次写入全部 validators（name 默认取目录名 nodeN，与位置参数互斥）。⚠️ 两种模式都会整体替换 `validators`，且 `--power` 以字符串写入（CometBFT 标准字段为数字，现有链惯例如此）；改前备份，改后重启链。 | `./hack/update-genesis-validator.sh 79F5D697DB70EA1C76A5C1ED988A8A3D033535D7 XiBiWNpiWaxoFSGHdXeQIR9uzqK1QNZd0pGhMQJofRw=`；`./hack/update-genesis-validator.sh --from-nodes --nodes /path/node0 /path/node1 /path/node2` |
| `hack/update-genesis-wasm.sh [节点目录...]` | 用 TinyGo 编译 `tee-chain/runtime/wasm/runtime/runtime.wasm`，base64 写入各节点 genesis 的 `app_state.runtime.wasm`，并把 `runtime.wasm`/`.gz` 复制到节点数据目录。⚠️ 覆盖 genesis 与数据目录，默认三节点 `cache/node{0,1,2}`，改后需重启链。 | `./hack/update-genesis-wasm.sh`；`./hack/update-genesis-wasm.sh cache/node0` |
| `hack/update-runtime-wasm.sh [选项]` | 升级本地 v2 测试链 runtime wasm：编译 `ext/runtimeupgrade` 与 WASM（可用 `--no-build` 跳过），读取 `NativeVersion` 校验版本，经 GraphQL 提交 `gov.RuntimeUpgrade` 并等终态；默认 GQL `http://localhost:30152`（本地 node0）；选项 `--wasm`、`--version-src`、`--gql`、`--desc`、`--no-wait`。⚠️ 只用于本地 v2 测试链，`SUDO_MNEMONIC` 从 `cache/.env` 或环境变量读取，不读 `hack/.env`。 | `SUDO_MNEMONIC="word1 word2 ... word12" ./hack/update-runtime-wasm.sh`；`./hack/update-runtime-wasm.sh --no-build --wasm tee-chain/runtime/wasm/runtime/runtime.wasm.gz` |

### EVM 合约

| 脚本 | 用途 | 用法 |
|------|------|------|
| `hack/evm/contract.sh [build\|deploy\|all]` | `build`/`compile`：用 Hardhat 编译 `Token`/`Subnet`/`BLS` 并用 `abigen` 生成 Go binding 到 `pkg/chains/evm/bindings/`；`deploy`：部署到 Polkadot testnet；`all` = build + deploy。⚠️ `deploy`/`all` 会上链部署合约。 | `./hack/evm/contract.sh build`；`./hack/evm/contract.sh deploy`；`./hack/evm/contract.sh all` |
| `hack/evm/deploy_subnet_token.sh` | 用 Hardhat 把 `Subnet` + `Token` 部署到 Polkadot testnet，要求合约目录已有 `.env`。⚠️ 上链部署，产生真实交易。 | `./hack/evm/deploy_subnet_token.sh` |

### 清理

| 脚本 | 用途 | 用法 |
|------|------|------|
| `hack/clean-token-chain-data.sh [选项]` | 清理并重置 v2 本地链节点数据 `cache/node<N>/token_chain_data`：保留 `config/`（sealed keys），用 `cache/genesis-v2.json` 覆盖恢复 `config/genesis.json`，删除其余内容并重建 `data/priv_validator_state.json`（height 0）；默认先停 `tee-provider-v2-N`。⚠️ 除 `config/` 外数据不可恢复；`cache/genesis-v2.json` 的 validators 必须与各节点 sealed key 对应。 | `bash hack/clean-token-chain-data.sh`；`bash hack/clean-token-chain-data.sh --yes`；`bash hack/clean-token-chain-data.sh --dry-run`；`bash hack/clean-token-chain-data.sh 0 1` |
| `hack/reset-node-state.sh` | v2 本地链单节点重同步（**保留节点本地数据**）：停 `tee-provider-v2-N` → 删 `BFT/`、重建 `data/`（验证者状态归零）→ 用 `tools/reset-node-state` 只清 `wetee/` 中的共识状态（`_contract_*` + `_trie_v1_*` + `_appstate`，由区块回放确定性重建）；**保留 `config/` 密钥与 DKG 份额、random_shares、web3auth、G_*、PersistChan 等节点本地数据**。重启后节点重新 InitChain 并从高度 1 回放全部区块（cometbft 无块裁剪）。适用于节点状态与网络分叉（如混版部署导致 AppHash 不一致）的修复。⚠️ 共识状态不可恢复；需先停容器（脚本自动停）；数据属 root 时需 sudo。与 `clean-token-chain-data.sh` 的区别：后者连 DKG 状态一起删（除 config/ 外全清）。 | `bash hack/reset-node-state.sh 0`；`bash hack/reset-node-state.sh --dry-run`；`bash hack/reset-node-state.sh --yes 0 1` |
| `hack/transplant-node-state.sh <dst> <src>` | 状态移植：把 src 节点的共识状态 + `BFT/` 移植到 dst（保留 dst 的 config/ 密钥、DKG 份额等节点本地数据），用于跳过不可回放的 genesis-resync；备份 src 到 `cache/node<src>/backup_transplant_<ts>/`，停 dst/src 容器，移植后重建 dst 的 `data/`。⚠️ 需 root；src/dst 必须同镜像、src 高度需 >= dst。 | `bash hack/transplant-node-state.sh 0 1` |

**依赖与常见坑**
- `build.sh` / `prebuild.sh` / `node-v2-run.sh` 需要 ego 工具链；`prebuild.sh` 固定 `/opt/ego/bin/ego-go`。ego-go 必须用独立 `GOCACHE`（`$HOME/.cache/ego-go-build`），`node-v2-run.sh` 默认调用 `hack/build.sh`。
- v2 节点数据目录为 `cache/node{0,1,2}/token_chain_data`，`cache/` 被 `.gitignore` 忽略；`node-v2-deploy-docker.sh` / `node-v2-run.sh` 镜像取 `hack/.version`，node0 额外发布 `19000`（local_tunnel，proxy-agent 目标 `127.0.0.1:19000`）。
- genesis 脚本默认改 `cache/node0`、`cache/node1`、`cache/node2`（每个节点目录下 `token_chain_data/config/genesis.json`），只改文件不重启链；`update-genesis-validator.sh` 两种模式（单条 / `--from-nodes` 批量收集）都整体替换 `validators` 且 `power` 以字符串写入，用前备份并核对；多节点组网用 `--from-nodes` 一次写入全部；`update-genesis-eth.sh` 多地址只写第一个。
- `update-runtime-wasm.sh` 的 `SUDO_MNEMONIC` 是 sudo 账户助记词（敏感，建议放 `cache/.env` 并 `chmod 600`），脚本不读 `hack/.env`；还支持 `TEE_NODE_GQL`、`SKIP_TX_SIZE_CHECK=1`、`ENV_FILE`。WASM 超过 900000 字节会二次确认。
- `hack/evm/contract.sh` 期望 `apps/tee-node/contract/`，`hack/evm/deploy_subnet_token.sh` 期望仓库根 `contract/`——当前仓库均无此目录，直接运行会在 `cd` 处失败；另需 `npx hardhat`、`abigen`、`python3`、`go` 与合约 `.env`。
- `gen_codec.sh` 文件头写的是 `generate_codec.sh`，实际文件名是 `gen_codec.sh`；报错提示的模块列表漏了 `c2c`（`c2c` 实际可用）。`gen_tx_proto.sh` 末尾复制到 `apps/libos-entry/model/`，当前仓库无 `apps/libos-entry`，该步会失败。
- `tools/ink-abi-ts-gen/gen.sh` 会先 `cd` 到自身目录，ABI 与输出路径都按该目录解析，需要用 `../../tee-chain/abis/...` 这类相对生成器目录的路径。

## 合约存储迁移（Schema 升级）

合约状态按 SCALE 编码存于 PebbleDB。结构体增删字段、改字段顺序或类型后，旧字节流无法按新编码解码——这类改动必须用「运行时版本号 + 迁移函数」把存量数据原地重写成新编码。**迁移只重写编码：同一批 key、原有字段值全部保留，新增字段填零值/默认值，不会丢数据。**

完整范例：`tee-chain/runtime/module/gov/migrations/v33.go` + `v33_test.go`（`RechargeRecord` 增加 `ChainID`/`Nonce` 跨链凭据）。

### 触发链路
1. `hack/update-runtime-wasm.sh` 编译 WASM、读取 `tee-chain/runtime/module/call.go` 的 `NativeVersion`，经 GraphQL 提交 `gov.RuntimeUpgrade`。
2. `GovMutation.RuntimeUpgrade` 校验 `version == 链上 current + 1`，写 `runtime_meta_<v>` / `runtime_version` / `runtime_at_height_<height>`。
3. `tee-chain/tx_finalize.go` 的 `FinalizeTx` 末尾比较 `GetCurrentRuntimeVersion` 与 `app.state.RuntimeVersion`；变化时刷新 WASM 缓存，并以 **dkgPub 系统账户** 调用 `gov.migration(newVersion)`。
4. `GovMutation.Migration` 要求 `CallbySystem()`（dkgPub 发起即满足），转调 `migrations.Migration(newVersion, api)`，由 `migrations/mod.go` 按版本号分派到 `V<N>`。
5. 每个合约调用按 `GetRuntimeVersionAtHeight(height)` 选原生/WASM 路径：升级交易所在区块内，升级 tx 之后的交易已按新版本执行；迁移在该区块末尾统一重写存量数据。

⚠️ 迁移返回 error 只会在 `FinalizeTx` 里 `LogError`，不会回滚版本号；所以迁移函数必须幂等（可重复执行），失败要在日志里可见。

### 是否需要迁移
| 改动 | 是否迁移 | 说明 |
|------|----------|------|
| 结构体增/删字段、改顺序或类型 | 必须 | 旧字节流按新编码解码会 EOF 或错位 |
| 新增独立存储（新 struct + 新 `keyPfx`） | 不需要 | 新代码直接读写新前缀 |
| 仅改方法签名（ABI 参数） | 不需要数据迁移 | 但要重生成 `*_gen.go` / ABI 并同步调用方 |
| 改 `idx:"exact"/"range"` 索引字段 | 需重建索引 | 主数据重写时同步维护 `idx_*` 条目 |
| 只改计算/语义、不改字段 | 通常不需要 | 需确认存量数据语义仍成立 |

### 步骤

**0. 评估影响面**：`grep -rn "<类型名>" --include=*.go tee-chain/`，确认写入方/读取方、是否进 ABI（`// scale-codec-gen:generate`）、是否被 GraphQL 暴露。

**1. 改类型（`module/<contract>/types.go`）**
- 新字段追加到末尾；旧结构体保留为 `<Name>V1`（注释标明禁止新写入），供迁移解码
- 新旧两个类型都保留 `// scale-codec-gen:generate`（迁移要用旧类型的 `Decode`）

**2. 版本号 +1**
- `tee-chain/runtime/module/call.go`：`const NativeVersion = uint32(N)`
- `tee-chain/runtime/module/call_test.go` 的 `TestNativeVersion` 同步为 `N`（该测试钉住版本号）

**3. 写迁移 `module/gov/migrations/v<N>.go`**
- 签名固定：`func V<N>(api store.ContractApi) error`
- 遍历：`keys, vals, err := api.GetTxn().ListByPrefix(store.ComboNamespaceKey(ns, prefix))`，再 `txn.Set(key, store.ScaleEncode(newVal))` **原地写回同一 key**
- 解码旧值：`store.ScaleDecode(&old, raw)`（`<Name>V1` 需 generated codec）
- 幂等判断：`if n, err := old.Decode(raw); err == nil && n == len(raw) { /* 旧编码才迁移 */ }`——`store.ScaleDecode` **不校验尾部字节**，直接用它会误判，重复执行时把新记录当旧记录重写、清掉新增字段
- 单条解码失败：打印并 `continue`，不要 `return err`
- 扫 `StoreList2D` 的 store 前缀**不要**用 `StoreMapping.List/ListRaw`：它们会跳过 suffix 含 `_` 的 key，而 `(id,k2)` 是二进制编码，可能恰好含 `_`
- 已导出字段的 store 可用 `gateway.NewGateway(api)` 访问；未导出字段（如 `rechargeHistory`）只能按前缀裸扫

**4. 注册**：`migrations/mod.go` 增加 `if newVersion == <N> { return V<N>(api) }`

**5. 单测 `v<N>_test.go`（`migrations_test` 包）**
- 用与合约相同的 namespace/前缀、以旧类型写入旧数据（`store.NewStoreList2D[...,<Name>V1]`）
- `rt := testutil.NewMockRuntime(); rt.System = true` → `govmod.GovMutation{Gov: *govmod.NewGov(rt)}.Migration(<N>)`
- 用公开 Query 校验迁移结果；补「重复执行不丢新字段」「空存储不报错」用例

**6. 重新生成代码与 ABI**
- codec：`./hack/gen_codec.sh gateway`（可选 store/gov/auth/gateway/batch/c2c/all）
- dispatch + ABI：见 `hack/gen_local_contract_abi.sh` 中 gateway 那段 `go run ./tools/contractgen ...`
- 前端 ABI 需同步到 `apps/dapp/public/contract/`
- `git diff` 应只含预期改动（生成结果确定）

**7. 本地校验**：`go vet ./...` / `go test ./...`。依赖 `ego/eclient` 的包在缺 OE 头文件的环境里会编译失败，属环境问题。

**8. 升级**：三个节点先升级到同一二进制（版本/编码必须一致）→ `SUDO_MNEMONIC=... ./hack/update-runtime-wasm.sh --gql <GQL>`（默认重编 WASM，版本取自 `NativeVersion`）。版本必须等于链上当前版本 +1；链上版本查 `gov.RuntimeVersion`。升级工具（`ext/runtimeupgrade`）会：① 上传前校验工作区与 `module/contract_version_pin.json`（NativeVersion + 源码 sha256 指纹，`pkg/util/contractver.go`）一致，不一致拒绝上传；② 把源码指纹写入升级交易 `CodeHash` 字段（链上 `runtime_meta_<v>`），wasm 字节 sha256 追加到 desc；③ 交易落块后回读 `runtime_meta` 比对 CodeHash，不一致非零退出。

**9. 验证**：日志 `FinalizeTx migration success`、`[V<N>] ... total/migrated`；抽查合约查询（`contractDryRun` / `contractCall`）；出现 `skip undecodable` 要立即排查。

### 存储 key 速查（`tee-chain/runtime/store`）
| 类型 | key 布局 |
|------|----------|
| `StoreValue` | `ns_<key>` |
| `StoreMapping` | `ns_<prefix><keySuffix>`；suffix：string 原样 / []byte hex / uint 十进制 / `UniAddr` hex(SCALE) |
| `StoreList2D` | `ns_<pK1ToID><hex(SCALE(k1))>`→id；`ns_<pK1Length>`（下一个 id）；`ns_<pK2NextID><id>`；`ns_<pStore>`+二进制 `(id,k2)`（大端，可能含 `_`） |
| `IndexedList`/`IndexedStore` | 主数据 + `idx_<Field>_...` 索引条目，迁移需成对维护 |

namespace 为合约名（`gateway`/`gov`/...），前缀以 `NewGateway`/`NewGov` 里的字符串为准。

## 约定
- 遵循仓库根级约定（见上级 `AGENTS.md`）。
- 独立 go.mod 模块，不随主仓库 go.sum 同步。
- 改 GraphQL schema 后重新 `gqlgen` 生成 `pkg/api/graphql/` 产物；改合约相关逻辑后同步 ABI。
- **编译必须用 ego 工具链，不要用 `go build` / `go run`**：`GOCACHE="$HOME/.cache/ego-go-build" ego-go build -o ./hack/build/dsecret ./main.go` → `ego sign ./hack/build/dsecret` → `OE_SIMULATION=1 ego run ./hack/build/dsecret`（一键 `./hack/build.sh`）。ego-go 自带 patch 过的 Go 工具链，与系统 go 共用 build cache 会混入不兼容目标文件（链接报 `invalid relocation ... not in [0,N)`）→ 必须用独立 GOCACHE。
- 改动后跑 `go vet ./...` / `go test ./...` 做语法与单测检查（不产出 TEE 二进制）。
- 信任模型：不信任单个节点，信任 TEE 硬件 + >2/3 诚实（BFT）+ DKG 门限——涉及密码学/共识路径的改动须评估对三者的影响。
- **pre-commit 敏感信息检查**：`hack/check-secrets.sh` 扫描暂存内容（PEM 私钥头 / OpenAI·AWS·GitHub 等 token 前缀 / Bearer 长 token / 助记词与敏感变量明文赋值 / `*.key`·`.env`·SSH 私钥文件名 / 新暂存 ELF 二进制），命中即阻止提交（d326946 曾清理误提交的 proxy 证书与二进制，后又复发，故加此门禁）。每个 clone 需执行一次 `bash hack/check-secrets.sh --install`（设 `core.hooksPath=hack/git-hooks`，属本地 git 配置、不随 clone 分发）。误报 → 把路径加入脚本顶部 `ALLOWLIST`；紧急绕过 → `git commit --no-verify`（先人工确认 diff 无密钥）。
