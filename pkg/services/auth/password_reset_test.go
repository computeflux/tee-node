package auth

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	types "github.com/computeflux/tee-provider/pkg/storage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setupPasswordResetTest(t *testing.T) *PasswordResetService {
	t.Helper()
	db, err := types.NewDBWithPath(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return NewPasswordResetService(600)
}

func TestPasswordResetService_RequestAndVerify(t *testing.T) {
	svc := setupPasswordResetTest(t)
	email := "alice@example.com"

	otp, err := svc.RequestReset(email, "web")
	require.NoError(t, err)
	require.Len(t, otp, 6)

	// OTP 已写入存储（与登录 OTP 分命名空间）
	storedOTP, clientID, err := types.GetPasswordResetOTP(email)
	require.NoError(t, err)
	assert.Equal(t, otp, storedOTP)
	assert.Equal(t, "web", clientID)

	// 验证通过 → 颁发一次性重置 token
	token, err := svc.VerifyReset(email, otp, "web")
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(token, "rst_"), "重置 token 必须带 rst_ 前缀")

	// OTP 验证成功后即被删除（不可重复使用）
	_, _, err = types.GetPasswordResetOTP(email)
	assert.Error(t, err)

	// 消费 token → 返回绑定邮箱；再次消费失败（单次使用）
	consumedEmail, err := svc.ConsumeResetToken(token)
	require.NoError(t, err)
	assert.Equal(t, email, consumedEmail)

	_, err = svc.ConsumeResetToken(token)
	assert.Error(t, err, "重置 token 必须单次使用，重放应失败")
}

func TestPasswordResetService_RequestRateLimit(t *testing.T) {
	svc := setupPasswordResetTest(t)
	email := "bob@example.com"

	_, err := svc.RequestReset(email, "web")
	require.NoError(t, err)

	// 60s 内再次申请 → 频率限制
	_, err = svc.RequestReset(email, "web")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "please wait")
}

func TestPasswordResetService_VerifyWrongOTP_CapAndRecovery(t *testing.T) {
	svc := setupPasswordResetTest(t)
	email := "carol@example.com"

	otp, err := svc.RequestReset(email, "web")
	require.NoError(t, err)

	// 错误 OTP → 失败且拿不到 token
	wrong := "000000"
	if wrong == otp {
		wrong = "111111"
	}
	_, err = svc.VerifyReset(email, wrong, "web")
	assert.Error(t, err)

	// 连续失败达到上限 → 当前 OTP 作废，正确 OTP 也被锁定拒绝
	for i := 0; i < PasswordResetMaxVerifyFails; i++ {
		_, err = svc.VerifyReset(email, wrong, "web")
		_ = err
	}
	_, err = svc.VerifyReset(email, otp, "web")
	assert.Error(t, err, "失败次数达上限后即使 OTP 正确也应被锁定拒绝")
	assert.Contains(t, err.Error(), "locked")

	// 重新申请会清零失败计数（新 OTP 使旧猜测失效），不会永久锁定。
	// 测试内清理发送记录以绕过 60s 发送间隔。
	delete(svc.sendRecords, normalizeEmail(email))
	newOtp, err := svc.RequestReset(email, "web")
	require.NoError(t, err, "失败计数达上限后重新申请应放行并清零计数")

	// 新验证码可正常验证并颁发重置 token
	token, err := svc.VerifyReset(email, newOtp, "web")
	require.NoError(t, err, "清零计数后新验证码应能通过验证")
	assert.True(t, strings.HasPrefix(token, "rst_"))
}

func TestPasswordResetService_ClientIDBinding(t *testing.T) {
	svc := setupPasswordResetTest(t)
	email := "dave@example.com"

	otp, err := svc.RequestReset(email, "client-a")
	require.NoError(t, err)

	// clientID 不匹配 → 拒绝（防跨客户端重放）
	_, err = svc.VerifyReset(email, otp, "client-b")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "client mismatch")
}

func TestPasswordResetService_NoRequest_NoVerify(t *testing.T) {
	svc := setupPasswordResetTest(t)

	// 未申请重置 → 无法验证（安全：仅凭邮箱不能触发重置）
	_, err := svc.VerifyReset("eve@example.com", "123456", "web")
	assert.Error(t, err)
}

func TestPasswordResetService_ConsumeInvalidToken(t *testing.T) {
	svc := setupPasswordResetTest(t)

	// 伪造 token（未颁发）→ 拒绝
	_, err := svc.ConsumeResetToken("rst_" + strings.Repeat("ab", 32))
	assert.Error(t, err)

	// 非 rst_ 前缀（如登录 sig_ token）→ 拒绝，杜绝跨用途重放
	_, err = svc.ConsumeResetToken("sig_12345_alice@example.com")
	assert.Error(t, err)

	// 空 token → 拒绝
	_, err = svc.ConsumeResetToken("")
	assert.Error(t, err)
}

func TestPasswordResetService_TokenExpiry(t *testing.T) {
	db, err := types.NewDBWithPath(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	// 直接写入一个已过期 token
	expiredToken := "rst_" + strings.Repeat("cd", 32)
	// 直接覆写为已过期记录（避免依赖 sleep 与秒边界的竞态）
	pastRec := &types.PasswordResetTokenRecord{
		Token:     expiredToken,
		Email:     "frank@example.com",
		ExpiresAt: time.Now().Add(-time.Hour).Unix(),
	}
	pastBytes, err := json.Marshal(pastRec)
	require.NoError(t, err)
	require.NoError(t, types.SECRET_DB.CacheKey(types.Web3AuthNamespace, "prt:"+expiredToken, pastBytes, pastRec.ExpiresAt))

	svc := NewPasswordResetService(600)
	_, err = svc.ConsumeResetToken(expiredToken)
	assert.Error(t, err, "过期重置 token 必须被拒绝")
}

// TestPasswordResetService_ConsumeToken_ConcurrentSingleWinner 并发消费同一 token：
// 只允许一个成功（消费临界区持锁，杜绝 check-then-act 竞态双消费）。
func TestPasswordResetService_ConsumeToken_ConcurrentSingleWinner(t *testing.T) {
	svc := setupPasswordResetTest(t)
	email := "race@example.com"

	otp, err := svc.RequestReset(email, "web")
	require.NoError(t, err)
	token, err := svc.VerifyReset(email, otp, "web")
	require.NoError(t, err)

	var wg sync.WaitGroup
	var mu sync.Mutex
	successes := 0
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := svc.ConsumeResetToken(token); err == nil {
				mu.Lock()
				successes++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	assert.Equal(t, 1, successes, "并发消费同一重置 token 只允许一个成功")
}

// TestPasswordResetService_TokenEmailTrimmed token 记录的邮箱仅去首尾空白、
// 保留大小写：DeriveSeed 对 email 原文做 HMAC（大小写敏感），注册/登录用
// 用户提交的原始 email 派生，token 必须与注册输入一致，否则完成重置会按
// 不同材料重新派生并覆盖密文（resolver 侧另有 DeriveAddress 一致性校验兜底）。
func TestPasswordResetService_TokenEmailTrimmed(t *testing.T) {
	svc := setupPasswordResetTest(t)
	rawEmail := "  Alice@Example.com  "

	otp, err := svc.RequestReset(rawEmail, "web")
	require.NoError(t, err)
	token, err := svc.VerifyReset(rawEmail, otp, "web")
	require.NoError(t, err)

	consumed, err := svc.ConsumeResetToken(token)
	require.NoError(t, err)
	assert.Equal(t, "Alice@Example.com", consumed,
		"token 记录的邮箱应仅去首尾空白、保留大小写（与注册派生输入一致）")
}

// TestPasswordResetService_TokenTrimConsistency 带首尾空白的 token：
// peek 校验与删除必须使用同一规范化值——否则「校验通过但删除落空」，
// token 在 TTL 内可被重复使用，一次性语义失效。
func TestPasswordResetService_TokenTrimConsistency(t *testing.T) {
	svc := setupPasswordResetTest(t)
	email := "trim@example.com"

	otp, err := svc.RequestReset(email, "web")
	require.NoError(t, err)
	token, err := svc.VerifyReset(email, otp, "web")
	require.NoError(t, err)

	// 带空白的 token 消费应成功且真正删除记录
	padded := "  " + token + "  "
	consumed, err := svc.ConsumeResetToken(padded)
	require.NoError(t, err)
	assert.Equal(t, email, consumed)

	// 干净 token 此时必须已失效（删除没有落空）
	_, err = svc.PeekResetToken(token)
	assert.Error(t, err, "带空白 token 消费后，原 token 必须失效")

	// RunCompleteReset 同样：带空白 token 执行一次后即失效
	// RunCompleteReset 同样：带空白 token 执行一次后即失效
	// （清理发送记录以绕过 60s 发送间隔）
	delete(svc.sendRecords, normalizeEmail(email))
	otp2, err := svc.RequestReset(email, "web2")
	require.NoError(t, err)
	token2, err := svc.VerifyReset(email, otp2, "web2")
	require.NoError(t, err)
	calls := 0
	err = svc.RunCompleteReset(" "+token2+" ", func(string) error {
		calls++
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, 1, calls)
	err = svc.RunCompleteReset(token2, func(string) error {
		t.Fatal("带空白 token 执行后重放不应再执行副作用")
		return nil
	})
	assert.Error(t, err, "带空白 token 执行后必须失效")
}

// TestPasswordResetService_PeekDoesNotConsume 只读校验不消费 token：
// 多次 Peek 成功后 token 仍可正常消费；消费后 Peek 失败。
func TestPasswordResetService_PeekDoesNotConsume(t *testing.T) {
	svc := setupPasswordResetTest(t)
	email := "peek@example.com"

	otp, err := svc.RequestReset(email, "web")
	require.NoError(t, err)
	token, err := svc.VerifyReset(email, otp, "web")
	require.NoError(t, err)

	// 多次只读校验均成功且不消费
	for i := 0; i < 3; i++ {
		rec, err := svc.PeekResetToken(token)
		require.NoError(t, err)
		require.NotNil(t, rec)
		assert.Equal(t, email, rec.Email)
	}

	// 之后仍可正常消费（单次使用）
	consumed, err := svc.ConsumeResetToken(token)
	require.NoError(t, err)
	assert.Equal(t, email, consumed)

	_, err = svc.PeekResetToken(token)
	assert.Error(t, err, "消费后只读校验应失败")
}

// TestPasswordResetService_RunCompleteReset_TokenLifecycle 副作用失败不烧 token
// （可用同一 token 重试），全部成功后才消费（重放失败）。
func TestPasswordResetService_RunCompleteReset_TokenLifecycle(t *testing.T) {
	svc := setupPasswordResetTest(t)
	email := "run@example.com"

	otp, err := svc.RequestReset(email, "web")
	require.NoError(t, err)
	token, err := svc.VerifyReset(email, otp, "web")
	require.NoError(t, err)

	// 副作用失败 → token 不消费
	calls := 0
	err = svc.RunCompleteReset(token, func(string) error {
		calls++
		return fmt.Errorf("simulated side-effect failure")
	})
	assert.Error(t, err)
	assert.Equal(t, 1, calls)

	// 同一 token 重试 → 副作用成功 → token 被消费
	var gotEmail string
	err = svc.RunCompleteReset(token, func(em string) error {
		calls++
		gotEmail = em
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, email, gotEmail)

	// 重放 → 失败，副作用不再执行
	err = svc.RunCompleteReset(token, func(string) error {
		t.Fatal("重放不应再执行副作用")
		return nil
	})
	assert.Error(t, err)
	assert.Equal(t, 2, calls, "重放时副作用不应再执行")
}

// TestPasswordResetService_RunCompleteReset_ConcurrentSingleRun 并发双提交：
// completeMu 串行化全流程，只允许一次成功执行副作用。
func TestPasswordResetService_RunCompleteReset_ConcurrentSingleRun(t *testing.T) {
	svc := setupPasswordResetTest(t)
	email := "conc@example.com"

	otp, err := svc.RequestReset(email, "web")
	require.NoError(t, err)
	token, err := svc.VerifyReset(email, otp, "web")
	require.NoError(t, err)

	var wg sync.WaitGroup
	var mu sync.Mutex
	successes, fnCalls := 0, 0
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := svc.RunCompleteReset(token, func(string) error {
				mu.Lock()
				fnCalls++
				mu.Unlock()
				return nil
			})
			if err == nil {
				mu.Lock()
				successes++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	assert.Equal(t, 1, successes, "并发完成重置只允许一个成功")
	assert.Equal(t, 1, fnCalls, "副作用只允许执行一次")
}
