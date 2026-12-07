package teechain

// 本文件是给 pkg 层服务（authseed / providerkey / secret 等）用的**导出门面**。
//
// 这些服务已从 tee-chain 迁出到 pkg/（区块链流程/共识核心留在本包）。它们需要
// DKG / P2P 的少量内部能力，但不能反向让 tee-chain import 它们（会形成循环：
// 服务依赖 *TeeChain，tee-chain 又依赖服务）。因此这里只暴露最小门面：
//   - DKG / P2P 私有字段的只读访问；
//   - 系统交易签名提交（tx 基础设施，属共识侧）。

import (
	"errors"
	"fmt"

	dkgtypes "github.com/computeflux/tee-provider/pkg/dkg/types"
	"github.com/computeflux/tee-provider/pkg/model"
	teecrypto "github.com/computeflux/tee-provider/pkg/crypto"
)

// ErrDKGNotReady 表示 DKG 尚未就绪（群密钥/份额未生成）。调用方应视为临时态。
var ErrDKGNotReady = errors.New("dkg not ready")

// DKGInitialized 报告 DKG 是否已注入本节点。
func (s *TeeChain) DKGInitialized() bool { return s.dkg != nil }

// DKGShare 返回本节点 DKG 私钥份额。DKG 未就绪返回 ErrDKGNotReady。
func (s *TeeChain) DKGShare() (*dkgtypes.DistKeyShare, error) {
	if s.dkg == nil {
		return nil, fmt.Errorf("%w: dkg is nil", ErrDKGNotReady)
	}
	sh, err := s.dkg.Share()
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrDKGNotReady, err)
	}
	return sh, nil
}

// DKGNodeCount 返回 DKG 节点数（0 = 未就绪）。
func (s *TeeChain) DKGNodeCount() int {
	if s.dkg == nil {
		return 0
	}
	return len(s.dkg.Nodes)
}

// P2PSend 发送一条 P2P 消息（pkg 层服务经此投递重加密请求/回复）。
func (s *TeeChain) P2PSend(msg *model.PeerMsg) error {
	if s.p2p == nil {
		return errors.New("p2p reactor not initialized")
	}
	return s.p2p.Send(msg)
}

// ValidatorP2PKeys 返回全体验证者的 P2P 公钥（广播目标），取自 dkg.Nodes
// （与 DKG 共识同源）。DKG 未就绪 / 无节点时返回空。
func (s *TeeChain) ValidatorP2PKeys() ([]*teecrypto.PubKey, error) {
	if s.dkg != nil {
		nodes := s.dkg.Nodes
		if len(nodes) > 0 {
			keys := make([]*teecrypto.PubKey, 0, len(nodes))
			for _, v := range nodes {
				pk := v.P2pId
				keys = append(keys, &pk)
			}
			return keys, nil
		}
	}
	return nil, nil
}

// NextDKGSignerNonce 返回 DKG 系统账户（caller = dkgPub、callerType = 0）的
// 下一个可用 nonce。DKG 未就绪返回 ErrDKGNotReady。
func (s *TeeChain) NextDKGSignerNonce() (uint64, error) {
	if s.dkg == nil || s.dkg.Signer == nil {
		return 0, fmt.Errorf("%w: dkg signer not initialized", ErrDKGNotReady)
	}
	return GetNextCallerNonce(s.dkg.Signer.GetPublicForSuite(teecrypto.SuiteEd25519).Byte(), 0), nil
}

// SignAndSubmitSystemTx 用 DKG 群密钥对系统交易签名并提交。DKG 未就绪返回 ErrDKGNotReady。
// （tx 基础设施，共识侧职责，供 authseed.InitAuthSeed 等系统交易发起方使用。）
func (app *TeeChain) SignAndSubmitSystemTx(call *model.SysCall) error {
	if app.dkg == nil || app.dkg.Signer == nil {
		return fmt.Errorf("%w: dkg signer not initialized", ErrDKGNotReady)
	}
	tx, err := signTx(call, app.dkg.Signer.ToSigner(teecrypto.SuiteEd25519))
	if err != nil {
		return fmt.Errorf("sign system tx: %w", err)
	}
	return SubmitTx(tx)
}
