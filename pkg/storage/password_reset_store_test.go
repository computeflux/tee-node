package storage

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPasswordResetOTP_Lifecycle(t *testing.T) {
	newTypesTestDB(t)

	// HashEmailKey 大小写不敏感：不同大小写应命中同一条记录
	require.NoError(t, PutPasswordResetOTP("User@Example.com", "123456", "client-1", 600))
	otp, clientID, err := GetPasswordResetOTP("user@example.com")
	require.NoError(t, err)
	assert.Equal(t, "123456", otp)
	assert.Equal(t, "client-1", clientID)

	require.NoError(t, DeletePasswordResetOTP("user@example.com"))
	_, _, err = GetPasswordResetOTP("user@example.com")
	assert.Error(t, err, "删除后不应再读到重置 OTP")
}

func TestPasswordResetOTP_Expired(t *testing.T) {
	newTypesTestDB(t)

	// 直接写入一条已过期记录（避免依赖 sleep 与秒边界的竞态）
	key := "pro:" + HashEmailKey("expired@example.com")
	past := time.Now().Add(-time.Hour).Unix()
	require.NoError(t, SECRET_DB.CacheKey(Web3AuthNamespace, key,
		[]byte(fmt.Sprintf("%d:%s:%s", past, "654321", "")), past))
	_, _, err := GetPasswordResetOTP("expired@example.com")
	assert.Error(t, err, "过期重置 OTP 必须被拒绝")
}

func TestPasswordResetToken_SingleUse(t *testing.T) {
	newTypesTestDB(t)

	token := "rst_" + strings.Repeat("ab", 32)
	require.NoError(t, PutPasswordResetToken(token, "u@example.com", 600))

	rec, err := GetPasswordResetToken(token)
	require.NoError(t, err)
	require.NotNil(t, rec)
	assert.Equal(t, "u@example.com", rec.Email)
	assert.False(t, rec.Used)

	require.NoError(t, DeletePasswordResetToken(token))
	rec, err = GetPasswordResetToken(token)
	require.NoError(t, err)
	assert.Nil(t, rec, "删除后 token 不应再可读")
}

func TestPasswordResetToken_Expired(t *testing.T) {
	newTypesTestDB(t)

	token := "rst_" + strings.Repeat("cd", 32)
	// 直接写入一条已过期记录（避免依赖 sleep 与秒边界的竞态）
	pastRec := &PasswordResetTokenRecord{
		Token:     token,
		Email:     "u@example.com",
		ExpiresAt: time.Now().Add(-time.Hour).Unix(),
	}
	require.NoError(t, SECRET_DB.CacheKey(Web3AuthNamespace, "prt:"+token, marshalOrEmpty(pastRec), pastRec.ExpiresAt))

	rec, err := GetPasswordResetToken(token)
	require.NoError(t, err)
	assert.Nil(t, rec, "过期 token 必须返回 nil")
}

func TestPasswordResetAudit(t *testing.T) {
	newTypesTestDB(t)

	rec, err := PutPasswordResetAudit("hash1", "password_reset_requested", "detail-1")
	require.NoError(t, err)
	assert.Equal(t, uint64(0), rec.ID)

	rec2, err := PutPasswordResetAudit("hash2", "password_reset_completed", "detail-2")
	require.NoError(t, err)
	assert.Equal(t, uint64(1), rec2.ID)

	list, err := ListPasswordResetAudits(10)
	require.NoError(t, err)
	require.Len(t, list, 2)
	assert.Equal(t, uint64(1), list[0].ID, "审计列表应按 ID 倒序（最新在前）")
	assert.Equal(t, "password_reset_completed", list[0].Action)
	assert.Equal(t, uint64(0), list[1].ID)

	limited, err := ListPasswordResetAudits(1)
	require.NoError(t, err)
	require.Len(t, limited, 1)
}
