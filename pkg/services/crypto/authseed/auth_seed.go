// Package authseed 是 auth seed 的门限密封/解密原语与初始化（从 tee-chain 迁出）。
//
// DKG 门限密封的 auth seed：创世后由 GQL initAuthSeed 触发，enclave 内随机生成
// seed → 创世世代群公钥门限加密 → 密文（encCmt/encScrt）+ seedCheck 以系统交易
// 写链；各节点用本节点 DKG 私钥份额对承诺做门限重加密，凑齐门限份额重建 seed，
// 校验 seedCheck 后派生密钥。
//
// 共识路径不产生任何随机：seed 由 GQL 触发时在服务层生成，密文是调用方传入的
// 确定性字节，合约只搬运。只有凑齐 ≥ 门限份额的节点集合才能重建 seed。
// 设计见 docs/encryption-design.md §4。
package authseed

import (
	"bytes"
	"errors"
	"fmt"

	teecrypto "github.com/computeflux/tee-provider/pkg/crypto"
	"github.com/computeflux/tee-provider/pkg/model"
	proxy_reenc "github.com/computeflux/tee-provider/pkg/proxy-reenc"
	teechain "github.com/computeflux/tee-provider/tee-chain"
	"github.com/computeflux/tee-provider/tee-chain/runtime/store"
	"go.dedis.ch/kyber/v4"
	"go.dedis.ch/kyber/v4/share"
	"go.dedis.ch/kyber/v4/suites"
	"golang.org/x/crypto/blake2b"
)

const (
	authSeedLabel = "auth-seed"
	authSeedIdx   = uint64(0)
)

// ErrSeedNotSealed 表示链上还没有密封的 seed（首次 set_seed 尚未上链）。
var ErrSeedNotSealed = errors.New("auth seed not sealed on chain yet")

// SealAuthSeed 用当前创世世代 DKG 群公钥门限加密 seed，返回可直接喂给
// auth.set_seed 的三参数（encCmt, encScrt, seedCheck）。seedCheck 由 seed 确定性
// 派生（blake2b-256），无需调用方传入。
//
// ⚠️ 锚定不变式：必须在创世后首个 DKG 就绪时调用（此时 GetDkgPubkey() 就是创世代群
// 公钥）。纪元轮换后 GetDkgPubkey() 会变成新纪元群公钥，绝不可用它加密 seed。
func SealAuthSeed(chain *teechain.TeeChain, seed []byte) (encCmt []byte, encScrt [][]byte, seedCheck []byte, err error) {
	suite := newEd25519Suite()
	dkgPub, err := chain.GetDkgPubkey()
	if err != nil {
		return nil, nil, nil, fmt.Errorf("%w: get dkg pubkey: %v", teechain.ErrDKGNotReady, err)
	}
	dkgPk := teecrypto.PubKeyFromByte(dkgPub.ToBytes())
	if dkgPk == nil || dkgPk.Point() == nil {
		return nil, nil, nil, fmt.Errorf("%w: invalid dkg pubkey", teechain.ErrDKGNotReady)
	}

	cmt, scrt := proxy_reenc.EncryptSecret(suite, dkgPk.Point(), seed)

	cmtBytes, err := cmt.MarshalBinary()
	if err != nil {
		return nil, nil, nil, fmt.Errorf("marshal encCmt: %w", err)
	}
	scrtBytes := make([][]byte, len(scrt))
	for i, p := range scrt {
		b, err := p.MarshalBinary()
		if err != nil {
			return nil, nil, nil, fmt.Errorf("marshal encScrt[%d]: %w", i, err)
		}
		scrtBytes[i] = b
	}

	h := blake2b.Sum256(append([]byte(authSeedLabel), seed...))
	return cmtBytes, scrtBytes, h[:], nil
}

// ReencryptAuthSeedReq 是本节点向全体 DKG 节点广播的门限重加密请求。
type ReencryptAuthSeedReq struct {
	ReqID      uint64           `json:"req_id"`
	NameSpace  []byte           `json:"name_space"`   // 20-byte reader id（固定为 auth seed reader）
	Index      uint64           `json:"index"`        // secret index（authSeedIdx）
	ReaderPub  []byte           `json:"reader_pub"`   // reader 临时公钥（Ed25519 点，32B）
	RawEncCmt  []byte           `json:"raw_enc_cmt"`  // 创世世代密文承诺
	RawEncScrt [][]byte         `json:"raw_enc_scrt"` // 创世世代加密密钥切片
	SeedCheck  []byte           `json:"seed_check"`   // 解密后校验承诺
	SelfReply  *reencReplyBytes `json:"self_reply"`   // 本节点份额的重加密回复（自签）
}

// reencReplyBytes 是 ReencryptReply 的字节编码（Recover 只需 Share.I/Share.V）。
type reencReplyBytes struct {
	I     uint32 `json:"i"`
	V     []byte `json:"v"`
	Chall []byte `json:"challenge"`
	Proof []byte `json:"proof"`
}

// ReencryptAuthSeedReply 是收到节点对 ReencryptAuthSeedReq 的回复。
type ReencryptAuthSeedReply struct {
	ReqID uint64           `json:"req_id"`
	From  []byte           `json:"from"` // 应答节点的 P2P 公钥
	Reply *reencReplyBytes `json:"reply"`
	Err   string           `json:"err,omitempty"`
}

// BuildReencryptAuthSeedReq 在发起节点本地构造门限重加密请求：生成本节点 reader
// 临时密钥对，并用本节点 DKG 私钥份额完成自己的那份重加密（自签）。返回请求与
// reader 私钥标量（重建 seed 时用，见 DecryptAuthSeed）。DKG 未就绪返回 ErrDKGNotReady。
func BuildReencryptAuthSeedReq(chain *teechain.TeeChain, reqID uint64, encCmt []byte, encScrt [][]byte, seedCheck []byte) (*ReencryptAuthSeedReq, kyber.Scalar, error) {
	suite := newEd25519Suite()

	dkgShare, err := chain.DKGShare()
	if err != nil {
		return nil, nil, err
	}

	readerPriv := suite.Scalar().Pick(suite.RandomStream())
	readerPub, err := teecrypto.PubKeyFromPointWithSuite(suite.Point().Mul(readerPriv, nil), teecrypto.SuiteEd25519)
	if err != nil {
		return nil, nil, fmt.Errorf("reader pubkey: %w", err)
	}

	secret := &model.SecretStore{RawEncCmt: encCmt, RawEncScrt: encScrt}
	selfReply, err := proxy_reenc.Reencrypt(*dkgShare, secret, *readerPub)
	if err != nil {
		return nil, nil, fmt.Errorf("self reencrypt: %w", err)
	}
	selfBytes, err := encodeReencReply(selfReply)
	if err != nil {
		return nil, nil, fmt.Errorf("encode self reply: %w", err)
	}

	ns, err := authSeedReaderID()
	if err != nil {
		return nil, nil, err
	}

	return &ReencryptAuthSeedReq{
		ReqID:      reqID,
		NameSpace:  ns[:],
		Index:      authSeedIdx,
		ReaderPub:  readerPub.Byte(),
		RawEncCmt:  encCmt,
		RawEncScrt: encScrt,
		SeedCheck:  seedCheck,
		SelfReply:  selfBytes,
	}, readerPriv, nil
}

// HandleReencryptAuthSeedReq 处理收到的门限重加密请求：用本节点 DKG 私钥份额对请求
// 中的承诺做重加密并返回回复。请求方需自行验证回复（VerifyReencryptAuthSeedReply）。
// DKG 未就绪返回 ErrDKGNotReady（临时态，请求方重试）。
func HandleReencryptAuthSeedReq(chain *teechain.TeeChain, req *ReencryptAuthSeedReq) (*ReencryptAuthSeedReply, error) {
	dkgShare, err := chain.DKGShare()
	if err != nil {
		return nil, err
	}

	readerPub := teecrypto.PubKeyFromByte(req.ReaderPub)
	if readerPub == nil || readerPub.Point() == nil {
		return nil, fmt.Errorf("invalid reader pubkey")
	}

	secret := &model.SecretStore{RawEncCmt: req.RawEncCmt, RawEncScrt: req.RawEncScrt}
	reply, err := proxy_reenc.Reencrypt(*dkgShare, secret, *readerPub)
	if err != nil {
		return nil, fmt.Errorf("reencrypt: %w", err)
	}
	replyBytes, err := encodeReencReply(reply)
	if err != nil {
		return nil, fmt.Errorf("encode reply: %w", err)
	}

	return &ReencryptAuthSeedReply{ReqID: req.ReqID, Reply: replyBytes}, nil
}

// VerifyReencryptAuthSeedReply 用当前 epoch 群承诺 + reader 公钥验证一份重加密回复。
//
// ⚠️ 校验锚点用当前 epoch commits（GetDkgCommits），与 provider key 的
// verifyProviderKeyReply 对齐；不用创世 commits（2026-12-15 修复）：epoch 轮换是
// proactive secret sharing——个体份额刷新、群秘密/群公钥不变（当前轮换体系的
// 基础），应答方用当前份额签名，校验必须用同代 commits；用创世 commits 会在首次
// 轮换后必然 "failed verification"（v2 事故根因，seed 永远解不开）。seed 密文虽用
// 创世群公钥密封，但群公钥值恒定，当前份额同样能重建。创世锚点
// （DKG_GENESIS_PUB_KEY/COMMITS）仍用于密封侧（SealAuthSeed）与注入就绪门控。
// 若将来验证者集合变化（群秘密轮换），seedCheck 必不匹配 → 有害态（ErrSeedCorrupt），
// 届时需另立设计。
func VerifyReencryptAuthSeedReply(req *ReencryptAuthSeedReq, reply *reencReplyBytes) error {
	suite := newEd25519Suite()

	commits, err := teechain.GetDkgCommits()
	if err != nil {
		return fmt.Errorf("%w: current dkg commits: %v", teechain.ErrDKGNotReady, err)
	}
	poly := share.NewPubPoly(suite, nil, commits.Public)

	readerPub := teecrypto.PubKeyFromByte(req.ReaderPub)
	if readerPub == nil {
		return fmt.Errorf("invalid reader pubkey")
	}

	decoded, err := decodeReencReply(reply, suite)
	if err != nil {
		return fmt.Errorf("decode reply: %w", err)
	}

	secret := &model.SecretStore{RawEncCmt: req.RawEncCmt, RawEncScrt: req.RawEncScrt}
	return proxy_reenc.Verify(poly, secret, *readerPub, decoded)
}

// DecryptAuthSeed 从 ≥ 门限份已验证的重加密回复重建明文 seed，并校验 seedCheck。
// 返回的 error 语义（方案 D4）：
//   - ErrDKGNotReady / 份额不足 / Recover 失败 → 临时态，调用方重试；
//   - 重建成功但 seedCheck 不匹配 → 判定有害（seedCorrupt=true），调用方应退出。
func DecryptAuthSeed(
	chain *teechain.TeeChain,
	req *ReencryptAuthSeedReq,
	readerPriv kyber.Scalar,
	replies []*reencReplyBytes,
) (seed []byte, seedCorrupt bool, err error) {
	suite := newEd25519Suite()

	dkgPub, err := chain.GetDkgPubkey()
	if err != nil {
		return nil, false, fmt.Errorf("%w: get dkg pubkey: %v", teechain.ErrDKGNotReady, err)
	}
	dkgPk := teecrypto.PubKeyFromByte(dkgPub.ToBytes())
	if dkgPk == nil || dkgPk.Point() == nil {
		return nil, false, fmt.Errorf("%w: invalid dkg pubkey", teechain.ErrDKGNotReady)
	}

	n := chain.DKGNodeCount()
	t := n - (n-1)/3

	pubShares := make([]*share.PubShare, 0, len(replies))
	for _, rb := range replies {
		if rb == nil || rb.V == nil {
			continue
		}
		v := suite.Point()
		if err := v.UnmarshalBinary(rb.V); err != nil {
			continue // 损坏份额：跳过（临时态，非有害）
		}
		pubShares = append(pubShares, &share.PubShare{I: rb.I, V: v})
	}
	if len(pubShares) < t {
		return nil, false, fmt.Errorf("%w: insufficient shares: got %d need %d", teechain.ErrDKGNotReady, len(pubShares), t)
	}

	xncCmt, err := proxy_reenc.Recover(suite, pubShares, uint32(t), uint32(n))
	if err != nil {
		return nil, false, fmt.Errorf("recover reencrypt commit: %w", err)
	}

	encScrt := make([]kyber.Point, 0, len(req.RawEncScrt))
	for _, b := range req.RawEncScrt {
		p := suite.Point()
		if err := p.UnmarshalBinary(b); err != nil {
			return nil, false, fmt.Errorf("unmarshal encScrt: %w", err)
		}
		encScrt = append(encScrt, p)
	}

	seed, err = proxy_reenc.DecryptSecret(suite, encScrt, dkgPk.Point(), xncCmt, readerPriv)
	if err != nil {
		return nil, false, fmt.Errorf("decrypt secret: %w", err)
	}

	h := blake2b.Sum256(append([]byte(authSeedLabel), seed...))
	if !bytes.Equal(h[:], req.SeedCheck) {
		return seed, true, fmt.Errorf("seed check mismatch")
	}
	return seed, false, nil
}

// DecryptAuthSeed 从 ≥ 门限份已验证的重加密回复重建明文 seed，并校验 seedCheck。
// CallbySystem 为真），写入链上密文 seed。由 GQL initAuthSeed 触发。
func SubmitAuthSeedTx(chain *teechain.TeeChain, nonce uint64, encCmt []byte, encScrt [][]byte, seedCheck []byte) error {
	call := &model.SysCall{Payload: &model.SysCall_Contract{Contract: &model.ContractCall{
		Name:   []byte("auth"),
		Method: store.MethodToSelectorBytes("set_seed"),
		Args:   seedArgs(encCmt, encScrt, seedCheck),
		Nonce:  nonce,
	}}}
	return chain.SignAndSubmitSystemTx(call)
}

// ── helpers ────────────────────────────────────────────────

func seedArgs(encCmt []byte, encScrt [][]byte, seedCheck []byte) [][]byte {
	cmtB, _ := store.ScaleEncode(encCmt)
	scrtB, _ := store.ScaleEncode(encScrt)
	chkB, _ := store.ScaleEncode(seedCheck)
	return [][]byte{cmtB, scrtB, chkB}
}

func encodeReencReply(r *proxy_reenc.ReencryptReply) (*reencReplyBytes, error) {
	v, err := r.Share.V.MarshalBinary()
	if err != nil {
		return nil, fmt.Errorf("marshal share.V: %w", err)
	}
	c, err := r.Challenge.MarshalBinary()
	if err != nil {
		return nil, fmt.Errorf("marshal challenge: %w", err)
	}
	p, err := r.Proof.MarshalBinary()
	if err != nil {
		return nil, fmt.Errorf("marshal proof: %w", err)
	}
	return &reencReplyBytes{I: r.Share.I, V: v, Chall: c, Proof: p}, nil
}

func decodeReencReply(rb *reencReplyBytes, suite suites.Suite) (*proxy_reenc.ReencryptReply, error) {
	v := suite.Point()
	if err := v.UnmarshalBinary(rb.V); err != nil {
		return nil, fmt.Errorf("unmarshal share.V: %w", err)
	}
	chall := suite.Scalar()
	if err := chall.UnmarshalBinary(rb.Chall); err != nil {
		return nil, fmt.Errorf("unmarshal challenge: %w", err)
	}
	proof := suite.Scalar()
	if err := proof.UnmarshalBinary(rb.Proof); err != nil {
		return nil, fmt.Errorf("unmarshal proof: %w", err)
	}
	return &proxy_reenc.ReencryptReply{
		Share:     share.PubShare{I: rb.I, V: v},
		Challenge: chall,
		Proof:     proof,
	}, nil
}

// authSeedReaderID 返回固定的 auth seed reader 命名空间（20 字节）。
func authSeedReaderID() ([20]byte, error) {
	var id [20]byte
	h := blake2b.Sum256([]byte("tee-auth-seed-reader"))
	copy(id[:], h[:20])
	return id, nil
}

// newEd25519Suite 返回门限重加密所用的 Ed25519 套件（与 DKG / proxy-reenc 一致）。
func newEd25519Suite() suites.Suite {
	return suites.MustFind("Ed25519")
}
