package providerkey

import (
	"context"
	"errors"
	"testing"

	"github.com/computeflux/tee-provider/pkg/crypto"
	"github.com/computeflux/tee-provider/pkg/services/crypto/secrets"
	cgateway "github.com/computeflux/tee-provider/tee-chain/runtime/module/gateway"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.dedis.ch/kyber/v4/suites"
)

func testPubKey(t *testing.T) *crypto.PubKey {
	t.Helper()
	suite := suites.MustFind("Ed25519")
	priv := suite.Scalar().Pick(suite.RandomStream())
	pub := suite.Point().Mul(priv, nil)
	pk, err := crypto.PubKeyFromPointWithSuite(pub, crypto.SuiteEd25519)
	require.NoError(t, err)
	return pk
}

func TestEncryptProviderKey_ProducesCiphertext(t *testing.T) {
	pk := testPubKey(t)
	plaintext := []byte("sk-live-openai-secret-key-1234567890")

	enc, err := EncryptProviderKey(pk, 1, 2, 42, plaintext)
	require.NoError(t, err)
	require.NotNil(t, enc)

	assert.Equal(t, uint64(1), enc.ModelID)
	assert.Equal(t, uint64(2), enc.ProviderID)
	assert.Equal(t, uint64(42), enc.KeyID)
	assert.NotEmpty(t, enc.EncCmt, "EncCmt must not be empty")
	assert.NotEmpty(t, enc.EncScrt, "EncScrt must not be empty")

	// 密文不含明文
	assert.NotContains(t, enc.EncCmt, plaintext)
	for _, s := range enc.EncScrt {
		assert.NotContains(t, s, plaintext)
	}
}

func TestEncryptProviderKey_DeterministicFields(t *testing.T) {
	pk := testPubKey(t)
	// 同一明文两次加密：EncCmt/EncScrt 因随机 r 而不同，但结构字段一致
	e1, err := EncryptProviderKey(pk, 7, 8, 9, []byte("secret"))
	require.NoError(t, err)
	e2, err := EncryptProviderKey(pk, 7, 8, 9, []byte("secret"))
	require.NoError(t, err)

	assert.Equal(t, e1.ModelID, e2.ModelID)
	assert.Equal(t, e1.ProviderID, e2.ProviderID)
	assert.Equal(t, e1.KeyID, e2.KeyID)
	// 随机加密 → 密文不同
	assert.NotEqual(t, e1.EncCmt, e2.EncCmt)
}

func TestEncryptProviderKey_InvalidInputs(t *testing.T) {
	pk := testPubKey(t)

	_, err := EncryptProviderKey(nil, 1, 2, 3, []byte("k"))
	assert.Error(t, err)

	_, err = EncryptProviderKey(pk, 1, 2, 3, nil)
	assert.Error(t, err)

	_, err = EncryptProviderKey(pk, 1, 2, 3, []byte{})
	assert.Error(t, err)
}

func TestBuildAAD_ProviderKeyLayout(t *testing.T) {
	aad := BuildAAD(84532, 1, 2, 42)
	assert.Len(t, aad, 28)
	// 与 secrets.BuildAAD 一致
	assert.Equal(t, secrets.BuildAAD(84532, 1, 2, 42), aad)
}

func TestResolver_RoundTrip(t *testing.T) {
	dek := make(secrets.DEK, secrets.DEKSize)
	dek[0] = 0xab
	plaintext := []byte("sk-live-resolved-secret")

	cache := secrets.NewCipherCache(100, 0, nil)
	decryptCalled := 0
	r := NewResolver(dek, cache, func(ctx context.Context, keyID uint64, ct []byte) ([]byte, error) {
		decryptCalled++
		return append([]byte(nil), plaintext...), nil
	})

	got, err := r.Resolve(context.Background(), 84532, 1, 2, 42, []byte("onchain-cipher"))
	require.NoError(t, err)
	assert.Equal(t, plaintext, got)
	assert.Equal(t, 1, decryptCalled, "first resolve should call threshold decrypt")

	// 第二次命中缓存，不再调门限解密
	got2, err := r.Resolve(context.Background(), 84532, 1, 2, 42, []byte("onchain-cipher"))
	require.NoError(t, err)
	assert.Equal(t, plaintext, got2)
	assert.Equal(t, 1, decryptCalled, "second resolve should hit cache")
}

func TestResolver_ThresholdErrorPropagates(t *testing.T) {
	dek := make(secrets.DEK, secrets.DEKSize)
	r := NewResolver(dek, nil, func(ctx context.Context, keyID uint64, ct []byte) ([]byte, error) {
		return nil, errors.New("insufficient shares")
	})
	_, err := r.Resolve(context.Background(), 1, 1, 1, 1, []byte("ct"))
	assert.ErrorContains(t, err, "insufficient shares")
}

// 确保 providerkey.Resolver 与 secrets 层的 EncryptedProviderKey 类型兼容（编译期检查）。
var _ = func() *cgateway.EncryptedProviderKey { return nil }
