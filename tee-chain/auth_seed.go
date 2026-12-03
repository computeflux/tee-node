package teechain

// DKG 门限密封的 auth seed：链下生成随机 seed → 用**创世世代** DKG 群公钥门限加密
// → 密文（encCmt/encScrt）+ seedCheck 以系统交易写链；DKG 就绪后各节点用本节点
// DKG 私钥份额对承诺做门限重加密，凑齐门限份额重建 seed，校验 seedCheck 后派生密钥。
//
// 共识路径不产生任何随机：seed 由链下生成，密文是调用方传入的确定性字节，合约只搬运。
// 只有凑齐 ≥ 门限份额的节点集合才能重建 seed（信任边界收紧到「≥2/3+1 节点协同」）。
// 设计见 docs/auth/auth-seed-management-plan.md。

import (
	"bytes"
	"errors"
	"fmt"

	dkgtypes "github.com/computeflux/tee-provider/pkg/dkg/types"
	"github.com/computeflux/tee-provider/pkg/model"
	proxy_reenc "github.com/computeflux/tee-provider/pkg/proxy-reenc"
	"github.com/computeflux/tee-provider/pkg/types/chaintypes"
	teecrypto "github.com/computeflux/tee-provider/pkg/types/crypto"
	contracts "github.com/computeflux/tee-provider/tee-chain/runtime"
	"github.com/computeflux/tee-provider/tee-chain/runtime/module/auth"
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

var (
	// ErrDKGNotReady 表示 DKG 尚未就绪（群密钥/份额未生成）。调用方应视为临时态，
	// 稍后重试，不得据此判定节点有害。
	ErrDKGNotReady = errors.New("dkg not ready")
	// ErrSeedNotSealed 表示链上还没有密封的 seed（首次 set_seed 尚未上链）。
	ErrSeedNotSealed = errors.New("auth seed not sealed on chain yet")
)

// SealAuthSeed 用当前创世世代 DKG 群公钥门限加密 seed，返回可直接喂给
// auth.set_seed 的三参数（encCmt, encScrt, seedCheck）。seedCheck 由 seed 确定性
// 派生（blake2b-256），无需调用方传入。
//
// ⚠️ 锚定不变式：必须在创世后首个 DKG 就绪时调用（此时 GetDkgPubkey() 就是创世代群
// 公钥）。纪元轮换后 GetDkgPubkey() 会变成新纪元群公钥，绝不可用它加密 seed。
func SealAuthSeed(chain *TeeChain, seed []byte) (encCmt []byte, encScrt [][]byte, seedCheck []byte, err error) {
	suite := newEd25519Suite()
	dkgPub, err := chain.GetDkgPubkey()
	if err != nil {
		return nil, nil, nil, fmt.Errorf("%w: get dkg pubkey: %v", ErrDKGNotReady, err)
	}
	dkgPk := teecrypto.PubKeyFromByte(dkgPub.ToBytes())
	if dkgPk == nil || dkgPk.Point() == nil {
		return nil, nil, nil, fmt.Errorf("%w: invalid dkg pubkey", ErrDKGNotReady)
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
func (app *TeeChain) BuildReencryptAuthSeedReq(reqID uint64, encCmt []byte, encScrt [][]byte, seedCheck []byte) (*ReencryptAuthSeedReq, kyber.Scalar, error) {
	suite := newEd25519Suite()

	dkgShare, err := app.dkgShare()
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
func (app *TeeChain) HandleReencryptAuthSeedReq(req *ReencryptAuthSeedReq) (*ReencryptAuthSeedReply, error) {
	dkgShare, err := app.dkgShare()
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

// VerifyReencryptAuthSeedReply 用创世世代群承诺 + reader 公钥验证一份重加密回复。
func VerifyReencryptAuthSeedReply(req *ReencryptAuthSeedReq, reply *reencReplyBytes) error {
	suite := newEd25519Suite()

	commits, err := GetGenesisDkgCommits()
	if err != nil {
		return fmt.Errorf("%w: genesis commits: %v", ErrDKGNotReady, err)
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
func (app *TeeChain) DecryptAuthSeed(
	req *ReencryptAuthSeedReq,
	readerPriv kyber.Scalar,
	replies []*reencReplyBytes,
) (seed []byte, seedCorrupt bool, err error) {
	suite := newEd25519Suite()

	dkgPub, err := app.GetDkgPubkey()
	if err != nil {
		return nil, false, fmt.Errorf("%w: get dkg pubkey: %v", ErrDKGNotReady, err)
	}
	dkgPk := teecrypto.PubKeyFromByte(dkgPub.ToBytes())
	if dkgPk == nil || dkgPk.Point() == nil {
		return nil, false, fmt.Errorf("%w: invalid dkg pubkey", ErrDKGNotReady)
	}

	n := app.dkgNodes()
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
		return nil, false, fmt.Errorf("%w: insufficient shares: got %d need %d", ErrDKGNotReady, len(pubShares), t)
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

// GetSealedAuthSeed 读取链上密封的 auth seed（密文 + seedCheck）。仅系统调用可读。
func GetSealedAuthSeed(chain *TeeChain) (*auth.AuthSeedStore, error) {
	return runAuthSecret(chain, func(s auth.AuthSecret) (*auth.AuthSeedStore, error) {
		return s.GetSeed()
	})
}

// AuthGetSeedForSystem 以系统账户（caller = sudo = dkgPub）读取密封 seed，供
// services/auth 在 DKG 就绪后触发门限解密时使用。DKG 未就绪返回 ErrDKGNotReady；
// 链上尚未写 seed 返回 (nil, nil)。
func AuthGetSeedForSystem(chain *TeeChain) (*auth.AuthSeedStore, error) {
	pub, err := chain.GetDkgPubkey()
	if err != nil {
		return nil, fmt.Errorf("%w: get dkg pubkey: %v", ErrDKGNotReady, err)
	}
	var seed *auth.AuthSeedStore
	_, err = WithRuntimeCaller(chain, chaintypes.UniAddr{V: pub.ToBytes()}, func(rt *contracts.Runtime) (struct{}, error) {
		var e error
		seed, e = auth.AuthSecret{Auth: *auth.NewAuth(rt)}.GetSeed()
		return struct{}{}, e
	})
	return seed, err
}

// ReencryptAuthSeedLocal 用本节点 DKG 私钥份额对链上密封 seed 的承诺做门限重加密，
// reader 为入参公钥。这是门限解密的本地一份；其余 t-1 份由其他节点提供（见方案 §6）。
// DKG 未就绪返回 ErrDKGNotReady。
func (app *TeeChain) ReencryptAuthSeedLocal(readerPub *teecrypto.PubKey, seed *auth.AuthSeedStore) (*proxy_reenc.ReencryptReply, error) {
	dkgShare, err := app.dkgShare()
	if err != nil {
		return nil, err
	}
	if readerPub == nil || readerPub.Point() == nil {
		return nil, fmt.Errorf("invalid reader pubkey")
	}
	secret := &model.SecretStore{RawEncCmt: seed.RawEncCmt, RawEncScrt: seed.RawEncScrt}
	return proxy_reenc.Reencrypt(*dkgShare, secret, *readerPub)
}

// DecryptAuthSeedWithCommit 用给定的重加密承诺 xncCmt + reader 私钥从密封 seed 重建
// 明文 seed（不做 seedCheck 校验，由调用方校验）。DKG 未就绪返回 ErrDKGNotReady。
func (app *TeeChain) DecryptAuthSeedWithCommit(seed *auth.AuthSeedStore, readerPriv kyber.Scalar, xncCmt kyber.Point) ([]byte, error) {
	suite := newEd25519Suite()

	dkgPub, err := app.GetDkgPubkey()
	if err != nil {
		return nil, fmt.Errorf("%w: get dkg pubkey: %v", ErrDKGNotReady, err)
	}
	dkgPk := teecrypto.PubKeyFromByte(dkgPub.ToBytes())
	if dkgPk == nil || dkgPk.Point() == nil {
		return nil, fmt.Errorf("%w: invalid dkg pubkey", ErrDKGNotReady)
	}

	encScrt := make([]kyber.Point, 0, len(seed.RawEncScrt))
	for _, b := range seed.RawEncScrt {
		p := suite.Point()
		if err := p.UnmarshalBinary(b); err != nil {
			return nil, fmt.Errorf("unmarshal encScrt: %w", err)
		}
		encScrt = append(encScrt, p)
	}

	return proxy_reenc.DecryptSecret(suite, encScrt, dkgPk.Point(), xncCmt, readerPriv)
}

// SubmitAuthSeedTx 构造并签名「系统 set_seed」交易（caller = dkgPub = sudo →
// CallbySystem 为真），写入链上密文 seed。由发起节点在创世后首个 DKG 就绪时提交。
func (app *TeeChain) SubmitAuthSeedTx(nonce uint64, encCmt []byte, encScrt [][]byte, seedCheck []byte) error {
	call := &model.SysCall{Payload: &model.SysCall_Contract{Contract: &model.ContractCall{
		Name:   []byte("auth"),
		Method: store.MethodToSelectorBytes("set_seed"),
		Args:   seedArgs(encCmt, encScrt, seedCheck),
		Nonce:  nonce,
	}}}
	return app.SignAndSubmitSystemTx(call)
}

// SignAndSubmitSystemTx 用创世世代群密钥对系统交易签名并提交。DKG 未就绪返回 ErrDKGNotReady。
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

// ── helpers ────────────────────────────────────────────────

func seedArgs(encCmt []byte, encScrt [][]byte, seedCheck []byte) [][]byte {
	cmtB, _ := store.ScaleEncode(encCmt)
	scrtB, _ := store.ScaleEncode(encScrt)
	chkB, _ := store.ScaleEncode(seedCheck)
	return [][]byte{cmtB, scrtB, chkB}
}

func (app *TeeChain) dkgShare() (*dkgtypes.DistKeyShare, error) {
	if app.dkg == nil {
		return nil, fmt.Errorf("%w: dkg is nil", ErrDKGNotReady)
	}
	sh, err := app.dkg.Share()
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrDKGNotReady, err)
	}
	return sh, nil
}

func (app *TeeChain) dkgNodes() int {
	if app.dkg == nil {
		return 0
	}
	return len(app.dkg.Nodes)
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
