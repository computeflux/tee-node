package graph

import (
	"context"
	"strings"
	"testing"
	"time"

	types "github.com/computeflux/tee-provider/pkg/storage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// registerUserAndSetPassword 注册邮箱用户（OTP 登录）并设置交易密码。
// 返回登录凭证（API Key / Refresh Token / 地址）与旧密码 hash。
func registerUserAndSetPassword(t *testing.T, resolver *Resolver, email string) (apiKey, refreshToken, address, oldPasswordHash string) {
	t.Helper()
	m := &mutationResolver{Resolver: resolver}

	otp, err := resolver.OTPSvc.Generate(email, "test-client")
	require.NoError(t, err)
	resp, err := m.VerifyOtp(context.Background(), email, otp, "test-client")
	require.NoError(t, err)
	require.True(t, resp.Success)
	require.NotEmpty(t, resp.Token)
	require.NotEmpty(t, resp.RefreshToken)
	require.NotEmpty(t, resp.Address)

	oldPasswordHash = "old-password-hash-" + email
	wr, err := m.SetPassword(context.Background(), resp.Token, oldPasswordHash, "old-salt", "old-dkhash")
	require.NoError(t, err)
	require.Equal(t, "ok", wr.Status)

	return resp.Token, resp.RefreshToken, resp.Address, oldPasswordHash
}

// TestPasswordReset_FullFlow 覆盖验收标准：
//   - 邮箱验证流程自助重置钱包密码，重置后新密码可正常解密私钥（登录并用钱包）
//   - 重置后链上地址保持不变
//   - 恢复操作有审计日志
func TestPasswordReset_FullFlow(t *testing.T) {
	resolver, cleanup := setupAuthTest(t, "test-seed-reset")
	defer cleanup()

	email := "reset-user@example.com"
	_, _, address, oldPH := registerUserAndSetPassword(t, resolver, email)

	m := &mutationResolver{Resolver: resolver}
	ctx := context.Background()

	// 1. 请求重置验证码（投递到邮箱本人）
	reqResp, err := m.RequestPasswordReset(ctx, email, "test-client")
	require.NoError(t, err)
	require.True(t, reqResp.Success, "已注册用户申请重置码应成功: %s", reqResp.Error)

	storedOTP, _, err := types.GetPasswordResetOTP(email)
	require.NoError(t, err)
	require.Len(t, storedOTP, 6, "重置 OTP 应已写入存储")

	// 2. 错误 OTP → 拒绝，拿不到重置 token
	wrongOTP := "000000"
	if wrongOTP == storedOTP {
		wrongOTP = "111111"
	}
	wrongResp, err := m.VerifyPasswordResetOtp(ctx, email, wrongOTP, "test-client")
	require.NoError(t, err)
	assert.Equal(t, "error", wrongResp.Status, "错误 OTP 必须被拒绝")
	assert.Empty(t, wrongResp.RecoveryToken)

	// 3. 正确 OTP → 一次性重置 token
	vr, err := m.VerifyPasswordResetOtp(ctx, email, storedOTP, "test-client")
	require.NoError(t, err)
	require.Equal(t, "ok", vr.Status, "正确 OTP 验证应通过: %s", vr.Error)
	require.True(t, strings.HasPrefix(vr.RecoveryToken, "rst_"), "重置 token 必须带 rst_ 前缀")

	// 4. 完成重置（新密码材料：passwordHash + salt + dkHash）
	newPH, newSalt, newDk := "new-password-hash", "new-salt", "new-dkhash"
	cr, err := m.CompletePasswordReset(ctx, vr.RecoveryToken, newPH, newSalt, newDk)
	require.NoError(t, err)
	require.Equal(t, "ok", cr.Status, "密码重置应成功: %s", cr.Error)
	assert.Equal(t, address, cr.Address, "重置密码后地址必须保持不变")
	assert.NotEmpty(t, cr.Token, "重置后应签发新 API Key")
	assert.NotEmpty(t, cr.RefreshToken, "重置后应签发新 Refresh Token")

	// 5. 重加密验证：新密码可解密私钥，旧密码不可
	_, err = resolver.WalletSvc.DecryptPrivateKey(email, newPH)
	assert.NoError(t, err, "重置后应可用新密码解密私钥（正常登录并使用钱包）")
	_, err = resolver.WalletSvc.DecryptPrivateKey(email, oldPH)
	assert.Error(t, err, "重置后旧密码不应能解密私钥")

	// 6. 新凭证可用
	newTk := types.FindGatewayTokenByKey(cr.Token)
	require.NotNil(t, newTk, "重置后新 API Key 应有效")
	newEmail, err := resolveEmailFromToken(cr.Token)
	require.NoError(t, err)
	assert.Equal(t, email, newEmail)
	require.NotNil(t, types.FindRefreshToken(cr.RefreshToken), "重置后新 Refresh Token 应有效")

	// 7. 审计留痕：requested / verified / completed 三阶段均有记录
	audits, err := types.ListPasswordResetAudits(50)
	require.NoError(t, err)
	actions := map[string]bool{}
	for _, a := range audits {
		if a.EmailHash == types.HashEmailKey(email) {
			actions[a.Action] = true
		}
	}
	assert.True(t, actions["password_reset_requested"], "申请重置应留审计痕迹")
	assert.True(t, actions["password_reset_verified"], "邮箱验证通过应留审计痕迹")
	assert.True(t, actions["password_reset_completed"], "完成重置应留审计痕迹")

	// 8. 重置 token 重放 → 拒绝（单次使用）
	replay, err := m.CompletePasswordReset(ctx, vr.RecoveryToken, newPH, newSalt, newDk)
	require.NoError(t, err)
	assert.Equal(t, "error", replay.Status, "重置 token 重放必须被拒绝")
}

// TestPasswordReset_RequiresEmailVerification 安全测试：
// 未通过邮箱验证的请求无法触发重置。
func TestPasswordReset_RequiresEmailVerification(t *testing.T) {
	resolver, cleanup := setupAuthTest(t, "test-seed-reset-sec")
	defer cleanup()

	email := "sec-user@example.com"
	apiKey, _, _, oldPH := registerUserAndSetPassword(t, resolver, email)
	m := &mutationResolver{Resolver: resolver}
	ctx := context.Background()

	// 1. 伪造重置 token（从未颁发）→ 拒绝，且密码未被改动
	forged := "rst_" + strings.Repeat("ab", 32)
	resp, err := m.CompletePasswordReset(ctx, forged, "h", "s", "d")
	require.NoError(t, err)
	assert.Equal(t, "error", resp.Status, "伪造重置 token 必须被拒绝")
	_, err = resolver.WalletSvc.DecryptPrivateKey(email, oldPH)
	assert.NoError(t, err, "未通过邮箱验证时密码不得被改动")

	// 2. 登录签名 token 不能当重置 token 用（跨用途重放被拒）
	require.NoError(t, types.PutSignSession(&types.SignSession{
		Token: "sig_login_token", Email: email, ExpiresAt: time.Now().Add(time.Hour).Unix(),
	}))
	sigResp, err := m.CompletePasswordReset(ctx, "sig_login_token", "h", "s", "d")
	require.NoError(t, err)
	assert.Equal(t, "error", sigResp.Status, "sig_ token 不得用于密码重置")

	// 3. 未申请重置码 → 无法通过验证（仅凭邮箱 + 猜测 OTP 不能重置）
	vr, err := m.VerifyPasswordResetOtp(ctx, email, "123456", "test-client")
	require.NoError(t, err)
	assert.Equal(t, "error", vr.Status, "未申请重置码时验证必须失败")
	assert.Empty(t, vr.RecoveryToken)

	// 4. 未注册邮箱 → 不能申请重置码（仅限已注册用户，纯私钥用户不在此流程内）
	unknownEmail := "unknown-" + email
	rr, err := m.RequestPasswordReset(ctx, unknownEmail, "test-client")
	require.NoError(t, err)
	assert.False(t, rr.Success, "未注册邮箱不应能申请重置")
	assert.Equal(t, "account not found", rr.Error)
	_, _, err = types.GetPasswordResetOTP(unknownEmail)
	assert.Error(t, err, "未注册邮箱不应产生重置 OTP")

	// 5. 上述失败路径均未影响既有凭证
	assert.NotNil(t, types.FindGatewayTokenByKey(apiKey), "失败的重置尝试不得影响既有 API Key")
	_, err = resolver.WalletSvc.DecryptPrivateKey(email, oldPH)
	assert.NoError(t, err, "失败的重置尝试不得影响既有密码")
}

// TestPasswordReset_MissingPasswordMaterial 重置必须带完整新密码材料。
func TestPasswordReset_MissingPasswordMaterial(t *testing.T) {
	resolver, cleanup := setupAuthTest(t, "test-seed-reset-mat")
	defer cleanup()

	email := "mat-user@example.com"
	registerUserAndSetPassword(t, resolver, email)
	m := &mutationResolver{Resolver: resolver}
	ctx := context.Background()

	_, err := m.RequestPasswordReset(ctx, email, "test-client")
	require.NoError(t, err)
	storedOTP, _, err := types.GetPasswordResetOTP(email)
	require.NoError(t, err)
	vr, err := m.VerifyPasswordResetOtp(ctx, email, storedOTP, "test-client")
	require.NoError(t, err)
	require.Equal(t, "ok", vr.Status)

	// 缺 passwordHash → 拒绝（token 已消费前即校验，材料缺失不改动密码）
	resp, err := m.CompletePasswordReset(ctx, vr.RecoveryToken, "", "s", "d")
	require.NoError(t, err)
	assert.Equal(t, "error", resp.Status)

	// 缺 salt/dkHash → 拒绝
	resp2, err := m.CompletePasswordReset(ctx, vr.RecoveryToken, "ph", "", "")
	require.NoError(t, err)
	assert.Equal(t, "error", resp2.Status)
}

// TestPasswordReset_AddressConsistencyGuard 一致性守卫：token 绑定 email 与
// 账号记录地址必须派生出同一地址。DeriveSeed 大小写敏感，若重置输入的 email
// 与注册时大小写不同，会派生出不同私钥——必须中止而非覆盖密文（否则私钥与
// 地址不匹配，原地址资产无法再用该钱包操作），且 token 不被消费。
func TestPasswordReset_AddressConsistencyGuard(t *testing.T) {
	resolver, cleanup := setupAuthTest(t, "test-seed-reset-guard")
	defer cleanup()

	// 混合大小写邮箱注册（派生输入为原始 email，与注册路径一致）
	registeredEmail := "MixedCase@Example.com"
	_, _, address, oldPH := registerUserAndSetPassword(t, resolver, registeredEmail)
	require.NotEmpty(t, address)

	m := &mutationResolver{Resolver: resolver}
	ctx := context.Background()

	// 用大小写不同的 email 申请重置（账号查询大小写不敏感可命中，但派生材料不同）
	differentCase := "mixedcase@example.com"
	reqResp, err := m.RequestPasswordReset(ctx, differentCase, "test-client")
	require.NoError(t, err)
	require.True(t, reqResp.Success)

	storedOTP, _, err := types.GetPasswordResetOTP(differentCase)
	require.NoError(t, err)
	vr, err := m.VerifyPasswordResetOtp(ctx, differentCase, storedOTP, "test-client")
	require.NoError(t, err)
	require.Equal(t, "ok", vr.Status)

	// 完成重置必须被一致性守卫中止
	cr, err := m.CompletePasswordReset(ctx, vr.RecoveryToken, "new-ph", "new-salt", "new-dk")
	require.NoError(t, err)
	assert.Equal(t, "error", cr.Status, "email 大小写与注册不一致时必须中止重置")
	assert.Contains(t, cr.Error, "does not match")

	// 账号状态完好：旧密码仍可解密、地址未被改动
	_, err = resolver.WalletSvc.DecryptPrivateKey(registeredEmail, oldPH)
	assert.NoError(t, err, "守卫中止的重置不得影响既有私钥")
	user, err := getAuthUserFromContract(nil, registeredEmail)
	require.NoError(t, err)
	assert.Equal(t, address, user.Address, "守卫不得改动账号地址")
}
