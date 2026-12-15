package authseed

// 2026-12-15 auth seed 回复校验锚点修复的回归测试。
//
// 背景：epoch 轮换是 proactive secret sharing——个体份额刷新、群秘密/群公钥不变
// （当前轮换体系的基础，provider key 一直据此可解）。修复前
// VerifyReencryptAuthSeedReply 用创世 commits 校验、应答方用当前份额签名，
// 跨代校验在首次轮换后必然失败（v2 线上 "reply verify failed: verification:
// failed verification" 200+ 次，seed 永远解不开）；修复后改用当前 epoch commits
// （与签名份额同代，和 provider key 的 verifyProviderKeyReply 对齐）。
//
// 本测试模拟「创世世代 → 轮换后世代」：两代多项式共享同一秘密（群公钥不变）、
// 个体份额不同；seed 用创世群公钥密封；应答方用当前世代份额签名。断言：
//  1. 修复后的校验（当前 commits）通过；
//  2. 旧锚点（创世 commits）对同一回复必然校验失败（钉住事故根因）；
//  3. 端到端：当前世代 t 份份额 → Recover → DecryptSecret 重建出 seed 且
//     seedCheck 一致（群秘密不变 ⇒ 当前份额能解创世密封的 seed）。

import (
	"encoding/json"
	"testing"

	"github.com/cockroachdb/pebble"
	"github.com/stretchr/testify/require"
	"go.dedis.ch/kyber/v4"
	"go.dedis.ch/kyber/v4/share"
	"go.dedis.ch/kyber/v4/suites"
	"go.dedis.ch/kyber/v4/util/random"
	"golang.org/x/crypto/blake2b"

	teecrypto "github.com/computeflux/tee-provider/pkg/crypto"
	dkgtypes "github.com/computeflux/tee-provider/pkg/dkg/types"
	"github.com/computeflux/tee-provider/pkg/model"
	proxy_reenc "github.com/computeflux/tee-provider/pkg/proxy-reenc"
	dbstore "github.com/computeflux/tee-provider/pkg/storage"
	teechain "github.com/computeflux/tee-provider/tee-chain"
)

func TestVerifyReencryptAuthSeedReply_AfterShareRotation(t *testing.T) {
	suite := newEd25519Suite()
	const n, th = 3, 3

	// ── 两代 DKG 多项式：同一群秘密 s、不同随机数（模拟 proactive 轮换）──
	s := suite.Scalar().Pick(suite.RandomStream())
	priPolyGen := share.NewPriPoly(suite, uint32(th), s, suite.RandomStream())
	pubPolyGen := priPolyGen.Commit(nil)
	priPolyCur := share.NewPriPoly(suite, uint32(th), s, suite.RandomStream())
	pubPolyCur := priPolyCur.Commit(nil)

	genesisPub := pubPolyGen.Commit() // s·G
	require.True(t, genesisPub.Equal(pubPolyCur.Commit()),
		"群公钥必须跨轮换不变（proactive secret sharing 的基础）")
	require.False(t, pubPolyGen.Eval(0).V.Equal(pubPolyCur.Eval(0).V),
		"个体份额必须已被轮换刷新，否则测试无意义")

	genesisCoeffs := coeffPoints(suite, priPolyGen)
	currentCoeffs := coeffPoints(suite, priPolyCur)

	// ── 临时 SECRET_DB：写入当前 epoch commits（新校验锚点）与创世 commits（旧锚点）──
	prevDB := dbstore.SECRET_DB
	db, err := dbstore.NewDBWithPath(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = db.Close()
		dbstore.SECRET_DB = prevDB
	})
	writeCommits(t, db, teechain.DKG_PUB_COMMITS, currentCoeffs)
	writeCommits(t, db, teechain.DKG_GENESIS_PUB_COMMITS, genesisCoeffs)

	// ── seed 用创世群公钥密封（= 当前群公钥，值相同）──
	seed := make([]byte, 32)
	random.Bytes(seed, random.New())
	encCmt, encScrt := proxy_reenc.EncryptSecret(suite, genesisPub, seed)
	rawEncCmt, err := encCmt.MarshalBinary()
	require.NoError(t, err)
	rawEncScrt := make([][]byte, len(encScrt))
	for i, p := range encScrt {
		rawEncScrt[i], err = p.MarshalBinary()
		require.NoError(t, err)
	}
	check := blake2b.Sum256(append([]byte(authSeedLabel), seed...))

	readerPriv := suite.Scalar().Pick(suite.RandomStream())
	readerPub, err := teecrypto.PubKeyFromPointWithSuite(suite.Point().Mul(readerPriv, nil), teecrypto.SuiteEd25519)
	require.NoError(t, err)

	req := &ReencryptAuthSeedReq{
		ReqID:      1,
		ReaderPub:  readerPub.Byte(),
		RawEncCmt:  rawEncCmt,
		RawEncScrt: rawEncScrt,
		SeedCheck:  check[:],
	}
	secretStore := &model.SecretStore{RawEncCmt: rawEncCmt}

	// ── 同伴（index 1）用当前世代份额签名回复 ──
	peerReply, err := proxy_reenc.Reencrypt(distKeyShare(suite, 1, priPolyCur, pubPolyCur), secretStore, *readerPub)
	require.NoError(t, err)
	rb, err := encodeReencReply(peerReply)
	require.NoError(t, err)

	// 断言 1：修复后——用当前 epoch commits 校验通过。
	require.NoError(t, VerifyReencryptAuthSeedReply(req, rb),
		"当前世代份额的回复必须能通过当前 epoch commits 校验")

	// 断言 2：钉住事故根因——同一回复用创世 commits（旧锚点）校验必须失败。
	decoded, err := decodeReencReply(rb, suite)
	require.NoError(t, err)
	genesisPoly := share.NewPubPoly(suite, nil, genesisCoeffs)
	err = proxy_reenc.Verify(genesisPoly, secretStore, *readerPub, decoded)
	require.Error(t, err, "旧锚点（创世 commits）必须拒绝轮换后世代的回复——事故根因")

	// ── 断言 3（端到端）：当前世代 t 份份额 → Recover → DecryptSecret → seed 一致 ──
	var pubShares []*share.PubShare
	for i := uint32(0); i < n; i++ {
		rep, err := proxy_reenc.Reencrypt(distKeyShare(suite, i, priPolyCur, pubPolyCur), secretStore, *readerPub)
		require.NoError(t, err)
		pubShares = append(pubShares, &share.PubShare{I: rep.Share.I, V: rep.Share.V})
	}
	xncCmt, err := share.RecoverCommit(suite, pubShares, uint32(th), uint32(n))
	require.NoError(t, err)
	recovered, err := proxy_reenc.DecryptSecret(suite, encScrt, genesisPub, xncCmt, readerPriv)
	require.NoError(t, err)
	require.Equal(t, seed, recovered,
		"群秘密不变 ⇒ 当前世代份额必须能重建创世群公钥密封的 seed")
}

// coeffPoints 把私钥多项式系数转成公承诺点列表（c_j·G，含常数项），
// 即 DKG commits.Public / NewPubPoly 的输入结构。
func coeffPoints(suite suites.Suite, priPoly *share.PriPoly) []kyber.Point {
	coeffs := priPoly.Coefficients()
	pts := make([]kyber.Point, 0, len(coeffs))
	for _, c := range coeffs {
		pts = append(pts, suite.Point().Mul(c, nil))
	}
	return pts
}

// distKeyShare 构造 index 节点的 DKG 份额（与线上 DistKeyShare 结构一致）。
func distKeyShare(suite suites.Suite, idx uint32, priPoly *share.PriPoly, pubPoly *share.PubPoly) dkgtypes.DistKeyShare {
	return dkgtypes.DistKeyShare{
		CommitsWrap: dkgtypes.KyberPoints{
			Public: []kyber.Point{pubPoly.Eval(idx).V},
		},
		PriShareWrap: dkgtypes.PriShareWithSuite{
			PriShare: &share.PriShare{I: idx, V: priPoly.Eval(idx).V},
			Suite:    "ed25519",
		},
	}
}

// writeCommits 把 KyberPoints JSON 写入 SECRET_DB。共识命名空间拒绝 SetKey 直写，
// 这里走底层 pebble + Seal（与 GetKey 的读取路径一致），仅限测试使用。
func writeCommits(t *testing.T, db *dbstore.DB, key string, pts []kyber.Point) {
	t.Helper()
	bt, err := json.Marshal(dkgtypes.KyberPoints{Public: pts})
	require.NoError(t, err)
	sealed, err := db.Seal(bt)
	require.NoError(t, err)
	require.NoError(t, db.DB.Set(dbstore.ComboNamespaceKey(teechain.GLOABL_STATE, key), sealed, pebble.Sync))
}
