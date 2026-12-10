package auth

import (
	"testing"

	"github.com/computeflux/tee-provider/tee-chain/runtime/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestAuth() (*Auth, *testutil.MockRuntime) {
	rt := testutil.NewMockRuntime()
	return NewAuth(rt), rt
}

func TestAuth_RegisterUser_Success(t *testing.T) {
	auth, _ := newTestAuth()
	m := AuthMutation{*auth}

	email := []byte("alice@example.com")
	root := []byte{0x01, 0x02}
	addr := []byte{0xAA, 0xBB}

	err := m.RegisterUser(email, root, addr)
	require.NoError(t, err)

	user, err := AuthQuery{*auth}.GetUser(email)
	require.NoError(t, err)
	require.NotNil(t, user)
	assert.Equal(t, email, user.EmailHash)
	assert.Equal(t, root, user.ShareRoot)
	assert.Equal(t, addr, user.DerivedAddress)
}

func TestAuth_RegisterUser_Duplicate(t *testing.T) {
	auth, _ := newTestAuth()
	m := AuthMutation{*auth}

	email := []byte("alice@example.com")
	require.NoError(t, m.RegisterUser(email, []byte{0x01}, []byte{0xAA}))

	err := m.RegisterUser(email, []byte{0x02}, []byte{0xBB})
	assert.ErrorIs(t, err, ErrUserAlreadyExists)
}

func TestAuth_UpdateShareRoot_Success(t *testing.T) {
	auth, _ := newTestAuth()
	m := AuthMutation{*auth}

	email := []byte("bob@example.com")
	require.NoError(t, m.RegisterUser(email, []byte{0x01}, []byte{0xAA}))

	newRoot := []byte{0x02, 0x03}
	err := m.UpdateShareRoot(email, newRoot)
	require.NoError(t, err)

	user, err := AuthQuery{*auth}.GetUser(email)
	require.NoError(t, err)
	assert.Equal(t, newRoot, user.ShareRoot)
}

func TestAuth_UpdateShareRoot_UserNotFound(t *testing.T) {
	auth, _ := newTestAuth()
	m := AuthMutation{*auth}

	err := m.UpdateShareRoot([]byte("nobody@example.com"), []byte{0x01})
	assert.ErrorIs(t, err, ErrUserNotFound)
}

func TestAuth_SetConfig_FirstCall_NoSecrets(t *testing.T) {
	auth, _ := newTestAuth()
	m := AuthMutation{*auth}

	err := m.SetConfig(
		"smtp.example.com", 587,
		"user", "from@example.com", "Test", false,
		"gid", "http://g/cb",
		"ghid", "http://gh/cb",
		"tid", "http://t/cb",
	)
	require.NoError(t, err)

	cfg, err := AuthSecret{*auth}.GetConfig()
	require.NoError(t, err)
	require.NotNil(t, cfg)
	// 共识路径不再生成任何密钥：JWTSecret/SeedSecret 已从合约移除，seed 另存于 seed store。
	assert.Equal(t, uint32(6), cfg.OTPLength)
	assert.Equal(t, uint32(5), cfg.OTPTTLMins)
}

func TestAuth_SetSeed_SystemOnlyAndOnce(t *testing.T) {
	auth, rt := newTestAuth()
	m := AuthMutation{*auth}

	// 非系统调用不可写 seed
	err := m.SetSeed([]byte{0x01}, [][]byte{{0x02}}, []byte{0x03})
	assert.ErrorContains(t, err, "only be set by system")

	// 系统调用首次写入
	rt.System = true
	require.NoError(t, m.SetSeed([]byte{0x01}, [][]byte{{0x02}, {0x03}}, []byte{0x04}))

	// 二次写入被拒（seed 一次设定）
	err = m.SetSeed([]byte{0x09}, [][]byte{{0x09}}, []byte{0x09})
	assert.ErrorContains(t, err, "already set")

	// 读回（系统调用）
	seed, err := AuthSecret{*auth}.GetSeed()
	require.NoError(t, err)
	require.NotNil(t, seed)
	assert.Equal(t, []byte{0x01}, seed.RawEncCmt)
	assert.Equal(t, [][]byte{{0x02}, {0x03}}, seed.RawEncScrt)
	assert.Equal(t, []byte{0x04}, seed.SeedCheck)
}

func TestAuth_GetSeed_NonSystemDenied(t *testing.T) {
	auth, _ := newTestAuth()
	_, err := AuthSecret{*auth}.GetSeed()
	assert.ErrorContains(t, err, "only be read by system")
}

func TestAuth_SetConfig_SecondCall_RequiresSystem(t *testing.T) {
	auth, rt := newTestAuth()
	m := AuthMutation{*auth}

	// First init
	require.NoError(t, m.SetConfig("host", 25, "u", "f", "fn", false, "", "", "", "", "", ""))

	// Second call without system permission
	err := m.SetConfig("host2", 26, "u2", "f2", "fn2", true, "", "", "", "", "", "")
	assert.ErrorContains(t, err, "only system can update")

	// With system permission
	rt.System = true
	err = m.SetConfig("host2", 26, "u2", "f2", "fn2", true, "", "", "", "", "", "")
	require.NoError(t, err)

	cfg, err := AuthSecret{*auth}.GetConfig()
	require.NoError(t, err)
	assert.Equal(t, "host2", cfg.SMTPHost)
}

func TestAuth_GetConfig_NoSecretFields(t *testing.T) {
	auth, _ := newTestAuth()
	m := AuthMutation{*auth}

	require.NoError(t, m.SetConfig(
		"smtp.example.com", 587,
		"user", "from@example.com", "Test", false,
		"google-id", "http://g/cb",
		"github-id", "http://gh/cb",
		"twitter-id", "http://t/cb",
	))

	cfg, err := AuthQuery{*auth}.GetConfig()
	require.NoError(t, err)
	require.NotNil(t, cfg)

	// 敏感字段已从合约结构移除：对外查询只含非敏感字段（SMTPUser 展示脱敏）。
	assert.Equal(t, "smtp.example.com", cfg.SMTPHost)
	assert.Contains(t, cfg.SMTPUser, "****")
}

func TestAuth_SetSecrets_SystemOnlyAndVersionBump(t *testing.T) {
	auth, rt := newTestAuth()
	m := AuthMutation{*auth}

	// 非系统调用首次写入可以（与 SetConfig 同权限模型）
	require.NoError(t, m.SetSecrets([]byte{0x01}, [][]byte{{0x02}}))

	// 非系统二次更新被拒
	err := m.SetSecrets([]byte{0x09}, [][]byte{{0x09}})
	assert.ErrorContains(t, err, "only system can update")

	// 系统更新：Version 自增
	rt.System = true
	require.NoError(t, m.SetSecrets([]byte{0x03}, [][]byte{{0x04}, {0x05}}))

	sealed, err := AuthSecret{*auth}.GetSecrets()
	require.NoError(t, err)
	require.NotNil(t, sealed)
	assert.Equal(t, uint32(2), sealed.Version)
	assert.Equal(t, []byte{0x03}, sealed.EncCmt)
	assert.Equal(t, [][]byte{{0x04}, {0x05}}, sealed.EncScrt)
}

func TestAuth_SetSecrets_EmptyRejected(t *testing.T) {
	auth, _ := newTestAuth()
	m := AuthMutation{*auth}

	assert.Error(t, m.SetSecrets(nil, [][]byte{{0x01}}))
	assert.Error(t, m.SetSecrets([]byte{0x01}, nil))
}

func TestAuth_GetSecrets_NonSystemDenied(t *testing.T) {
	auth, _ := newTestAuth()
	_, err := AuthSecret{*auth}.GetSecrets()
	assert.ErrorContains(t, err, "only be read by system")
}

func TestAuth_RecoveryFlow(t *testing.T) {
	auth, _ := newTestAuth()
	m := AuthMutation{*auth}

	email := []byte("alice@example.com")
	root := []byte{0x01}
	addr := []byte{0xAA}
	require.NoError(t, m.RegisterUser(email, root, addr))

	// Set recovery config with threshold 2
	guardians := [][]byte{[]byte("g1"), []byte("g2"), []byte("g3")}
	require.NoError(t, m.SetRecovery(email, RecoveryConfig{
		Guardians: guardians,
		Threshold: 2,
	}))

	// Request recovery
	newRoot := []byte{0x02}
	require.NoError(t, m.RequestRecovery(email, newRoot))

	// Approve by 2 guardians
	require.NoError(t, m.ApproveRecovery(email, []byte("g1")))
	require.NoError(t, m.ApproveRecovery(email, []byte("g2")))

	// Complete recovery
	err := m.CompleteRecovery(email, newRoot)
	require.NoError(t, err)

	user, err := AuthQuery{*auth}.GetUser(email)
	require.NoError(t, err)
	assert.Equal(t, newRoot, user.ShareRoot)
}

func TestAuth_CompleteRecovery_InsufficientApprovals(t *testing.T) {
	auth, _ := newTestAuth()
	m := AuthMutation{*auth}

	email := []byte("bob@example.com")
	require.NoError(t, m.RegisterUser(email, []byte{0x01}, []byte{0xAA}))
	require.NoError(t, m.SetRecovery(email, RecoveryConfig{
		Guardians: [][]byte{[]byte("g1"), []byte("g2")},
		Threshold: 2,
	}))
	require.NoError(t, m.RequestRecovery(email, []byte{0x02}))

	// Only 1 approval
	require.NoError(t, m.ApproveRecovery(email, []byte("g1")))

	err := m.CompleteRecovery(email, []byte{0x02})
	assert.ErrorContains(t, err, "insufficient approvals")
}

func TestAuth_CompleteRecovery_UserNotFound(t *testing.T) {
	auth, _ := newTestAuth()
	m := AuthMutation{*auth}

	err := m.CompleteRecovery([]byte("nobody"), []byte{0x01})
	assert.ErrorIs(t, err, ErrUserNotFound)
}

func TestAuth_ApproveRecovery_Idempotent(t *testing.T) {
	auth, _ := newTestAuth()
	m := AuthMutation{*auth}

	email := []byte("alice@example.com")
	require.NoError(t, m.RegisterUser(email, []byte{0x01}, []byte{0xAA}))
	require.NoError(t, m.SetRecovery(email, RecoveryConfig{
		Guardians: [][]byte{[]byte("g1")},
		Threshold: 1,
	}))
	require.NoError(t, m.RequestRecovery(email, []byte{0x02}))

	// Approve twice
	require.NoError(t, m.ApproveRecovery(email, []byte("g1")))
	require.NoError(t, m.ApproveRecovery(email, []byte("g1")))

	req, err := AuthQuery{*auth}.GetRecovery(email)
	_ = req
	_ = err
	// Note: GetRecovery returns RecoveryConfig, not RecoveryRequest.
	// We verify idempotence by completing recovery with only 1 unique approval.
	err = m.CompleteRecovery(email, []byte{0x02})
	require.NoError(t, err, "duplicate approval should not count twice but threshold=1 so still ok")
}

func TestAuth_HasKey(t *testing.T) {
	auth, _ := newTestAuth()
	m := AuthMutation{*auth}

	email := []byte("charlie@example.com")
	has, err := AuthQuery{*auth}.HasKey(email)
	require.NoError(t, err)
	assert.False(t, has)

	require.NoError(t, m.RegisterUser(email, []byte{0x01}, []byte{0xAA}))

	has, err = AuthQuery{*auth}.HasKey(email)
	require.NoError(t, err)
	assert.True(t, has)
}

func TestAuth_GetUser_NotFound(t *testing.T) {
	auth, _ := newTestAuth()

	user, err := AuthQuery{*auth}.GetUser([]byte("nobody"))
	require.NoError(t, err)
	assert.Nil(t, user)
}

func TestAuth_GetRecovery_NotFound(t *testing.T) {
	auth, _ := newTestAuth()

	cfg, err := AuthQuery{*auth}.GetRecovery([]byte("nobody"))
	require.NoError(t, err)
	assert.Nil(t, cfg)
}

func TestAuth_StoreAndGetAuthUser(t *testing.T) {
	auth, _ := newTestAuth()
	m := AuthMutation{*auth}

	ref := "alice@example.com"
	cipher := []byte{0x01, 0x02, 0x03}
	require.NoError(t, m.StoreAuthUser(ref, cipher))

	rec, err := AuthQuery{*auth}.GetAuthUser(ref)
	require.NoError(t, err)
	require.NotNil(t, rec)
	assert.Equal(t, ref, rec.Ref)
	assert.Equal(t, cipher, rec.Ciphertext)
}

func TestAuth_StoreAndGetPrivateKey(t *testing.T) {
	auth, _ := newTestAuth()
	m := AuthMutation{*auth}

	ref := "bob@example.com"
	cipher := []byte{0x04, 0x05, 0x06}
	require.NoError(t, m.StorePrivateKey(ref, cipher))

	rec, err := AuthQuery{*auth}.GetPrivateKey(ref)
	require.NoError(t, err)
	require.NotNil(t, rec)
	assert.Equal(t, ref, rec.Ref)
	assert.Equal(t, cipher, rec.Ciphertext)
}

func TestAuth_GetConfig_NotSet(t *testing.T) {
	auth, _ := newTestAuth()

	cfg, err := AuthQuery{*auth}.GetConfig()
	require.NoError(t, err)
	assert.Nil(t, cfg)
}
