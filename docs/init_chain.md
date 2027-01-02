# 主链（TEE 子网）初始化流程

> 从空环境到可对外提供服务的完整 runbook。架构背景见 `docs/chain/tee-chain-design.md`、
> `relay-design.md`；节点侧运维脚本速查见上级 `AGENTS.md`「genesis 与运行时」。
>
> ⚠️ 标注「待补」的段落属于首次实操后需要回填的具体命令/参数（每次主链部署的目标环境不同）。

## 架构前提（为什么流程长这样）

1. **节点身份密钥无法预生成**：validator 签名密钥与 P2P node id 在节点**首次启动时于 TEE enclave 内随机生成**并密封
   （`config/validator_dkg_key.sealed`、`config/p2p_node_key.sealed`，`pkg/crypto.GetValidatorKey/GetP2PKey`）。
   `config/priv_validator_key.json`、`node_key.json`（cometbft init 产物）**运行期不读不写**，只是占位遗留。
2. **创世 validators 是引导共识的起点**：块 1 的提议者必须来自 genesis `validators`；`InitChain` 只把它们抄进应用 DB
   （`G_validator<i>`），不会从主链拉取替换。验证者集的「从主链读取」发生在**出块之后**的 epoch 同步
   （`CheckEpochFromValidator` P3 → EpochEnd tx → `calcValidatorUpdates`）。
   ⇒ 存在先有鸡还是先有蛋：**首次只能用占位密钥启动试跑**（不出块，但日志会打印真实身份），收齐后重写创世再正式起链。
3. **验证者集稳态由主链管理**：Subnet 合约（revive）登记节点/质押/boot nodes；侧链按 epoch 同步验证者列表与 DKG 份额。

## 前置条件

- 硬件 SGX（`/dev/sgx_enclave` + `/dev/sgx_provision`）或明确接受 `OE_SIMULATION=1`（模拟节点不能作生产验证者）
- ego 工具链（编译必须 `ego-go build` + `ego sign`，见 AGENTS.md；一键 `hack/build.sh`）
- patched cometbft（tee-attestation，`go.mod` replace 指向的本地源码 `go install ./cmd/cometbft`）——创世初始化用
- TinyGo + wasm-opt（`update-genesis-wasm.sh` 编译 runtime.wasm 用）
- docker + compose（容器化部署）；主链合约部署工具链（revive / contract-deploy）

---

## 阶段 0：部署初始节点获取 config

### 0.1 生成三节点数据目录与创世

任选其一（产物布局一致：`node<N>/token_chain_data/{config,data}`，三节点 genesis **必须字节一致**）：

```bash
# A. tee-node v2 手工流程（本机 cache/node{0,1,2}）
./hack/chain_v2_init.sh && ./hack/chain_v2_gen_node.sh 1 && ./hack/chain_v2_gen_node.sh 2

# B. 单二进制 loader（apps/tee-node-loader，向导/CLI 生成 stack；自动补 config.toml + priv_validator_state.json）

# C. 独立主链目录示例（如 /home/wetee/Soft/computeflux）
./init-main-chain.sh    # cometbft init ×3 + chain_id 改写 + validators 聚合（占位密钥）
```

genesis 三项必填内容：

```bash
./hack/update-genesis-wasm.sh <node0目录> [node1 node2...]   # TinyGo 编译 → app_state.runtime.wasm（base64），并复制 runtime.wasm/.gz 到各数据目录
./hack/update-genesis-eth.sh <ETH地址> --nodes <node0..>     # ETH→UniAddr → app_state.sudo（⚠️ 多地址只取第一个）
./hack/update-genesis-validator.sh --from-nodes --nodes ...  # 收各节点 priv_validator_key.json 写 validators（⚠️ 此阶段是占位密钥，见架构前提 2）
md5sum <node*/token_chain_data/config/genesis.json>          # 三个必须相同
```

### 0.2 编译、配置 CHAIN_ENV=main、首次启动（试跑）

```bash
./hack/build.sh                      # ego-go build + ego sign + docker 镜像（版本写 hack/.version）
# 容器参数参考 hack/node-v2-deploy-docker.sh：挂载 token_chain_data、透传 SGX 设备、
# -e CHAIN_ENV=main -e SIDE_CHAIN_PORT/GQL_PORT ...（端口惯例 nodeN: p2p=30150+3N, rpc=+1, gql=+2）
```

⚠️ **`config/main.go` 现状**：`MainChainConfig`（SubnetAddress/Urls）与 `BaseMainChainConfig`（Token/BLS）均为空占位——
主链合约未部署/地址未回填前，节点连不上主链（epoch 同步、boot peers、Base relay 全部不可用）。地址写死在代码里
（防环境变量注入），改完需重新编译。公共 RPC 限速，上线前换私有节点。

**首次启动会在日志打印节点身份——全部记下来（这就是本阶段要「获取的 config」）**：

| 日志输出 | 来源 | 用途 |
|---|---|---|
| `Validator Address / PubKey` 横幅 | `PrintValidatorForGenesis`（main.go） | 阶段 4 重写创世 validators |
| `Ed25519 Key`（SS58，节点身份）/ `ETH Address` / `BLS12381 Key` | 启动横幅（TEE_NODE_ACCOUNT_INIT=1 时输出结构化 JSON） | 阶段 2 主链注册入参 |
| P2P node id（sealed 密钥派生） | 日志/net_info | 组网排查（persistent_peers 讨论见 0.3） |

⚠️ RPC 启了 TLS（`/token_chain_data/ssl/ser.pem`，`tee-chain/mod.go` rpcConf）：纯 `http://` 连不上；证书缺失时日志报
`RPC HTTPS server stopped`。占位创世下试跑**不出块属正常**（无节点匹配 validators），身份打印不受影响。

### 0.3 组网说明

- **生产路径**：boot peers 来自主链 Subnet 合约 `GetBootPeers`（阶段 2 注册后自动下发，`mod.go` 写入
  seeds/persistent_peers）——这是唯一被代码消费的组网来源。
- ⚠️ tee-node 的共识配置**全部在代码内构建、不读 config.toml**：手工改 config.toml `[p2p] persistent_peers` **不会生效**
  （node-v2-deploy-docker.sh 头注释的「手工写 persistent_peers」路径对此已不适用，以本条为准）。
- 未注册主链前的本地联调：需要其他手段互通（如 SIM 模式 + allow_duplicate_ip 直连测试），或先完成阶段 1/2。

---

## 阶段 1：部署主链合约

- **Subnet 合约**（验证者登记/质押/boot nodes/epoch）：源码 `revive-contract/revives/Subnet`（owner 门禁 + gov 多签双权限模型），
  部署走 contract-deploy 项目（`apps/contract-deploy/contracts/subnet`）。目标链与 test 同族（Asset Hub 系；test 用 Paseo）。
- **Base 主网 Token/BLS 合约**（积分充值/提现 relay + BLS 网关，可选但生产需要）：
  `evms` 下 `node hack/base/deploy.js --chain base ...`。
- 部署完成后把地址回填 `config/main.go`（写死风格，注释里有 test 环境的对照示例）并**重新编译节点**。
- 校验：`GetChainConfigs("main")` 返回非空（TokenAddress/BLSAddress 为空则 Base relay 静默不启用）。

## 阶段 2：合约注册初始节点

对阶段 0 收集的每个节点身份，用 **owner 钱包**调 Subnet 合约：

1. `secret_register`——入参即节点身份（ed25519 validator key / p2p key SS58 / BLS / ETH 地址 + name/ip/port）
2. `secret_deposit`——质押原生币（payable；金额按经济策略 `c2cFxConfig`）
3. boot nodes 登记（`set_boot_nodes`，owner/gov）——**决定阶段 3 能否自动组网**（GetBootPeers 数据源）

操作入口：loader「链上操作」页（OWNER_SEED 本地签名，`internal/subnet`）/ dapp / 手工脚本。
⚠️ `validator_join` / `validator_delete` 仅治理合约（gov/侧链多签）可调，节点运营方入口不提供；owner 不是当前账户时只能查看。

## 阶段 3：节点上线后初次 DKG 共识

1. 用**真实密钥版创世**重启三节点（见阶段 4 的创世重写——若按本 runbook 顺序，此步已完成）
2. 组网：boot peers 自动下发 → CometBFT 开始出块（≥2/3 power 在线；三节点等 power 时任一宕机仍可达）
3. epoch 同步：节点轮询主链 `GetEpoch`，新纪元时构建 EpochEnd SysCall（携带 DKG 份额提交侧链）
4. **初次 DKG**：kyber 阈值签名在验证者集间跑通（`pkg/dkg`；日志关注 `NewDkgKeyShares` / `SystemPubKey` /
   `Validator updates`）。DKG 轮次未产生份额的节点会跳过本轮 P3（防 segfault 的保护逻辑，等下轮）。

## 阶段 4：DKG 共识后初始化 config

> 本阶段的确切操作以首次实操为准，完成后把具体命令回填到这里（待补）。已确认的部分：

1. **创世 validators 定稿**（试跑收密钥 → 重写 → 重启，测试链即此流程）：

   ```bash
   # 从各节点日志收真实 Address/PubKey 后（update-genesis-validator.sh 单条整体替换；多 validator 聚合写入）
   ./hack/update-genesis-validator.sh <ADDRESS> <PUBKEY> --name node0 --nodes <node0目录> ...
   md5sum <node*/token_chain_data/config/genesis.json>   # 三节点字节一致
   # 重启全部节点
   ```

2. 主链侧确认：`GetValidatorList` / `GetNextEpochValidatorList` 与实际节点一致；首个 epoch 推进正常
   （侧链日志 `NewEpoch P3`、主链 epoch 状态递增）。
3. 归档各节点身份与密钥文件清单（sealed 文件**不可离机恢复**——换机=新身份，需重新走注册流程）。

## 阶段 5：测试登录

- Web3Auth 服务（OTP/社交 OAuth/钱包）由 tee-provider 提供：开发用 `MOCK_EMAIL=true`（控制台打印 OTP），
  生产配 SMTP 与 GOOGLE/GITHUB/TWITTER_CLIENT_ID/SECRET。
- 前端入口：dapp 指向节点 API（GQL :30152 / 网关 :8443 经 nodeproxy）；冒烟 = 收 OTP → 会话建立 → `checkSession`。

## 阶段 6：测试交易

- GQL：`contractDryRun` / `contractCall` 读链冒烟（dapp/minishop 同款调用）。
- 业务链路：c2c 积分兑换（`@computeflux/c2c-sdk`）、Token relay 充值/提现（Base 配置启用后）、网关计费出账核对。
- 文档示例模型冒烟：dapp `npm run smoke:docs`（QA-R2 门禁同源）。

---

## 附录：常见坑速查

| 坑 | 说明 |
|---|---|
| 占位 validators 起链 | 不出块是**预期行为**，先收日志真实密钥再重写创世（见阶段 3/4） |
| genesis 不一致 | 三节点必须字节一致（md5 校验）；`update-genesis-*` 脚本已统一写入所有 --nodes |
| `power` 字符串 | 现有链惯例以字符串 `"10"` 写入（CometBFT 标准为数字），沿用即可 |
| RPC 连不上 | TLS（ssl/ser.pem）；或容器未起。`net_info`/`status` 走 https 或容器内 curl |
| config.toml 不生效 | tee-node 不读它；改端口用 `SIDE_CHAIN_PORT/GQL_PORT` 环境变量，组网靠主链 boot peers |
| 公共 RPC 限速 | Base/Paseo 公共端点仅测试用，生产换私有节点（改 config 重编译） |
| sealed 密钥不可迁移 | `*.sealed` 与 TEE 产品密钥绑定；备份=无意义，灾备按「新节点重新注册」处理 |
| sudo 钱包 | `app_state.sudo` 治理根钥，初始化后妥善保管（对应 `SUDO_MNEMONIC`） |