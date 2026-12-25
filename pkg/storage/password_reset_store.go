package storage

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// ── 密码重置（忘记密码自助恢复）持久化 ─────────────────────
//
// 安全模型：重置必须经过邮箱所有权验证（OTP），验证通过后颁发一次性
// 短期重置 token；completePasswordReset 消费 token 后用新密码重加密私钥，
// 旧密码随即失效（无法再解密私钥）。

// ── Password Reset OTP（发送到用户本人邮箱，验证邮箱所有权）──

const passwordResetOTPPrefix = "pro:"

// PutPasswordResetOTP 存储密码重置 OTP（格式 expiresAt:otp:clientID，带 TTL）。
// 与登录 OTP（"o:" 前缀）分命名空间，避免跨用途重放。
func PutPasswordResetOTP(email, otp, clientID string, ttlSeconds int) error {
	if ttlSeconds <= 0 {
		ttlSeconds = 600
	}
	key := passwordResetOTPPrefix + HashEmailKey(email)
	// 覆盖写入前取消旧记录的过期索引：CacheKey 只新增索引（索引 key 含旧
	// expiresAt）而不会移除旧索引；旧索引到期时后台清理会对同一 subKey 执行
	// DeleteKey，把尚未过期的新 OTP 提前删除（用户拿到验证码却验证失败）。
	if b, _ := SECRET_DB.GetKey(Web3AuthNamespace, key); len(b) > 0 {
		parts := strings.SplitN(string(b), ":", 3)
		if len(parts) >= 1 {
			if oldExpiresAt, err := strconv.ParseInt(parts[0], 10, 64); err == nil {
				_ = cacheCancelExpiration(Web3AuthNamespace, key, oldExpiresAt)
			}
		}
	}
	expiresAt := time.Now().Add(time.Duration(ttlSeconds) * time.Second).Unix()
	data := fmt.Sprintf("%d:%s:%s", expiresAt, otp, clientID)
	return SECRET_DB.CacheKey(Web3AuthNamespace, key, []byte(data), expiresAt)
}

// GetPasswordResetOTP 读取密码重置 OTP，校验过期时间。
// 返回 otp 与生成时绑定的 clientID（可为空）。过期则删除并返回错误。
func GetPasswordResetOTP(email string) (otp string, clientID string, err error) {
	key := passwordResetOTPPrefix + HashEmailKey(email)
	b, err := SECRET_DB.GetKey(Web3AuthNamespace, key)
	if err != nil {
		return "", "", fmt.Errorf("no reset code requested for this email")
	}
	// 解析: expiresAt:otp:clientID
	parts := strings.SplitN(string(b), ":", 3)
	if len(parts) < 2 {
		_ = DeletePasswordResetOTP(email)
		return "", "", fmt.Errorf("invalid reset code format")
	}
	expiresAt, _ := strconv.ParseInt(parts[0], 10, 64)
	if expiresAt > 0 && time.Now().Unix() > expiresAt {
		_ = DeletePasswordResetOTP(email)
		_ = cacheCancelExpiration(Web3AuthNamespace, key, expiresAt)
		return "", "", fmt.Errorf("reset code expired")
	}
	otp = parts[1]
	if len(parts) == 3 {
		clientID = parts[2]
	}
	return otp, clientID, nil
}

// DeletePasswordResetOTP 删除密码重置 OTP 并同步清理过期索引。
func DeletePasswordResetOTP(email string) error {
	key := passwordResetOTPPrefix + HashEmailKey(email)
	if b, _ := SECRET_DB.GetKey(Web3AuthNamespace, key); len(b) > 0 {
		parts := strings.SplitN(string(b), ":", 3)
		if len(parts) >= 1 {
			if expiresAt, err := strconv.ParseInt(parts[0], 10, 64); err == nil {
				_ = cacheCancelExpiration(Web3AuthNamespace, key, expiresAt)
			}
		}
	}
	return SECRET_DB.DeleteKey(Web3AuthNamespace, key)
}

// ── Password Reset Token（OTP 验证通过后颁发的一次性短期 token）──

// PasswordResetTokenRecord 一次性密码重置 token 记录
type PasswordResetTokenRecord struct {
	Token     string `json:"token"`
	Email     string `json:"email"`
	ExpiresAt int64  `json:"expiresAt"`
	Used      bool   `json:"used"`
}

const passwordResetTokenPrefix = "prt:"

// PutPasswordResetToken 存储一次性重置 token（带 TTL）。
func PutPasswordResetToken(token, email string, ttlSeconds int) error {
	if ttlSeconds <= 0 {
		ttlSeconds = 600
	}
	expiresAt := time.Now().Add(time.Duration(ttlSeconds) * time.Second).Unix()
	rec := &PasswordResetTokenRecord{
		Token:     token,
		Email:     email,
		ExpiresAt: expiresAt,
		Used:      false,
	}
	return SECRET_DB.CacheKey(Web3AuthNamespace, passwordResetTokenPrefix+token, marshalOrEmpty(rec), expiresAt)
}

// GetPasswordResetToken 读取重置 token 记录；不存在或已过期返回 (nil, nil)。
func GetPasswordResetToken(token string) (*PasswordResetTokenRecord, error) {
	rec, err := DBGetJson[PasswordResetTokenRecord](SECRET_DB, Web3AuthNamespace, passwordResetTokenPrefix+token)
	if err != nil {
		return nil, err
	}
	if rec == nil {
		return nil, nil
	}
	if time.Now().Unix() > rec.ExpiresAt {
		_ = DeletePasswordResetToken(token)
		return nil, nil
	}
	return rec, nil
}

// DeletePasswordResetToken 删除重置 token 并清理过期索引。
func DeletePasswordResetToken(token string) error {
	key := passwordResetTokenPrefix + token
	if rec, _ := DBGetJson[PasswordResetTokenRecord](SECRET_DB, Web3AuthNamespace, key); rec != nil {
		_ = cacheCancelExpiration(Web3AuthNamespace, key, rec.ExpiresAt)
	}
	return SECRET_DB.DeleteKey(Web3AuthNamespace, key)
}

// GenerateResetTokenValue 生成密码重置 token 明文（rst_ + 32 字节随机 hex）。
func GenerateResetTokenValue() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return "rst_" + hex.EncodeToString(b), nil
}

// ── Password Reset 审计（恢复操作留痕）──

// PasswordResetAuditRecord 密码重置审计记录
type PasswordResetAuditRecord struct {
	ID        uint64 `json:"id"`
	EmailHash string `json:"emailHash"` // 脱敏：只存 email 哈希
	Action    string `json:"action"`    // password_reset / reset_requested / reset_verified ...
	Detail    string `json:"detail"`
	CreatedAt int64  `json:"createdAt"`
}

const passwordResetAuditPrefix = "pra:"

// PutPasswordResetAudit 写入一条审计记录（ID 单调递增）。
func PutPasswordResetAudit(emailHash, action, detail string) (*PasswordResetAuditRecord, error) {
	// AllocNextID 原子完成分配与推进（内部互斥），避免并发审计写互相覆盖
	id, err := AllocNextID("password_reset_audit")
	if err != nil {
		return nil, err
	}
	rec := &PasswordResetAuditRecord{
		ID:        id,
		EmailHash: emailHash,
		Action:    action,
		Detail:    detail,
		CreatedAt: time.Now().Unix(),
	}
	if err := DBSetJson(SECRET_DB, Web3AuthNamespace, fmt.Sprintf("%s%d", passwordResetAuditPrefix, id), rec); err != nil {
		return nil, err
	}
	return rec, nil
}

// ListPasswordResetAudits 按 ID 倒序返回最近的审计记录（最多 limit 条）。
func ListPasswordResetAudits(limit int) ([]PasswordResetAuditRecord, error) {
	if limit <= 0 {
		limit = 50
	}
	total := GetNextID("password_reset_audit")
	out := make([]PasswordResetAuditRecord, 0, limit)
	// 注意：id 为 uint64，不能用 id >= 0 作循环条件（会下溢死循环）。
	for n := uint64(0); n < total && len(out) < limit; n++ {
		id := total - 1 - n
		rec, err := DBGetJson[PasswordResetAuditRecord](SECRET_DB, Web3AuthNamespace, fmt.Sprintf("%s%d", passwordResetAuditPrefix, id))
		if err != nil {
			return nil, err
		}
		if rec != nil {
			out = append(out, *rec)
		}
	}
	return out, nil
}

// marshalOrEmpty JSON 序列化（失败时返回空字节，调用方按无数据处理）。
func marshalOrEmpty(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		return []byte{}
	}
	return b
}
