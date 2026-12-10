package auth

import (
	"context"
	"errors"
	"sync"

	contract "github.com/computeflux/tee-provider/pkg/contract"
	"github.com/computeflux/tee-provider/pkg/services/crypto/authconfig"
	"github.com/computeflux/tee-provider/pkg/services/crypto/authseed"
	teechain "github.com/computeflux/tee-provider/tee-chain"
)

// AuthConfig Web3Auth 业务配置（service 层）。
// 与合约层 cauth.AuthConfig 同名不同物：这是给 OTP/email/oauth/JWT 等服务用的业务配置，
// 由 LoadConfig 从链上合约读出后再转换字段得到。
//
// 敏感字段（SMTPPassword/*ClientSecret）在链上是门限密文 blob
// （cauth.EncryptedAuthSecrets），本结构持有解密后的明文：随 LoadConfig 缓存，
// 密文 Version 变更即失效重取（见 pkg/services/authconfig）。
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

	// secretsVersion 是链上门限密文 blob 的版本号：LoadConfig 缓存命中时
	// 对比链上 Version，变更即失效重取（docs/encryption-design.md §6）。
	secretsVersion uint32
}

var (
	cacheMu   sync.RWMutex
	cachedCfg *AuthConfig
)

// LoadConfig 优先从链上合约读取配置；合约未配置时返回零值 AuthConfig。
//
// SeedSecret / KeyWrapSecret 不再来自链上明文：seed 以创世世代 DKG 群公钥门限加密存链，
// DKG 就绪后各节点凑齐门限份额重建 seed，再派生密钥（见 seed_derive.go 与
// docs/encryption-design.md）。DKG 未就绪（临时态）时只返回非密钥字段、
// 不缓存，待就绪后重试。JWTSecret 与未接线的 JWTService 已删除（密钥职责拆分，
// 钱包 key-wrap 用独立的 KeyWrapSecret）。
//
// 敏感业务字段（SMTP 密码/OAuth secret）在链上是门限密文 blob：解密后明文
// 随本配置缓存；链上密文 Version 变更时缓存失效重取（docs/encryption-design.md §6）。
//
// ⚠️ 门限解密经 P2P 汇聚 ≥ t 份重加密份额（ReencryptAuthSeedViaP2P，锚定创世世代
// commits）。份额不足 / 超时 = 临时态→不缓存、下次重试；seedCheck 不匹配 = 有害态→
// 触发 OnAuthSeedCorrupt 退出钩子（见 deriveAuthSecrets）。
func LoadConfig(tc *teechain.TeeChain) *AuthConfig {
	// 0. 命中缓存：先校验链上门限密文 Version 是否变化（其它节点轮换敏感配置后
	//    本节点缓存必须失效重取，docs/encryption-design.md §6）。查链失败（临时态：
	//    DKG 未就绪等）不失效缓存——宁可继续用旧配置，也不让请求失败。
	cacheMu.RLock()
	if cachedCfg != nil {
		cfg := cachedCfg
		cacheMu.RUnlock()
		if secretsVersionUnchanged(tc, cfg.secretsVersion) {
			return cfg
		}
		// Version 已变（或链上已清除）：失效缓存，走下方重取路径。
		cacheMu.Lock()
		cachedCfg = nil
		cacheMu.Unlock()
	} else {
		cacheMu.RUnlock()
	}

	// 1. 从链上合约读取（非敏感字段）
	if tc != nil {
		cfg, err := contract.AuthGetConfig(tc)
		if err == nil && cfg != nil {
			c := &AuthConfig{
				OTPLength:  6,
				OTPTTLMins: 5,

				SMTPHost:     cfg.SMTPHost,
				SMTPPort:     int(cfg.SMTPPort),
				SMTPUser:     cfg.SMTPUser,
				SMTPFrom:     cfg.SMTPFrom,
				SMTPFromName: cfg.SMTPFromName,
				MockEmail:    cfg.MockEmail,

				GoogleClientID:    cfg.GoogleClientID,
				GoogleRedirectURL: cfg.GoogleRedirectURL,

				TwitterClientID:    cfg.TwitterClientID,
				TwitterRedirectURL: cfg.TwitterRedirectURL,

				GitHubClientID:    cfg.GitHubClientID,
				GitHubRedirectURL: cfg.GitHubRedirectURL,
			}

			// 2. 门限解密敏感字段密文 blob（Version 变更失效缓存）。
			//    失败（DKG 未就绪/份额不足）= 临时态：返回非敏感字段、不缓存。
			if err := fillSecrets(tc, c); err != nil {
				return c
			}

			// 3. 从密封 seed 派生密钥。DKG 未就绪 / 份额不足时不缓存密钥字段（临时态）。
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

// secretsVersionUnchanged 校验链上门限密文 Version 是否与缓存一致。
// 返回 true = 无需失效；false = Version 已变 / 链上已清除 / 查链失败（临时态，
// 保守起见按「未变」处理，继续用缓存配置，避免 DKG 未就绪时请求全挂）。
func secretsVersionUnchanged(tc *teechain.TeeChain, cachedVersion uint32) bool {
	if tc == nil {
		return true
	}
	sealed, err := contract.AuthGetSecrets(tc)
	if err != nil {
		return true // 临时态：查链失败不失效缓存
	}
	if sealed == nil {
		return cachedVersion == 0 // 链上已清除：缓存有版本则需失效
	}
	return sealed.Version == cachedVersion
}

// fillSecrets 读取链上门限密文 blob 并解密，填充 c 的敏感字段与 secretsVersion。
// 失败（临时态：DKG 未就绪/份额不足/密文损坏）返回 error，调用方不缓存。
// 链上未设置密文（未配置敏感字段）时返回 nil 且不填充——非错误。
func fillSecrets(tc *teechain.TeeChain, c *AuthConfig) error {
	sealed, err := contract.AuthGetSecrets(tc)
	if err != nil {
		return err // 临时态
	}
	if sealed == nil {
		return nil // 未配置敏感字段
	}

	// Version 未变且已填充过 → 缓存仍有效（LoadConfig 缓存命中路径不会走到这，
	// 此处防御缓存失效后重取时 Version 未变的场景）。
	blob, err := authconfig.OpenSecrets(context.Background(), tc)
	if err != nil {
		return err // 临时态
	}
	if blob == nil {
		return nil
	}

	c.SMTPPassword = blob.SMTPPassword
	c.GoogleClientSecret = blob.GoogleClientSecret
	c.GitHubClientSecret = blob.GitHubClientSecret
	c.TwitterClientSecret = blob.TwitterClientSecret
	c.secretsVersion = sealed.Version
	return nil
}

// deriveAuthSecrets 读取链上密封 seed，经 P2P 汇聚 ≥ t 份门限重加密份额重建明文 seed，
// 校验 seedCheck 后派生 seed/keywrap 两把密钥。成功返回 (seedSecret, keyWrapSecret, true)。
//
// 失败语义（方案 D4/R4）：
//   - 临时态（DKG 未就绪 / 链上无 seed / 超时 / 份额不足）→ ok=false，调用方不缓存、下次重试；
//   - 有害态（重建成功但 seedCheck 不匹配）→ 调用 OnAuthSeedCorrupt 退出钩子（fail-fast）。
//
// ⚠️ 门限解密需经 P2P 收集 ≥ t 份（ReencryptAuthSeedViaP2P），锚定创世世代 commits。
func deriveAuthSecrets(tc *teechain.TeeChain) (seedSecret, keyWrapSecret string, ok bool) {
	sealed, err := contract.AuthGetSeedForSystem(tc)
	if err != nil || sealed == nil {
		return "", "", false // 临时态：DKG 未就绪 / 链上无 seed
	}

	seed, corrupt, err := authseed.ReencryptAuthSeedViaP2P(tc, sealed)
	if err != nil {
		if errors.Is(err, authseed.ErrSeedCorrupt) || corrupt {
			// 有害态：重建出的 seed 与链上承诺不符，触发退出钩子（fail-fast）。
			if OnAuthSeedCorrupt != nil {
				OnAuthSeedCorrupt(err)
			}
		}
		return "", "", false
	}
	if corrupt {
		if OnAuthSeedCorrupt != nil {
			OnAuthSeedCorrupt(authseed.ErrSeedCorrupt)
		}
		return "", "", false
	}

	return DeriveSeedSecret(seed), DeriveKeyWrapSecret(seed), true
}

// OnAuthSeedCorrupt 是「有害态」退出钩子：门限重建出的 auth seed 与链上 seedCheck
// 承诺不匹配时触发。默认 nil（不退出，仅记录）；main 启动时应注入 fail-fast 实现
// （记录致命日志并终止进程），避免节点带病运行（方案 R4）。
var OnAuthSeedCorrupt func(err error)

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
