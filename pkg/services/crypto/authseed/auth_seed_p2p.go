package authseed

// auth seed 的 P2P 份额收集接线：DKG 就绪后，各节点经 P2P 广播门限重加密请求、
// 汇聚 ≥ t 份回复、重建 seed、校验 seedCheck。区分三种失败（方案 D4/R4）：
//   - DKG 未就绪 / 超时 / 份额不足  = 临时态，返回可重试错误；
//   - 重建成功但 seedCheck 不匹配    = 有害态（ErrSeedCorrupt），调用方应触发退出。
//
// P2P 订阅仍由 tee-chain 的 "secret" 主题分发到本包的 HandleSecretBox
// （通过 tee-chain.RegisterSecretBoxHandler 注册），收发行为不变。
// 用独立的等待 channel 表（authSeedResps）与当前 epoch commits 校验
// （与应答方签名份额同代；seed 密封仍锚定创世公钥，群秘密跨轮换不变）。
// 设计见 docs/encryption-design.md §4。

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	teecrypto "github.com/computeflux/tee-provider/pkg/crypto"
	"github.com/computeflux/tee-provider/pkg/model"
	"github.com/computeflux/tee-provider/pkg/util"
	teechain "github.com/computeflux/tee-provider/tee-chain"
	cauth "github.com/computeflux/tee-provider/tee-chain/runtime/module/auth"
)

// ErrSeedCorrupt 表示门限解密重建出的 seed 与链上 seedCheck 承诺不匹配：
// 判定为有害态（数据被篡改或群密钥错配），调用方应触发节点退出，不得重试。
var ErrSeedCorrupt = errors.New("auth seed corrupt: seedCheck mismatch")

// authSeed 等待 channel 表：reqID → 应答 channel（含清理防泄漏）。
var (
	authSeedResps   = make(map[uint64]chan *model.ReencryptAuthSeedRespMsg)
	authSeedRespsMu sync.RWMutex
	authSeedReqSeq  atomic.Uint64
)

// HandleSecretBox 处理 auth seed 相关的 P2P 消息（AuthSeedReq / AuthSeedResp）。
// 返回 handled=false 表示不是本包负责的 payload（交给其它注册处理器）。
func HandleSecretBox(chain *teechain.TeeChain, mbox *model.SecretBox) (bool, error) {
	switch msg := mbox.Payload.(type) {
	case *model.SecretBox_AuthSeedReq:
		return true, handleAuthSeedReqMsg(chain, mbox)
	case *model.SecretBox_AuthSeedResp:
		return true, handleAuthSeedRespMsg(msg.AuthSeedResp)
	default:
		return false, nil
	}
}

// ── P2P 分发分支 ────────────────────────────────────────────

// handleAuthSeedReqMsg 处理收到的 auth seed 门限重加密请求：用本节点 DKG 私钥份额
// 重加密请求中的承诺，并经 P2P 回一份 AuthSeedResp。DKG 未就绪返回错误（请求方重试）。
func handleAuthSeedReqMsg(chain *teechain.TeeChain, mbox *model.SecretBox) error {
	msg := mbox.GetAuthSeedReq()
	if msg == nil {
		return fmt.Errorf("empty auth_seed_req")
	}

	req := &ReencryptAuthSeedReq{
		ReqID:      msg.GetReqId(),
		NameSpace:  msg.GetNameSpace(),
		Index:      msg.GetIndex(),
		ReaderPub:  msg.GetReaderPub(),
		RawEncCmt:  msg.GetRawEncCmt(),
		RawEncScrt: msg.GetRawEncScrt(),
		SeedCheck:  msg.GetSeedCheck(),
	}

	reply, err := HandleReencryptAuthSeedReq(chain, req)
	if err != nil {
		// 临时态：回报错误字符串，请求方视为可重试。
		return sendAuthSeedResp(chain, &model.ReencryptAuthSeedRespMsg{
			ReqId: msg.GetReqId(),
			Error: err.Error(),
		}, mbox.From)
	}

	rb := reply.Reply
	if rb == nil {
		return sendAuthSeedResp(chain, &model.ReencryptAuthSeedRespMsg{
			ReqId: msg.GetReqId(),
			Error: "empty reply",
		}, mbox.From)
	}
	return sendAuthSeedResp(chain, &model.ReencryptAuthSeedRespMsg{
		ReqId: msg.GetReqId(),
		Reply: &model.ReencryptReplyBytes{I: rb.I, V: rb.V, Chall: rb.Chall, Proof: rb.Proof},
	}, mbox.From)
}

// handleAuthSeedRespMsg 处理收到的重加密应答：投递到等待 channel（无对应请求方则丢弃）。
func handleAuthSeedRespMsg(resp *model.ReencryptAuthSeedRespMsg) error {
	if resp == nil {
		return fmt.Errorf("empty auth_seed_resp")
	}
	authSeedRespsMu.RLock()
	ch, ok := authSeedResps[resp.GetReqId()]
	authSeedRespsMu.RUnlock()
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

// sendAuthSeedResp 经 P2P 把一份应答发回给 from（十六进制 P2P 公钥）。
func sendAuthSeedResp(chain *teechain.TeeChain, resp *model.ReencryptAuthSeedRespMsg, from string) error {
	fromPub, err := teecrypto.PubKeyFromHex(from)
	if err != nil {
		return fmt.Errorf("auth seed resp: pubkey from hex: %w", err)
	}
	return chain.P2PSend(&model.PeerMsg{
		To: model.SendToNode(fromPub),
		Payload: &model.PeerMsg_SecretBox{
			SecretBox: &model.SecretBox{
				Payload: &model.SecretBox_AuthSeedResp{AuthSeedResp: resp},
			},
		},
	})
}

// ── 广播 + 汇聚 ─────────────────────────────────────────────

// AuthSeedReencryptTimeout 是等待门限份额的总超时（临时态，超时后调用方重试）。
const AuthSeedReencryptTimeout = 30 * time.Second

// ReencryptAuthSeedViaP2P 广播门限重加密请求、汇聚 ≥ t 份经验证回复并重建明文 seed。
// 返回语义（方案 D4）：
//   - 重建成功且 seedCheck 通过 → (seed, false, nil)；
//   - 重建成功但 seedCheck 不匹配 → (nil, true, ErrSeedCorrupt)（有害态，应退出）；
//   - DKG 未就绪 / 链上无 seed / 超时 / 份额不足 → 临时态错误，调用方稍后重试。
func ReencryptAuthSeedViaP2P(chain *teechain.TeeChain, sealed *cauth.AuthSeedStore) (seed []byte, seedCorrupt bool, err error) {
	if sealed == nil {
		return nil, false, ErrSeedNotSealed
	}

	// 本节点 DKG 份额 / 群公钥 / 节点数与门限。DKG 未就绪即临时态。
	if _, err := chain.GetDkgPubkey(); err != nil {
		return nil, false, fmt.Errorf("%w: %v", teechain.ErrDKGNotReady, err)
	}
	n := chain.DKGNodeCount()
	if n == 0 {
		return nil, false, fmt.Errorf("%w: no dkg nodes", teechain.ErrDKGNotReady)
	}
	t := n - (n-1)/3

	validators, err := chain.ValidatorP2PKeys()
	if err != nil {
		return nil, false, fmt.Errorf("get validator p2p keys: %w", err)
	}
	if len(validators) == 0 {
		return nil, false, fmt.Errorf("%w: no validator p2p keys", teechain.ErrDKGNotReady)
	}

	// 本节点构造请求（含自签份额）+ reader 私钥。DKG 未就绪返回 ErrDKGNotReady。
	reqID := authSeedReqSeq.Add(1)
	req, readerPriv, err := BuildReencryptAuthSeedReq(chain, reqID, sealed.RawEncCmt, sealed.RawEncScrt, sealed.SeedCheck)
	if err != nil {
		return nil, false, err
	}
	protoReq := &model.ReencryptAuthSeedReqMsg{
		ReqId:      req.ReqID,
		NameSpace:  req.NameSpace,
		Index:      req.Index,
		ReaderPub:  req.ReaderPub,
		RawEncCmt:  req.RawEncCmt,
		RawEncScrt: req.RawEncScrt,
		SeedCheck:  req.SeedCheck,
		SelfReply:  selfReplyToProto(req.SelfReply),
	}

	// 初始化等待 channel（容量 = 验证者数 + 1：P2P 自环回可能多收一份自己的应答），广播请求给全体。
	authSeedRespsMu.Lock()
	authSeedResps[reqID] = make(chan *model.ReencryptAuthSeedRespMsg, len(validators)+1)
	authSeedRespsMu.Unlock()
	defer cleanupAuthSeedRespChannel(reqID)

	if err := chain.P2PSend(&model.PeerMsg{
		To: model.SendToNodes(validators),
		Payload: &model.PeerMsg_SecretBox{
			SecretBox: &model.SecretBox{
				Payload: &model.SecretBox_AuthSeedReq{AuthSeedReq: protoReq},
			},
		},
	}); err != nil {
		return nil, false, fmt.Errorf("broadcast auth seed req: %w", err)
	}

	// 汇聚 ≥ t 份**唯一**份额（含自签那一份）。损坏/未通过校验的份额跳过（临时态）。
	//
	// 必须按份额索引 I 去重：Kyber RecoverCommit（xyCommit）按 I 建 map 去重，而 P2P
	// 自环回（bft-bridge doSend 中 To 命中本机时本地 Receive）会让同一节点应答出现
	// 多次；若只数 len(replies)，重复份额会提前凑满 t 导致退出，唯一索引不足 →
	// "not enough good public shares to reconstruct secret commitment"。
	deadline := time.After(AuthSeedReencryptTimeout)
	replies := make([]*reencReplyBytes, 0, len(validators))
	seen := make(map[uint32]bool, len(validators))

	// 先把本节点自签份额纳入（已通过 Reencrypt 生成，作为第一份）。
	if req.SelfReply != nil {
		replies = append(replies, req.SelfReply)
		seen[req.SelfReply.I] = true
	}

	for len(replies) < t {
		authSeedRespsMu.RLock()
		ch, ok := authSeedResps[reqID]
		authSeedRespsMu.RUnlock()
		if !ok {
			return nil, false, fmt.Errorf("auth seed resp channel gone for req %d", reqID)
		}
		select {
		case resp := <-ch:
			if resp.GetError() != "" {
				// 应答方临时失败：记录并继续等其它节点。
				util.LogWithYellow("ReencryptAuthSeedViaP2P", "peer transient error:", resp.GetError())
				continue
			}
			rpb := resp.GetReply()
			if rpb == nil {
				continue
			}
			rb := &reencReplyBytes{I: rpb.GetI(), V: rpb.GetV(), Chall: rpb.GetChall(), Proof: rpb.GetProof()}
			// 用当前 epoch commits 校验（与应答方签名份额同代）。校验失败 = 该份额损坏，跳过（临时态）。
			if verr := VerifyReencryptAuthSeedReply(req, rb); verr != nil {
				util.LogWithYellow("ReencryptAuthSeedViaP2P", "reply verify failed:", verr)
				continue
			}
			// 去重：同一索引可能因 P2P 自环回 / 网络重传收到多份，只有唯一索引计入门限。
			if seen[rb.I] {
				continue
			}
			seen[rb.I] = true
			replies = append(replies, rb)
		case <-deadline:
			util.LogError("ReencryptAuthSeedViaP2P", "timeout collecting auth seed shares:", len(replies), "/", t)
			return nil, false, fmt.Errorf("%w: timeout collecting shares: got %d need %d", teechain.ErrDKGNotReady, len(replies), t)
		}
	}

	// 门限重建 + seedCheck 校验。
	seed, corrupt, err := DecryptAuthSeed(chain, req, readerPriv, replies)
	if corrupt {
		return nil, true, fmt.Errorf("%w: %v", ErrSeedCorrupt, err)
	}
	if err != nil {
		return nil, false, err
	}
	return seed, false, nil
}

// cleanupAuthSeedRespChannel 删除并排空等待 channel，防 goroutine / 内存泄漏。
func cleanupAuthSeedRespChannel(reqID uint64) {
	authSeedRespsMu.Lock()
	ch := authSeedResps[reqID]
	delete(authSeedResps, reqID)
	authSeedRespsMu.Unlock()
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

// selfReplyToProto 把本地 reencReplyBytes 转为 proto 消息（nil 安全）。
func selfReplyToProto(rb *reencReplyBytes) *model.ReencryptReplyBytes {
	if rb == nil {
		return nil
	}
	return &model.ReencryptReplyBytes{I: rb.I, V: rb.V, Chall: rb.Chall, Proof: rb.Proof}
}
