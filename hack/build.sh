#!/usr/bin/env bash
# ⚠️ 必须任一步失败即中止（set -e）：否则 ego-go 编译失败时脚本会继续用
# 旧 dsecret 签旧二进制、打“新 tag”的过期镜像（2027-01-02 事故：config 改了
# 三次镜像里还是旧二进制，start-nodes.sh 门禁才拦下来）。
set -euo pipefail

# get shell path
SOURCE="$0"
while [ -h "$SOURCE"  ]; do
    DIR="$( cd -P "$( dirname "$SOURCE"  )" && pwd  )"
    SOURCE="$(readlink "$SOURCE")"
    [[ $SOURCE != /*  ]] && SOURCE="$DIR/$SOURCE"
done
DIR="$( cd -P "$( dirname "$SOURCE" )" && pwd  )"
cd $DIR/../

# ── 合约版本钉扎检查（构建前置门禁）─────────────────────────────────────────
# 合约代码（tee-chain/runtime/module/**）改了、但 NativeVersion /
# contract_version_pin.json 没同步更新时，禁止构建镜像：那种节点会跑与其版本
# 声明不符的合约代码，导致与其他节点分叉（AppHash 不一致）、新节点回放历史时
# 卡在某个块。改动是有意的：在 call.go 里 bump NativeVersion，然后跑
#   go run ./tools/pin-contract-version
# 重新钉扎，并把 pin 文件随代码一起提交。
echo ">>> contract version pin check"
if ! go run ./tools/pin-contract-version -check; then
    echo "" >&2
    echo "BUILD ABORTED: contract version pin check failed (see above)." >&2
    echo "If the contract change is intentional: bump NativeVersion in" >&2
    echo "  tee-chain/runtime/module/call.go, then run" >&2
    echo "  go run ./tools/pin-contract-version" >&2
    echo "and commit the regenerated contract_version_pin.json with the code." >&2
    exit 1
fi

tag=`date "+%Y-%m-%d-%H_%M"`

# build binary
# 注意: ego-go 自带一套 patch 过的 Go 工具链（/opt/ego/go，当前 go1.26.1），
# 与系统 go（如 1.26.6）共用同一个 build cache 时会混入不兼容的目标文件，
# 链接时报 "invalid relocation ... not in [0,N)"。这里用独立 GOCACHE 隔离。
GOCACHE="$HOME/.cache/ego-go-build" ego-go build -o ./hack/build/dsecret ./main.go

# build sgx verify service (cgo: 静态链接 /opt/ego/lib 的 liboehostverify; see tools/sgx-verify-service)
CGO_CFLAGS=-I/opt/ego/include CGO_LDFLAGS=-L/opt/ego/lib go build -o ./hack/build/sgx-verify-service ./tools/sgx-verify-service/

# sign binary
cd ./hack/build/
ego sign dsecret

cd $DIR/../

# 构建镜像（仅本地构建 + tag；node2 走本地 docker run，无需 push 到 registry）
docker build -t wetee/tee-provider:$tag .

echo "wetee/tee-provider:$tag" > ./hack/.version
