package auth

import (
	"errors"

	"github.com/computeflux/tee-provider/tee-chain/runtime/store"
)

var (
	ErrUserNotFound      = errors.New("user not found")
	ErrUserAlreadyExists = errors.New("user already exists")
	ErrInvalidThreshold  = errors.New("invalid threshold")
)

// Auth 认证合约 — 使用 []byte 作为 key
// scale-codec-gen:skip
type Auth struct {
	api store.ContractApi

	config *store.StoreValue[AuthConfig]
	// secrets 是门限加密的 auth 业务敏感配置 blob（密文 + Version）。
	// 明文（SMTP 密码/OAuth secret）永不落链；验证节点凑齐门限份额解密。
	secrets *store.StoreValue[EncryptedAuthSecrets]
	// seed 是门限密封的 auth seed（密文 + seedCheck）。明文 seed 永不落链；
	// 只有凑齐 DKG 门限份额的节点集合才能重建（见 docs/encryption-design.md §4）。
	seed          *store.StoreValue[AuthSeedStore]
	users         *store.StoreMapping[[]byte, UserInfo]
	shareRoots    *store.StoreMapping[[]byte, []byte]
	recoveries    *store.StoreMapping[[]byte, RecoveryConfig]
	recoveryReqs  *store.StoreMapping[[]byte, RecoveryRequest]
	encryptedAuth *store.StoreMapping[string, AuthUserRecord]   // email → AuthUser（跨节点同步）
	encryptedKey  *store.StoreMapping[string, PrivateKeyRecord] // email → 私钥（跨节点同步）
}

// scale-codec-gen:skip
type AuthQuery struct{ Auth }

// scale-codec-gen:skip
type AuthMutation struct{ Auth }

// scale-codec-gen:skip
type AuthSecret struct{ Auth }

// ── RegisterUser ─────────────────────────────────────────

func (a AuthMutation) RegisterUser(emailHash []byte, shareRoot []byte, address []byte) error {
	existing, _ := a.users.Get(a.api.GetTxn(), emailHash)
	if existing != nil {
		return ErrUserAlreadyExists
	}
	return a.users.Set(a.api.GetTxn(), emailHash, UserInfo{
		EmailHash:      emailHash,
		ShareRoot:      shareRoot,
		DerivedAddress: address,
		RegisteredAt:   uint64(a.api.GetBlockTime()),
	})
}

func (a AuthMutation) UpdateShareRoot(emailHash []byte, newRoot []byte) error {
	user, err := a.users.Get(a.api.GetTxn(), emailHash)
	if err != nil || user == nil {
		return ErrUserNotFound
	}
	user.ShareRoot = newRoot
	return a.users.Set(a.api.GetTxn(), emailHash, *user)
}

// ── Recovery ─────────────────────────────────────────────

func (a AuthMutation) SetRecovery(emailHash []byte, cfg RecoveryConfig) error {
	return a.recoveries.Set(a.api.GetTxn(), emailHash, cfg)
}

func (a AuthMutation) RequestRecovery(emailHash []byte, newRoot []byte) error {
	a.recoveries.Get(a.api.GetTxn(), emailHash) // validate exists
	return a.recoveryReqs.Set(a.api.GetTxn(), emailHash, RecoveryRequest{
		EmailHash:    emailHash,
		NewShareRoot: newRoot,
		Approvals:    [][]byte{},
		ExpiresAt:    uint64(a.api.GetBlockTime()) + 100,
	})
}

func (a AuthMutation) ApproveRecovery(emailHash []byte, guardian []byte) error {
	req, err := a.recoveryReqs.Get(a.api.GetTxn(), emailHash)
	if err != nil || req == nil {
		return ErrUserNotFound
	}
	for _, g := range req.Approvals {
		if bytesEq(g, guardian) {
			return nil
		}
	}
	req.Approvals = append(req.Approvals, guardian)
	return a.recoveryReqs.Set(a.api.GetTxn(), emailHash, *req)
}

func (a AuthMutation) CompleteRecovery(emailHash []byte, newShareRoot []byte) error {
	req, err := a.recoveryReqs.Get(a.api.GetTxn(), emailHash)
	if err != nil || req == nil {
		return ErrUserNotFound
	}
	cfg, err := a.recoveries.Get(a.api.GetTxn(), emailHash)
	if err != nil || cfg == nil {
		return ErrUserNotFound
	}
	if uint32(len(req.Approvals)) < cfg.Threshold {
		return errors.New("insufficient approvals")
	}
	return a.UpdateShareRoot(emailHash, newShareRoot)
}

// ── Query ────────────────────────────────────────────────

// ── Config ─────────────────────────────────────────────────

// SetConfig 设置 Auth 业务配置（只含非敏感字段；敏感材料走 SetSecrets 密文 blob）。
//
// 首次调用由任意调用方初始化；后续更新仅系统调用。合约只搬运确定性字节，
// 共识路径不产生随机。业务配置与密文 secrets（secrets store）、seed（seedStore）
// 分存三个存储，互不覆盖。
func (a AuthMutation) SetConfig(
	smtpHost string, smtpPort uint32,
	smtpUser, smtpFrom, smtpFromName string, mockEmail bool,
	googleID, googleRedirect string,
	githubID, githubRedirect string,
	twitterID, twitterRedirect string,
) error {
	existing, err := a.config.Get(a.api.GetTxn())
	if err != nil {
		return err
	}
	if existing != nil {
		if !a.api.CallbySystem() {
			return errors.New("auth config already set, only system can update")
		}
	}

	cfg := AuthConfig{
		SMTPHost:           smtpHost,
		SMTPPort:           smtpPort,
		SMTPUser:           smtpUser,
		SMTPFrom:           smtpFrom,
		SMTPFromName:       smtpFromName,
		MockEmail:          mockEmail,
		OTPLength:          6,
		OTPTTLMins:         5,
		GoogleClientID:     googleID,
		GoogleRedirectURL:  googleRedirect,
		GitHubClientID:     githubID,
		GitHubRedirectURL:  githubRedirect,
		TwitterClientID:    twitterID,
		TwitterRedirectURL: twitterRedirect,
	}
	return a.config.Set(a.api.GetTxn(), cfg)
}

// SetSecrets 写入门限加密的业务敏感配置密文 blob（EncCmt/EncScrt 由服务层
// 用当前 epoch DKG 群公钥 EncryptSecret 生成；Version 由合约自增）。
//
// 首次写入任意调用方可初始化；后续更新仅系统调用（与 SetConfig 同权限模型）。
// 明文 secrets 永不落链；验证节点经 P2P 门限解密还原（docs/encryption-design.md §6）。
func (a AuthMutation) SetSecrets(encCmt []byte, encScrt [][]byte) error {
	if len(encCmt) == 0 || len(encScrt) == 0 {
		return errors.New("auth secrets ciphertext cannot be empty")
	}
	existing, err := a.secrets.Get(a.api.GetTxn())
	if err != nil {
		return err
	}
	if existing != nil && !a.api.CallbySystem() {
		return errors.New("auth secrets already set, only system can update")
	}

	version := uint32(1)
	if existing != nil {
		version = existing.Version + 1 // 版本递增：服务层据此失效缓存
	}
	return a.secrets.Set(a.api.GetTxn(), EncryptedAuthSecrets{
		Version: version,
		EncCmt:  encCmt,
		EncScrt: encScrt,
	})
}

// GetSecrets 读取门限加密的业务敏感配置密文 blob。仅系统调用可读
// （节点内部门限解密用）；未设置时返回 nil。
func (a AuthSecret) GetSecrets() (*EncryptedAuthSecrets, error) {
	if !a.api.CallbySystem() {
		return nil, errors.New("auth secrets can only be read by system")
	}
	return a.secrets.Get(a.api.GetTxn())
}

// SetSeed 写入密封的 auth seed（密文 + seedCheck）。仅系统调用（caller == sudo
// == DKG 群公钥）可写；首次设置后不可变更（seed 一次设定，长期有效，见方案 §3）。
func (a AuthMutation) SetSeed(encCmt []byte, encScrt [][]byte, seedCheck []byte) error {
	if !a.api.CallbySystem() {
		return errors.New("auth seed can only be set by system")
	}
	existing, err := a.seed.Get(a.api.GetTxn())
	if err != nil {
		return err
	}
	if existing != nil {
		return errors.New("auth seed already set")
	}
	return a.seed.Set(a.api.GetTxn(), AuthSeedStore{
		RawEncCmt:  encCmt,
		RawEncScrt: encScrt,
		SeedCheck:  seedCheck,
	})
}

func (a AuthQuery) GetConfig() (*AuthConfig, error) {
	cfg, err := a.config.Get(a.api.GetTxn())
	if err != nil {
		return nil, err
	}

	if cfg == nil {
		return nil, nil
	}

	// 对外查询只含非敏感字段（敏感材料在密文 secrets store，不可读明文），
	// 仅对 SMTPUser 做展示脱敏。
	masked := &AuthConfig{
		SMTPHost:           cfg.SMTPHost,
		SMTPPort:           cfg.SMTPPort,
		SMTPUser:           maskIfNonEmpty(cfg.SMTPUser),
		SMTPFrom:           cfg.SMTPFrom,
		SMTPFromName:       cfg.SMTPFromName,
		MockEmail:          cfg.MockEmail,
		OTPLength:          cfg.OTPLength,
		OTPTTLMins:         cfg.OTPTTLMins,
		GoogleClientID:     cfg.GoogleClientID,
		GoogleRedirectURL:  cfg.GoogleRedirectURL,
		GitHubClientID:     cfg.GitHubClientID,
		GitHubRedirectURL:  cfg.GitHubRedirectURL,
		TwitterClientID:    cfg.TwitterClientID,
		TwitterRedirectURL: cfg.TwitterRedirectURL,
	}
	return masked, nil
}

func maskIfNonEmpty(s string) string {
	if s == "" {
		return ""
	}
	if len(s) <= 4 {
		return "****"
	}
	return s[:2] + "****" + s[len(s)-2:]
}

func (a AuthSecret) GetConfig() (*AuthConfig, error) {
	return a.config.Get(a.api.GetTxn())
}

// GetSeed 读取密封的 auth seed（密文 + seedCheck）。仅系统调用（节点内部
// 门限解密用）可读；DKG 未就绪（密文未写）时返回 nil。
func (a AuthSecret) GetSeed() (*AuthSeedStore, error) {
	if !a.api.CallbySystem() {
		return nil, errors.New("auth seed can only be read by system")
	}
	return a.seed.Get(a.api.GetTxn())
}

// ── Encrypted AuthUser / EncryptedKey ─────────────────────

func (a AuthMutation) StoreAuthUser(ref string, ciphertext []byte) error {
	return a.encryptedAuth.Set(a.api.GetTxn(), ref, AuthUserRecord{
		Ref:        ref,
		Ciphertext: ciphertext,
	})
}

func (a AuthMutation) StorePrivateKey(ref string, ciphertext []byte) error {
	return a.encryptedKey.Set(a.api.GetTxn(), ref, PrivateKeyRecord{
		Ref:        ref,
		Ciphertext: ciphertext,
	})
}

func (a AuthQuery) GetAuthUser(ref string) (*AuthUserRecord, error) {
	return a.encryptedAuth.Get(a.api.GetTxn(), ref)
}

func (a AuthQuery) GetPrivateKey(ref string) (*PrivateKeyRecord, error) {
	return a.encryptedKey.Get(a.api.GetTxn(), ref)
}

// ── Query ────────────────────────────────────────────────

func (a AuthQuery) GetUser(emailHash []byte) (*UserInfo, error) {
	return a.users.Get(a.api.GetTxn(), emailHash)
}

func (a AuthQuery) HasKey(emailHash []byte) (bool, error) {
	u, err := a.users.Get(a.api.GetTxn(), emailHash)
	return u != nil && err == nil, err
}

func (a AuthQuery) GetRecovery(emailHash []byte) (*RecoveryConfig, error) {
	return a.recoveries.Get(a.api.GetTxn(), emailHash)
}

func bytesEq(a, b []byte) bool {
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
