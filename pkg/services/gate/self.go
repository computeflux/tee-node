package gate

import (
	"errors"

	"github.com/computeflux/tee-provider/pkg/teetypes"
	"github.com/edgelesssys/ego/enclave"
)

// SelfMeasurement 返回本节点的 TEE measurement（EGO SGX UniqueID / MRENCLAVE）。
// 非 EGO SGX 环境（NO TEE / SEV / TDX）返回 ErrNotEgoSgx——本门禁只覆盖 EGO SGX，
// 其它形态走各自 attestation 路径（调用方据此跳过）；EGO 环境下 report 读取
// 失败返回其它错误（调用方应 fail-closed 拒绝启动，而不是当作非 TEE 环境跳过）。
var ErrNotEgoSgx = errors.New("gate: not running in EGO SGX enclave")

func SelfMeasurement() ([]byte, error) {
	if !teetypes.IsEgo {
		return nil, ErrNotEgoSgx
	}
	report, err := enclave.GetSelfReport()
	if err != nil {
		return nil, err
	}
	if len(report.UniqueID) == 0 {
		return nil, errors.New("gate: self report has empty UniqueID")
	}
	return report.UniqueID, nil
}
