package providerkey

// provider key 的门限解密 P2P 接线：验证节点收到模型请求需要明文 provider key 时，
// 广播门限重加密请求、汇聚 ≥ t 份回复、Recover + DecryptSecret 还原明文。
//
// 与 auth_seed（创世锚点，严禁当前纪元公钥）不同，provider key 锚定**当前 epoch**：
//   - 加密用当前 epoch 群公钥（GetDkgPubkey）；
//   - 重加密份额验证用当前 epoch commits（GetDkgCommits）；
//   - 解密必须用最新份额（份额落后的节点凑份额会失败，属可用性细节）。
//
// 密文随请求携带（与 auth_seed 一致）：请求方已从链上读到 EncryptedProviderKey 的
// EncCmt/EncScrt，应答节点无需读链，逻辑统一。
//
// P2P 订阅仍由 tee-chain 的 "secret" 主题分发到本包的 HandleSecretBox
// （通过 tee-chain.RegisterSecretBoxHandler 注册），收发行为不变。
//
// 失败语义（红线 R4）：DKG 未就绪 / 超时 / 份额不足 = 临时态（可重试）；
// 本流程无 seedCheck 类承诺校验，Recover/DecryptSecret 失败即视为临时态。
//
// 设计见 docs/encryption-design.md §5 与 docs/encryption-implementation-plan.md Phase 2。

import (
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	teecrypto "github.com/computeflux/tee-provider/pkg/crypto"
	"github.com/computeflux/tee-provider/pkg/model"
	proxy_reenc "github.com/computeflux/tee-provider/pkg/proxy-reenc"
	"github.com/computeflux/tee-provider/pkg/util"
	teechain "github.com/computeflux/tee-provider/tee-chain"
	"go.dedis.ch/kyber/v4"
	"go.dedis.ch/kyber/v4/share"
)

// providerKeyResps 等待 channel 表：reqID → 应答 channel（含清理防泄漏）。
var (
	providerKeyResps   = make(map[uint64]chan *model.ReencryptProviderKeyRespMsg)
	providerKeyRespsMu sync.RWMutex
	providerKeyReqSeq  atomic.Uint64
)

// ProviderKeyReencryptTimeout 是等待门限份额的总超时（临时态，超时后调用方重试）。
const ProviderKeyReencryptTimeout = 30 * time.Second

// HandleSecretBox 处理 provider key 相关的 P2P 消息（ProviderKeyReq / ProviderKeyResp）。
// 返回 handled=false 表示不是本包负责的 payload（交给其它注册处理器）。
func HandleSecretBox(chain *teechain.TeeChain, mbox *model.SecretBox) (bool, error) {
	switch msg := mbox.Payload.(type) {
	case *model.SecretBox_ProviderKeyReq:
		return true, handleProviderKeyReqMsg(chain, mbox)
	case *model.SecretBox_ProviderKeyResp:
		return true, handleProviderKeyRespMsg(msg.ProviderKeyResp)
	default:
		return false, nil
	}
}

// ── P2P 分发分支 ────────────────────────────────────────────

// handleProviderKeyReqMsg 处理收到的 provider key 门限重加密请求：用本节点 DKG
// 私钥份额重加密请求中的承诺，并经 P2P 回一份 ProviderKeyResp。DKG 未就绪返回错误（请求方重试）。
func handleProviderKeyReqMsg(chain *teechain.TeeChain, mbox *model.SecretBox) error {
	msg := mbox.GetProviderKeyReq()
	if msg == nil {
		return fmt.Errorf("empty provider_key_req")
	}

	readerPub := teecrypto.PubKeyFromByte(msg.GetReaderPub())
	if readerPub == nil || readerPub.Point() == nil {
		return sendProviderKeyResp(chain, &model.ReencryptProviderKeyRespMsg{
			ReqId: msg.GetReqId(),
			Error: "invalid reader pubkey",
		}, mbox.From)
	}

	secret := &model.SecretStore{RawEncCmt: msg.GetRawEncCmt(), RawEncScrt: msg.GetRawEncScrt()}
	reply, err := reencryptSecretForReader(chain, secret, *readerPub)
	if err != nil {
		// 临时态：回报错误字符串，请求方视为可重试。
		return sendProviderKeyResp(chain, &model.ReencryptProviderKeyRespMsg{
			ReqId: msg.GetReqId(),
			Error: err.Error(),
		}, mbox.From)
	}

	rb := encodeReencryptReplyForProvider(reply)
	return sendProviderKeyResp(chain, &model.ReencryptProviderKeyRespMsg{
		ReqId: msg.GetReqId(),
		Reply: rb,
	}, mbox.From)
}

// handleProviderKeyRespMsg 处理收到的重加密应答：投递到等待 channel（无对应请求方则丢弃）。
func handleProviderKeyRespMsg(resp *model.ReencryptProviderKeyRespMsg) error {
	if resp == nil {
		return fmt.Errorf("empty provider_key_resp")
	}
	providerKeyRespsMu.RLock()
	ch, ok := providerKeyResps[resp.GetReqId()]
	providerKeyRespsMu.RUnlock()
	if !ok {
		return nil // 无对应等待方（请求方已超时/清理）
	}
	select {
	case ch <- resp:
		return nil
	default:
		return nil // channel 满或已不再读取
	}
}

// sendProviderKeyResp 经 P2P 把一份应答发回给 from（十六进制 P2P 公钥）。
func sendProviderKeyResp(chain *teechain.TeeChain, resp *model.ReencryptProviderKeyRespMsg, from string) error {
	fromPub, err := teecrypto.PubKeyFromHex(from)
	if err != nil {
		return fmt.Errorf("provider key resp: pubkey from hex: %w", err)
	}
	return chain.P2PSend(&model.PeerMsg{
		To: model.SendToNode(fromPub),
		Payload: &model.PeerMsg_SecretBox{
			SecretBox: &model.SecretBox{
				Payload: &model.SecretBox_ProviderKeyResp{ProviderKeyResp: resp},
			},
		},
	})
}

// ── 广播 + 汇聚 ─────────────────────────────────────────────

// ReencryptProviderKeyViaP2P 广播门限重加密请求、汇聚 ≥ t 份经验证回复并还原明文。
//
// 参数 encCmt/encScrt 是链上 EncryptedProviderKey 的门限密文（请求方已读到）。
// 返回语义（红线 R4）：
//   - 还原成功 → (plaintext, nil)；调用方负责 zeroize；
//   - DKG 未就绪 / 超时 / 份额不足 / Recover 失败 → 临时态错误，调用方稍后重试。
//
// 验证用**当前 epoch** commits（provider key 锚定当前 epoch，非创世）。
func ReencryptProviderKeyViaP2P(chain *teechain.TeeChain, keyID uint64, encCmt []byte, encScrt [][]byte) ([]byte, error) {
	// DKG 未初始化即临时态（不碰 DB，避免 SECRET_DB 未就绪时 panic）。
	if !chain.DKGInitialized() {
		return nil, fmt.Errorf("%w: dkg is nil", teechain.ErrDKGNotReady)
	}
	// 本节点 DKG 份额 / 群公钥 / 节点数与门限。DKG 未就绪即临时态。
	if _, err := chain.GetDkgPubkey(); err != nil {
		return nil, fmt.Errorf("%w: %v", teechain.ErrDKGNotReady, err)
	}
	n := chain.DKGNodeCount()
	if n == 0 {
		return nil, fmt.Errorf("%w: no dkg nodes", teechain.ErrDKGNotReady)
	}
	t := n - (n-1)/3

	validators, err := chain.ValidatorP2PKeys()
	if err != nil {
		return nil, fmt.Errorf("get validator p2p keys: %w", err)
	}
	if len(validators) == 0 {
		return nil, fmt.Errorf("%w: no validator p2p keys", teechain.ErrDKGNotReady)
	}

	// 本节点构造请求（含自签份额）+ reader 私钥。DKG 未就绪返回 ErrDKGNotReady。
	reqID := providerKeyReqSeq.Add(1)
	protoReq, readerPriv, selfReply, err := buildProviderKeyReq(chain, reqID, keyID, encCmt, encScrt)
	if err != nil {
		return nil, err
	}

	// 初始化等待 channel（容量 = 验证者数 + 1：P2P 自环回可能多收一份自己的应答），广播请求给全体。
	providerKeyRespsMu.Lock()
	providerKeyResps[reqID] = make(chan *model.ReencryptProviderKeyRespMsg, len(validators)+1)
	providerKeyRespsMu.Unlock()
	defer cleanupProviderKeyRespChannel(reqID)

	if err := chain.P2PSend(&model.PeerMsg{
		To: model.SendToNodes(validators),
		Payload: &model.PeerMsg_SecretBox{
			SecretBox: &model.SecretBox{
				Payload: &model.SecretBox_ProviderKeyReq{ProviderKeyReq: protoReq},
			},
		},
	}); err != nil {
		return nil, fmt.Errorf("broadcast provider key req: %w", err)
	}

	// 汇聚 ≥ t 份**唯一**份额（含自签那一份）。损坏/未通过校验的份额跳过（临时态）。
	//
	// 必须按份额索引 I 去重：Kyber RecoverCommit（xyCommit）按 I 建 map 去重，而 P2P
	// 自环回（bft-bridge doSend 中 To 命中本机时本地 Receive）会让同一节点应答出现
	// 多次；若只数 len(replies)，重复份额会提前凑满 t 导致退出，唯一索引不足 →
	// "not enough good public shares to reconstruct secret commitment"。
	deadline := time.After(ProviderKeyReencryptTimeout)
	replies := make([]*share.PubShare, 0, len(validators))
	seen := make(map[uint32]bool, len(validators))

	// 先把本节点自签份额纳入（已通过 Reencrypt 生成，作为第一份）。
	if selfReply != nil {
		replies = append(replies, selfReply)
		seen[selfReply.I] = true
	}

	for len(replies) < t {
		providerKeyRespsMu.RLock()
		ch, ok := providerKeyResps[reqID]
		providerKeyRespsMu.RUnlock()
		if !ok {
			return nil, fmt.Errorf("provider key resp channel gone for req %d", reqID)
		}
		select {
		case resp := <-ch:
			if resp.GetError() != "" {
				// 应答方临时失败：记录并继续等其它节点。
				util.LogWithYellow("ReencryptProviderKeyViaP2P", "peer transient error:", resp.GetError())
				continue
			}
			rpb := resp.GetReply()
			if rpb == nil {
				continue
			}
			ps, err := decodeProviderKeyReply(rpb)
			if err != nil {
				util.LogWithYellow("ReencryptProviderKeyViaP2P", "decode reply failed:", err)
				continue
			}
			// 用当前 epoch commits 校验。校验失败 = 该份额损坏，跳过（临时态）。
			if verr := verifyProviderKeyReply(protoReq, rpb); verr != nil {
				util.LogWithYellow("ReencryptProviderKeyViaP2P", "reply verify failed:", verr)
				continue
			}
			// 去重：同一索引可能因 P2P 自环回 / 网络重传收到多份，只有唯一索引计入门限。
			if seen[ps.Share.I] {
				continue
			}
			seen[ps.Share.I] = true
			replies = append(replies, &ps.Share)
		case <-deadline:
			util.LogError("ReencryptProviderKeyViaP2P", "timeout collecting provider key shares:", len(replies), "/", t)
			return nil, fmt.Errorf("%w: timeout collecting shares: got %d need %d", teechain.ErrDKGNotReady, len(replies), t)
		}
	}

	// 门限重建：Recover xncCmt + DecryptSecret。
	plaintext, err := decryptProviderKey(chain, encScrt, readerPriv, replies)
	if err != nil {
		return nil, err
	}
	return plaintext, nil
}

// cleanupProviderKeyRespChannel 删除并排空等待 channel，防 goroutine / 内存泄漏。
func cleanupProviderKeyRespChannel(reqID uint64) {
	providerKeyRespsMu.Lock()
	ch := providerKeyResps[reqID]
	delete(providerKeyResps, reqID)
	providerKeyRespsMu.Unlock()
	if ch == nil {
		return
	}
	for {
		select {
		case <-ch:
		default:
			return
		}
	}
}

// ── 辅助函数 ────────────────────────────────────────────────

// reencryptSecretForReader 用本节点 DKG 私钥份额对 secret 的承诺做重加密（reader 为入参公钥）。
// DKG 未就绪返回 ErrDKGNotReady。
func reencryptSecretForReader(chain *teechain.TeeChain, secret *model.SecretStore, readerPub teecrypto.PubKey) (*proxy_reenc.ReencryptReply, error) {
	dkgShare, err := chain.DKGShare()
	if err != nil {
		return nil, err
	}
	return proxy_reenc.Reencrypt(*dkgShare, secret, readerPub)
}

// buildProviderKeyReq 在发起节点本地构造 provider key 门限重加密请求：生成本节点
// reader 临时密钥对，并用本节点 DKG 私钥份额完成自己的那份重加密（自签）。
// 返回 proto 请求、reader 私钥标量、自签份额（供本地 Recover）。
func buildProviderKeyReq(chain *teechain.TeeChain, reqID, keyID uint64, encCmt []byte, encScrt [][]byte) (*model.ReencryptProviderKeyReqMsg, kyber.Scalar, *share.PubShare, error) {
	suite := ed25519Suite

	dkgShare, err := chain.DKGShare()
	if err != nil {
		return nil, nil, nil, err
	}

	readerPriv := suite.Scalar().Pick(suite.RandomStream())
	readerPubPoint := suite.Point().Mul(readerPriv, nil)
	readerPub, err := teecrypto.PubKeyFromPointWithSuite(readerPubPoint, teecrypto.SuiteEd25519)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("reader pubkey: %w", err)
	}

	secret := &model.SecretStore{RawEncCmt: encCmt, RawEncScrt: encScrt}
	selfReply, err := proxy_reenc.Reencrypt(*dkgShare, secret, *readerPub)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("self reencrypt: %w", err)
	}

	protoReq := &model.ReencryptProviderKeyReqMsg{
		ReqId:      reqID,
		KeyId:      keyID,
		ReaderPub:  readerPub.Byte(),
		RawEncCmt:  encCmt,
		RawEncScrt: encScrt,
		SelfReply:  &model.ReencryptReplyBytes{I: selfReply.Share.I, V: mustMarshalPoint(selfReply.Share.V), Chall: mustMarshalScalar(selfReply.Challenge), Proof: mustMarshalScalar(selfReply.Proof)},
	}
	return protoReq, readerPriv, &selfReply.Share, nil
}

// verifyProviderKeyReply 用当前 epoch 群承诺 + reader 公钥验证一份重加密回复。
func verifyProviderKeyReply(req *model.ReencryptProviderKeyReqMsg, rpb *model.ReencryptReplyBytes) error {
	suite := ed25519Suite

	// provider key 锚定当前 epoch：用当前 epoch commits（非创世）。
	commits, err := teechain.GetDkgCommits()
	if err != nil {
		return fmt.Errorf("%w: current dkg commits: %v", teechain.ErrDKGNotReady, err)
	}
	poly := share.NewPubPoly(suite, nil, commits.Public)

	readerPub := teecrypto.PubKeyFromByte(req.GetReaderPub())
	if readerPub == nil {
		return fmt.Errorf("invalid reader pubkey")
	}

	reply, err := decodeProviderKeyReply(rpb)
	if err != nil {
		return fmt.Errorf("decode reply: %w", err)
	}

	secret := &model.SecretStore{RawEncCmt: req.GetRawEncCmt(), RawEncScrt: req.GetRawEncScrt()}
	return proxy_reenc.Verify(poly, secret, *readerPub, reply)
}

// decryptProviderKey 从 ≥ t 份已验证份额 Recover xncCmt + DecryptSecret 还原明文。
// 失败均为临时态（份额不足 / Recover 失败 / DecryptSecret 失败），调用方重试。
func decryptProviderKey(chain *teechain.TeeChain, encScrt [][]byte, readerPriv kyber.Scalar, replies []*share.PubShare) ([]byte, error) {
	suite := ed25519Suite

	dkgPub, err := chain.GetDkgPubkey()
	if err != nil {
		return nil, fmt.Errorf("%w: get dkg pubkey: %v", teechain.ErrDKGNotReady, err)
	}
	dkgPk := teecrypto.PubKeyFromByte(dkgPub.ToBytes())
	if dkgPk == nil || dkgPk.Point() == nil {
		return nil, fmt.Errorf("%w: invalid dkg pubkey", teechain.ErrDKGNotReady)
	}

	n := chain.DKGNodeCount()
	t := n - (n-1)/3
	if len(replies) < t {
		return nil, fmt.Errorf("%w: insufficient shares: got %d need %d", teechain.ErrDKGNotReady, len(replies), t)
	}

	xncCmt, err := proxy_reenc.Recover(suite, replies, uint32(t), uint32(n))
	if err != nil {
		return nil, fmt.Errorf("recover reencrypt commit: %w", err)
	}

	points := make([]kyber.Point, 0, len(encScrt))
	for _, b := range encScrt {
		p := suite.Point()
		if err := p.UnmarshalBinary(b); err != nil {
			return nil, fmt.Errorf("unmarshal encScrt: %w", err)
		}
		points = append(points, p)
	}

	plaintext, err := proxy_reenc.DecryptSecret(suite, points, dkgPk.Point(), xncCmt, readerPriv)
	if err != nil {
		return nil, fmt.Errorf("decrypt provider key: %w", err)
	}
	return plaintext, nil
}

// decodeProviderKeyReply 把 proto 回复解码为 proxy_reenc.ReencryptReply。
func decodeProviderKeyReply(rpb *model.ReencryptReplyBytes) (*proxy_reenc.ReencryptReply, error) {
	suite := ed25519Suite

	v := suite.Point()
	if err := v.UnmarshalBinary(rpb.GetV()); err != nil {
		return nil, fmt.Errorf("unmarshal share.V: %w", err)
	}
	chall := suite.Scalar()
	if err := chall.UnmarshalBinary(rpb.GetChall()); err != nil {
		return nil, fmt.Errorf("unmarshal challenge: %w", err)
	}
	proof := suite.Scalar()
	if err := proof.UnmarshalBinary(rpb.GetProof()); err != nil {
		return nil, fmt.Errorf("unmarshal proof: %w", err)
	}
	return &proxy_reenc.ReencryptReply{
		Share:     share.PubShare{I: rpb.GetI(), V: v},
		Challenge: chall,
		Proof:     proof,
	}, nil
}

// encodeReencryptReplyForProvider 把 ReencryptReply 转为 proto 字节消息。
func encodeReencryptReplyForProvider(r *proxy_reenc.ReencryptReply) *model.ReencryptReplyBytes {
	return &model.ReencryptReplyBytes{
		I:     r.Share.I,
		V:     mustMarshalPoint(r.Share.V),
		Chall: mustMarshalScalar(r.Challenge),
		Proof: mustMarshalScalar(r.Proof),
	}
}

// mustMarshalPoint 序列化 kyber.Point（失败返回 nil；调用方应保证非 nil point）。
func mustMarshalPoint(p kyber.Point) []byte {
	if p == nil {
		return nil
	}
	b, err := p.MarshalBinary()
	if err != nil {
		return nil
	}
	return b
}

// mustMarshalScalar 序列化 kyber.Scalar（失败返回 nil）。
func mustMarshalScalar(s kyber.Scalar) []byte {
	if s == nil {
		return nil
	}
	b, err := s.MarshalBinary()
	if err != nil {
		return nil
	}
	return b
}
