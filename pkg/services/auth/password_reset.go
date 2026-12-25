package auth

import (
	"crypto/subtle"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	types "github.com/computeflux/tee-provider/pkg/storage"
)

// ── 密码重置服务（忘记密码 → 邮箱 OTP 验证 → 一次性重置 token）──
//
// 安全模型：
//  1. RequestReset 只把验证码投递到邮箱本人，任何调用方都无法绕过邮箱
//     所有权拿到验证码（防刷：发送间隔 / 日上限；失败达上限作废当前 OTP，
//     重新申请会清零失败计数，不造成永久锁定）。
//  2. VerifyReset 校验 OTP（constant-time 比较 + clientID 绑定），通过后
//     颁发一次性短期重置 token（rst_ 前缀，默认 10 分钟有效）。
//  3. ConsumeResetToken 单次消费（用后即删），重放直接失败。
//
// 与登录 OTPService 分存储命名空间（pro: / prt:），登录验证码不能用于
// 重置，反之亦然，杜绝跨用途重放。

const (
	// PasswordResetSendInterval 同一邮箱两次重置验证码的最小间隔
	PasswordResetSendInterval = 60 * time.Second
	// PasswordResetMaxDailySends 同一邮箱每日最大发送次数
	PasswordResetMaxDailySends = 10
	// PasswordResetMaxVerifyFails 连续验证失败上限（达到后锁定，需重新申请）
	PasswordResetMaxVerifyFails = 5
	// PasswordResetTokenTTLSeconds 一次性重置 token 有效期
	PasswordResetTokenTTLSeconds = 600
)

// PasswordResetService 密码重置 OTP 与一次性 token 的生成/校验
type PasswordResetService struct {
	otpTTLSeconds int

	mu              sync.Mutex
	sendRecords     map[string]time.Time // email -> 上次发送时间
	verifyFailCount map[string]int       // email -> 连续验证失败次数
	completeMu      sync.Mutex           // 串行化 completePasswordReset 的「校验→副作用→消费」全流程
}

// NewPasswordResetService 创建密码重置服务。otpTTLSecs <= 0 时取默认 10 分钟。
func NewPasswordResetService(otpTTLSecs int) *PasswordResetService {
	if otpTTLSecs <= 0 {
		otpTTLSecs = PasswordResetTokenTTLSeconds
	}
	return &PasswordResetService{
		otpTTLSeconds:   otpTTLSecs,
		sendRecords:     make(map[string]time.Time),
		verifyFailCount: make(map[string]int),
	}
}

// RequestReset 生成密码重置 OTP 并写入存储（不直接发邮件，由调用方经
// EmailService 投递，与 RequestOtp resolver 的模式一致）。返回 OTP 明文。
//
// 防刷：发送间隔、每日上限；验证失败达上限会作废当前 OTP，重新申请即清零计数。
func (s *PasswordResetService) RequestReset(email, clientID string) (string, error) {
	key := normalizeEmail(email)
	if key == "" {
		return "", fmt.Errorf("invalid email")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	// 1. 发送频率限制
	if lastSend, ok := s.sendRecords[key]; ok {
		if elapsed := time.Since(lastSend); elapsed < PasswordResetSendInterval {
			return "", fmt.Errorf("please wait %ds before requesting another reset code",
				int(PasswordResetSendInterval.Seconds()-elapsed.Seconds()))
		}
	}

	// 2. 每日发送上限
	dailyCount, err := s.getDailySendCount(key)
	if err == nil && dailyCount >= PasswordResetMaxDailySends {
		return "", fmt.Errorf("daily reset code limit reached, please try again tomorrow")
	}

	// 3. 验证失败计数清零：重新申请会生成新 OTP（旧猜测全部失效），
	//    放行并清零，由发送间隔/日上限限流，避免失败计数造成永久锁定
	//    （否则可被利用：对受害者邮箱刷 5 次错误 OTP 即永久阻断其重置）。
	delete(s.verifyFailCount, key)

	// 4. 生成 OTP 并存储
	otp, err := generateNumericOTP(6)
	if err != nil {
		return "", fmt.Errorf("generate reset otp: %w", err)
	}
	if err := types.PutPasswordResetOTP(key, otp, clientID, s.otpTTLSeconds); err != nil {
		return "", fmt.Errorf("store reset otp: %w", err)
	}

	// 5. 更新发送记录、清除失败计数
	s.sendRecords[key] = time.Now()
	s.incrementDailySendCount(key)
	delete(s.verifyFailCount, key)

	return otp, nil
}

// VerifyReset 校验密码重置 OTP。验证通过：删除 OTP、清除失败计数、
// 颁发一次性重置 token 并返回；失败：累计失败次数，达到上限后锁定
// （OTP 作废，必须重新申请）。未通过邮箱验证绝不可能拿到 token。
func (s *PasswordResetService) VerifyReset(email, otp, clientID string) (string, error) {
	key := normalizeEmail(email)

	s.mu.Lock()
	defer s.mu.Unlock()

	// 锁定检查
	if fails := s.verifyFailCount[key]; fails >= PasswordResetMaxVerifyFails {
		return "", fmt.Errorf("account locked due to too many failed attempts, please request a new reset code")
	}

	storedOTP, storedClientID, err := types.GetPasswordResetOTP(key)
	if err != nil {
		return "", err
	}

	// constant-time 比较，避免时序侧信道
	if subtle.ConstantTimeCompare([]byte(storedOTP), []byte(strings.TrimSpace(otp))) != 1 {
		s.verifyFailCount[key]++
		remaining := PasswordResetMaxVerifyFails - s.verifyFailCount[key]
		if remaining <= 0 {
			_ = types.DeletePasswordResetOTP(key)
			return "", fmt.Errorf("too many failed attempts, reset code has been invalidated, please request a new one")
		}
		return "", fmt.Errorf("invalid reset code, %d attempts remaining", remaining)
	}

	// clientID 绑定校验（生成时绑定了 clientID 则必须匹配）
	if storedClientID != "" && storedClientID != clientID {
		return "", fmt.Errorf("reset code client mismatch")
	}

	// 验证成功：清理 OTP 与失败计数，颁发一次性重置 token
	_ = types.DeletePasswordResetOTP(key)
	delete(s.verifyFailCount, key)
	delete(s.sendRecords, key)

	token, err := types.GenerateResetTokenValue()
	if err != nil {
		return "", fmt.Errorf("generate reset token: %w", err)
	}
	// token 绑定「仅去首尾空白」的 email（保留大小写）：DeriveSeed/DerivePrivateKey
	// 直接对 email 原文做 HMAC（大小写敏感），注册/登录路径用用户提交的原始
	// email 派生，token 必须与注册输入一致，否则完成重置会按不同材料重新
	// 派生并覆盖密文（CompletePasswordReset 侧另有 DeriveAddress 一致性校验兜底）。
	if err := types.PutPasswordResetToken(token, strings.TrimSpace(email), PasswordResetTokenTTLSeconds); err != nil {
		return "", fmt.Errorf("store reset token: %w", err)
	}
	return token, nil
}

// ConsumeResetToken 消费一次性重置 token：校验存在、未使用、未过期后
// 立即删除（单次使用），返回绑定邮箱。任何非法/过期/已用 token 均失败。
// 持锁执行「读取-校验-删除」，保证并发消费原子性（见函数内注释）。
func (s *PasswordResetService) ConsumeResetToken(token string) (string, error) {
	// 入口统一 trim：peek 与 delete 必须使用同一规范化值，否则带空白的
	// token 会「校验通过但删除落空」，一次性语义失效。
	token = strings.TrimSpace(token)
	s.mu.Lock()
	defer s.mu.Unlock()

	rec, err := s.peekResetTokenLocked(token)
	if err != nil {
		return "", err
	}
	// 单次使用：消费即删除，重放失败
	if err := types.DeletePasswordResetToken(token); err != nil {
		return "", fmt.Errorf("consume reset token: %w", err)
	}
	return rec.Email, nil
}

// PeekResetToken 只读校验一次性重置 token（不消费）：返回 token 记录
// （绑定邮箱 + 过期时间）。非法/过期/已消费 token 均失败；校验失败不烧 token。
func (s *PasswordResetService) PeekResetToken(token string) (*types.PasswordResetTokenRecord, error) {
	token = strings.TrimSpace(token)
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.peekResetTokenLocked(token)
}

// peekResetTokenLocked 只读校验内部实现（调用方须持有 s.mu）。
func (s *PasswordResetService) peekResetTokenLocked(token string) (*types.PasswordResetTokenRecord, error) {
	token = strings.TrimSpace(token)
	if !strings.HasPrefix(token, "rst_") || len(token) <= len("rst_") {
		return nil, fmt.Errorf("invalid reset token")
	}
	rec, err := types.GetPasswordResetToken(token)
	if err != nil {
		return nil, fmt.Errorf("invalid reset token")
	}
	if rec == nil || rec.Used {
		return nil, fmt.Errorf("invalid or expired reset token")
	}
	return rec, nil
}

// RunCompleteReset 在 complete 锁下执行密码重置副作用流程（completePasswordReset resolver 用）：
//
//  1. 只读校验 token（不消费）——校验失败不烧 token；
//  2. 执行 fn(email) 完成副作用（账号校验/重加密/凭证更新等）——fn 失败直接
//     返回且不消费 token，调用方回滚自身副作用后可用同一 token 重试；
//  3. 全部成功后才消费（删除）token——单次使用，并发双提交在只读校验或此步失败。
//
// completeMu 串行化整个「校验→副作用→消费」流程：无锁时两个并发请求可能都
// 通过只读校验并交错执行副作用，落出密文与密码材料不一致的状态。
func (s *PasswordResetService) RunCompleteReset(token string, fn func(email string) error) error {
	// 入口统一 trim：peek 与末尾的 delete 使用同一规范化值（带空白的 token
	// 不得「校验通过、副作用执行、但删除落空」导致 TTL 内可重复使用）。
	token = strings.TrimSpace(token)
	s.completeMu.Lock()
	defer s.completeMu.Unlock()

	rec, err := s.peekResetTokenLocked(token)
	if err != nil {
		return err
	}
	if err := fn(rec.Email); err != nil {
		return err
	}
	return types.DeletePasswordResetToken(token)
}

// ── 日发送计数（基于 Pebble 存储，跨重启有效）──

func (s *PasswordResetService) dailyCountKey(email string) string {
	today := time.Now().Format("2006-01-02")
	// key 中 email 做哈希（与 auth_store「email 只存 hash」约定一致，避免明文落 key）
	return fmt.Sprintf("pr_daily:%s:%s", today, types.HashEmailKey(email))
}

func (s *PasswordResetService) getDailySendCount(email string) (int, error) {
	b, err := types.SECRET_DB.GetKey(types.Web3AuthNamespace, s.dailyCountKey(email))
	if err != nil {
		return 0, nil
	}
	n, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	return n, nil
}

func (s *PasswordResetService) incrementDailySendCount(email string) {
	count, _ := s.getDailySendCount(email)
	count++
	_ = types.SECRET_DB.SetKey(types.Web3AuthNamespace, s.dailyCountKey(email), []byte(strconv.Itoa(count)))
}
