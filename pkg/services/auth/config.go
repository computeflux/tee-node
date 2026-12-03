package auth

import (
	"sync"

	proxy_reenc "github.com/computeflux/tee-provider/pkg/proxy-reenc"
	teecrypto "github.com/computeflux/tee-provider/pkg/types/crypto"
	teechain "github.com/computeflux/tee-provider/tee-chain"
	"go.dedis.ch/kyber/v4/share"
	"go.dedis.ch/kyber/v4/suites"
)

// AuthConfig Web3Auth 业务配置（service 层）。
// 与合约层 cauth.AuthConfig 同名不同物：这是给 OTP/email/oauth/JWT 等服务用的业务配置，
// 由 LoadConfig 从链上合约读出后再转换字段得到。
type AuthConfig struct {
	SeedSecret    string
	KeyWrapSecret string

	OTPLength    int
	OTPTTLMins   int
	MockEmail    bool
	SMTPHost     string
	SMTPPort     int
	SMTPUser     string
	SMTPPassword string
	SMTPFrom     string
	SMTPFromName string

	// OAuth
	GoogleClientID      string
	GoogleClientSecret  string
	GoogleRedirectURL   string
	TwitterClientID     string
	TwitterClientSecret string
	TwitterRedirectURL  string
	GitHubClientID      string
	GitHubClientSecret  string
	GitHubRedirectURL   string
}

var (
	cacheMu   sync.RWMutex
	cachedCfg *AuthConfig
)

// LoadConfig 优先从链上合约读取配置；合约未配置时返回零值 AuthConfig。
//
// SeedSecret / KeyWrapSecret 不再来自链上明文：seed 以创世世代 DKG 群公钥门限加密存链，
// DKG 就绪后各节点凑齐门限份额重建 seed，再派生密钥（见 seed_derive.go 与
// docs/auth/auth-seed-management-plan.md）。DKG 未就绪（临时态）时只返回非密钥字段、
// 不缓存，待就绪后重试。JWTSecret 与未接线的 JWTService 已删除（密钥职责拆分，
// 钱包 key-wrap 用独立的 KeyWrapSecret）。
//
// ⚠️ 当前实现只收集了本节点一份重加密份额（ReencryptAuthSeedLocal）；门限解密还需经
// P2P 收集其余 ≥ t-1 份（见方案 §8 与 Phase 3）。份额不足时 Recover 返回错误 → 不缓存密钥。
func LoadConfig(tc *teechain.TeeChain) *AuthConfig {
	// 0. 命中缓存直接返回
	cacheMu.RLock()
	if cachedCfg != nil {
		cfg := cachedCfg
		cacheMu.RUnlock()
		return cfg
	}
	cacheMu.RUnlock()

	// 1. 从链上合约读取
	if tc != nil {
		cfg, err := teechain.AuthGetConfig(tc)
		if err == nil && cfg != nil {
			c := &AuthConfig{
				OTPLength:  6,
				OTPTTLMins: 5,

				SMTPHost:     cfg.SMTPHost,
				SMTPPort:     int(cfg.SMTPPort),
				SMTPUser:     cfg.SMTPUser,
				SMTPPassword: cfg.SMTPPassword,
				SMTPFrom:     cfg.SMTPFrom,
				SMTPFromName: cfg.SMTPFromName,
				MockEmail:    cfg.MockEmail,

				GoogleClientID:     cfg.GoogleClientID,
				GoogleClientSecret: cfg.GoogleClientSecret,
				GoogleRedirectURL:  cfg.GoogleRedirectURL,

				TwitterClientID:     cfg.TwitterClientID,
				TwitterClientSecret: cfg.TwitterClientSecret,
				TwitterRedirectURL:  cfg.TwitterRedirectURL,

				GitHubClientID:     cfg.GitHubClientID,
				GitHubClientSecret: cfg.GitHubClientSecret,
				GitHubRedirectURL:  cfg.GitHubRedirectURL,
			}

			// 2. 从密封 seed 派生密钥。DKG 未就绪 / 份额不足时不缓存密钥字段（临时态）。
			if seedSecret, keyWrap, ok := deriveAuthSecrets(tc); ok {
				c.SeedSecret = seedSecret
				c.KeyWrapSecret = keyWrap

				cacheMu.Lock()
				cachedCfg = c
				cacheMu.Unlock()
				return c
			}

			// 密钥未就绪：返回非密钥字段，不缓存（下次调用重试）。
			return c
		}
	}

	return &AuthConfig{}
}

// deriveAuthSecrets 读取链上密封 seed，用门限重加密重建明文 seed，校验 seedCheck 后
// 派生 seed/keywrap 两把密钥。成功返回 (seedSecret, keyWrapSecret, true)。
// DKG 未就绪、链上无 seed、份额不足（Recover 失败）均返回 ok=false（临时态）。
//
// ⚠️ 目前只取本节点份额；门限解密需经 P2P 收集 ≥ t 份（方案 Phase 3）。seedCheck
// 校验失败属于有害态，本函数按 ok=false 处理（调用方不缓存），由上层在收集齐份额后判定。
func deriveAuthSecrets(tc *teechain.TeeChain) (seedSecret, keyWrapSecret string, ok bool) {
	sealed, err := teechain.AuthGetSeedForSystem(tc)
	if err != nil || sealed == nil {
		return "", "", false
	}

	suite := suites.MustFind("Ed25519")

	rdrPriv := suite.Scalar().Pick(suite.RandomStream())
	rdrPub, err := teecrypto.PubKeyFromPointWithSuite(suite.Point().Mul(rdrPriv, nil), teecrypto.SuiteEd25519)
	if err != nil {
		return "", "", false
	}

	selfReply, err := tc.ReencryptAuthSeedLocal(rdrPub, sealed)
	if err != nil {
		return "", "", false
	}

	n := len(tc.GetDKG().Nodes)
	t := n - (n-1)/3

	pubShares := []*share.PubShare{{I: selfReply.Share.I, V: selfReply.Share.V}}
	xncCmt, err := proxy_reenc.Recover(suite, pubShares, uint32(t), uint32(n))
	if err != nil {
		return "", "", false // 份额不足（临时态）
	}

	seedBytes, err := tc.DecryptAuthSeedWithCommit(sealed, rdrPriv, xncCmt)
	if err != nil {
		return "", "", false
	}

	if !bytesEqual(SeedCheck(seedBytes), sealed.SeedCheck) {
		return "", "", false // 校验失败（有害态）：交由上层在份额齐全后判定退出
	}

	return DeriveSeedSecret(seedBytes), DeriveKeyWrapSecret(seedBytes), true
}

func bytesEqual(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// ResetConfigCache 清除配置缓存，仅用于测试。
func ResetConfigCache() {
	cacheMu.Lock()
	cachedCfg = nil
	cacheMu.Unlock()
}

// SetCachedConfigForTest 直接设置配置缓存，仅用于测试。
func SetCachedConfigForTest(cfg *AuthConfig) {
	cacheMu.Lock()
	cachedCfg = cfg
	cacheMu.Unlock()
}
