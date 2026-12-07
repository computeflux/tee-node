// Package gate 实现启动版本门禁（docs/encryption-design.md §7 A5）：
// 节点启动时读取自身 TEE measurement，校验是否在治理登记的允许列表
// （主链 GetCodeVersions）内；不在列表或无法确认 → 拒绝启动（fail-closed）。
//
// 信任边界（诚实声明，见 §7 主链信任锚说明）：允许列表经公共 RPC 读取主链，
// 官方 RPC ≠ Polkadot 验证者共识；多 RPC 一致性只防单点伪造，不共享 Polkadot
// 共识安全性。门禁防的是「跑未登记/被篡改的版本」，不是对抗主链重组。
package gate

import (
	"bytes"
	"errors"
	"fmt"

	"github.com/computeflux/tee-provider/pkg/chains"
	"github.com/computeflux/tee-provider/pkg/chaintypes"
	"github.com/computeflux/tee-provider/pkg/util"
)

// ErrMeasurementNotAllowed 表示自身 measurement 不在治理允许的 CodeVersion 列表。
var ErrMeasurementNotAllowed = errors.New("gate: measurement not in allowed code versions")

// CheckMeasurement 校验 measurement 是否在链上登记的允许列表内。
//
// allowed 为空列表 → 拒绝（治理未登记任何可信版本，fail-closed）。
// measurement 为空（非 TEE 环境拿不到 report）→ 拒绝。
func CheckMeasurement(measurement []byte, allowed []*chaintypes.CodeVersion) error {
	if len(measurement) == 0 {
		return errors.New("gate: empty measurement (not running in TEE?)")
	}
	if len(allowed) == 0 {
		return fmt.Errorf("gate: no allowed code versions on chain, refusing to start: %w", ErrMeasurementNotAllowed)
	}
	for _, cv := range allowed {
		if cv == nil {
			continue
		}
		// CodeVersion.Signature 承载 measurement（UniqueID）登记位（见 A5 约定）。
		if bytes.Equal(cv.Signature, measurement) {
			return nil
		}
	}
	return fmt.Errorf("gate: measurement %x not in %d allowed code versions: %w",
		measurement, len(allowed), ErrMeasurementNotAllowed)
}

// EnforceStartupGate 启动门禁主入口：读取自身 measurement + 主链允许列表，
// 校验失败返回 error（调用方应 fatal 退出）。
//
// 跳过条件（全部满足才跳过，任一不满足即执行校验）：
//   - GATE_SKIP=1 显式跳过（仅开发/测试；生产禁止）；
//   - 非 EGO SGX 环境（SEV/TDX/NO-TEE 走各自 attestation 路径，不在本门禁范围）。
//
// 主链未连接 / GetCodeVersions 失败 → 拒绝启动（fail-closed：拿不到允许列表
// 就无法确认自身可信，宁可不启动）。
func EnforceStartupGate() error {
	if util.GetEnv("GATE_SKIP", "") == "1" {
		util.LogWithYellow("StartupGate", "SKIPPED via GATE_SKIP=1 (development only, forbidden in production)")
		return nil
	}

	measurement, err := SelfMeasurement()
	if err != nil {
		if errors.Is(err, ErrNotEgoSgx) {
			// 非 EGO SGX 环境（NO TEE / SEV / TDX）：本门禁只覆盖 EGO SGX，跳过。
			util.LogWithYellow("StartupGate", "skip (not EGO SGX):", err)
			return nil
		}
		// EGO 环境下拿不到自身 report：无法确认自身可信，fail-closed 拒绝启动。
		return fmt.Errorf("gate: self measurement unavailable in EGO SGX: %w", err)
	}

	if chains.MainChain == nil {
		return errors.New("gate: main chain not connected, cannot verify code versions")
	}
	allowed, err := chains.MainChain.GetCodeVersions()
	if err != nil {
		return fmt.Errorf("gate: get code versions from main chain: %w", err)
	}

	if err := CheckMeasurement(measurement, allowed); err != nil {
		return err
	}
	util.LogWithGreen("StartupGate", "measurement verified against on-chain code versions",
		"allowed", len(allowed))
	return nil
}
