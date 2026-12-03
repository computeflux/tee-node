package auth

// UserInfo 用户信息（链上存储）
// scale-codec-gen:generate
type UserInfo struct {
	EmailHash      []byte // email 的哈希 (H160)
	ShareRoot      []byte // 分片承诺 Merkle 根 (H256)
	DerivedAddress []byte // 派生地址
	RegisteredAt   uint64 // 注册区块高度
}

// AuthUserRecord Web3Auth 用户信息（跨节点同步）
// scale-codec-gen:generate
type AuthUserRecord struct {
	Ref        string `json:"ref"`        // email（作为引用标识）
	Ciphertext []byte `json:"ciphertext"` // json(AuthUser)
}

// PrivateKeyRecord 用户私钥（跨节点同步）
// scale-codec-gen:generate
type PrivateKeyRecord struct {
	Ref        string `json:"ref"`        // email
	Ciphertext []byte `json:"ciphertext"` // json(EncryptedKey)
}

// RecoveryConfig 社交恢复配置
// scale-codec-gen:generate
type RecoveryConfig struct {
	Guardians     [][]byte // 守护者 email_hash 列表
	Threshold     uint32   // 恢复所需最小守护者数
	RecoveryEmail []byte   // 恢复邮箱（加密存储）
}

// RecoveryRequest 进行中的恢复请求
// scale-codec-gen:generate
type RecoveryRequest struct {
	EmailHash    []byte
	NewShareRoot []byte
	Approvals    [][]byte // 已批准的守护者
	ExpiresAt    uint64
}

// AuthConfig 认证服务配置（链上存储，仅 AuthSecret 可查询）。
//
// 注意：这里**不存** JWTSecret / SeedSecret。种子密钥由链下生成后用创世世代
// DKG 群公钥门限加密，密文存于 `seed`（AuthSeedStore）；各节点凑齐门限份额
// 重加密后重建 seed，再派生各密钥域（见 pkg/services/auth/seed_derive.go 与
// docs/auth/auth-seed-management-plan.md）。共识路径不产生任何随机。
// scale-codec-gen:generate
type AuthConfig struct {
	SMTPHost            string `json:"smtp_host"`
	SMTPPort            uint32 `json:"smtp_port"`
	SMTPUser            string `json:"smtp_user"`
	SMTPPassword        string `json:"smtp_password"`
	SMTPFrom            string `json:"smtp_from"`
	SMTPFromName        string `json:"smtp_from_name"`
	MockEmail           bool   `json:"mock_email"`
	OTPLength           uint32 `json:"otp_length"`
	OTPTTLMins          uint32 `json:"otp_ttl_mins"`
	GoogleClientID      string `json:"google_client_id"`
	GoogleClientSecret  string `json:"google_client_secret"`
	GoogleRedirectURL   string `json:"google_redirect_url"`
	GitHubClientID      string `json:"github_client_id"`
	GitHubClientSecret  string `json:"github_client_secret"`
	GitHubRedirectURL   string `json:"github_redirect_url"`
	TwitterClientID     string `json:"twitter_client_id"`
	TwitterClientSecret string `json:"twitter_client_secret"`
	TwitterRedirectURL  string `json:"twitter_redirect_url"`
}

// AuthSeedStore 门限密封的 auth seed（链上只存密文 + seedCheck，明文 seed
// 永不落链）。字段无 json tag，scale-codec-gen 用字段名本身作为前缀（与
// UserInfo 等一致）。
// scale-codec-gen:generate
type AuthSeedStore struct {
	RawEncCmt  []byte   // EncryptSecret 的 Schnorr 承诺 (rG)
	RawEncScrt [][]byte // EncryptSecret 的加密密钥切片 (rsG + K)
	SeedCheck  []byte   // blake2b-256(label || seed)，解密后校验
}
