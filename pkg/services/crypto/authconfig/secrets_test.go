package authconfig

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPlaintext_MarshalUnmarshalRoundTrip(t *testing.T) {
	in := &Plaintext{
		SMTPPassword:        "smtp-pass-123",
		GoogleClientSecret:  "gsec-abc",
		GitHubClientSecret:  "ghsec-def",
		TwitterClientSecret: "tsec-ghi",
	}

	raw, err := in.Marshal()
	require.NoError(t, err)
	assert.NotEmpty(t, raw) // 序列化非空

	out, err := UnmarshalPlaintext(raw)
	require.NoError(t, err)
	assert.Equal(t, in, out)
}

func TestPlaintext_EmptyFieldsRoundTrip(t *testing.T) {
	// 全空 blob 也合法（部分字段未配置的场景）
	in := &Plaintext{}
	raw, err := in.Marshal()
	require.NoError(t, err)

	out, err := UnmarshalPlaintext(raw)
	require.NoError(t, err)
	assert.Equal(t, in, out)
}

func TestUnmarshalPlaintext_CorruptedRejected(t *testing.T) {
	_, err := UnmarshalPlaintext([]byte("not-json{{{"))
	assert.Error(t, err)
	assert.ErrorContains(t, err, "unmarshal plaintext blob")
}

func TestUnmarshalPlaintext_WrongShapeRejected(t *testing.T) {
	// JSON 合法但字段类型错位 → 解析失败
	_, err := UnmarshalPlaintext([]byte(`{"smtpPassword": 123}`))
	assert.Error(t, err)
}
