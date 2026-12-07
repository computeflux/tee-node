package gate

import (
	"testing"

	"github.com/computeflux/tee-provider/pkg/chaintypes"
	"github.com/stretchr/testify/assert"
)

func TestCheckMeasurement_Allowed(t *testing.T) {
	m := []byte{0x01, 0x02, 0x03}
	allowed := []*chaintypes.CodeVersion{
		{Signer: []byte{0xaa}, Signature: []byte{0xff}}, // 不匹配
		{Signer: []byte{0xbb}, Signature: m},            // 匹配
	}
	assert.NoError(t, CheckMeasurement(m, allowed))
}

func TestCheckMeasurement_NotAllowed(t *testing.T) {
	m := []byte{0x01, 0x02, 0x03}
	allowed := []*chaintypes.CodeVersion{
		{Signer: []byte{0xaa}, Signature: []byte{0xff}},
	}
	err := CheckMeasurement(m, allowed)
	assert.ErrorIs(t, err, ErrMeasurementNotAllowed)
}

func TestCheckMeasurement_EmptyListRejected(t *testing.T) {
	// 治理未登记任何版本 → fail-closed 拒绝
	err := CheckMeasurement([]byte{0x01}, nil)
	assert.ErrorIs(t, err, ErrMeasurementNotAllowed)

	err = CheckMeasurement([]byte{0x01}, []*chaintypes.CodeVersion{})
	assert.ErrorIs(t, err, ErrMeasurementNotAllowed)
}

func TestCheckMeasurement_EmptyMeasurementRejected(t *testing.T) {
	allowed := []*chaintypes.CodeVersion{{Signature: []byte{0x01}}}
	err := CheckMeasurement(nil, allowed)
	assert.Error(t, err)
	assert.NotErrorIs(t, err, ErrMeasurementNotAllowed) // 不同错误：环境拿不到 measurement
}

func TestCheckMeasurement_NilEntriesSkipped(t *testing.T) {
	m := []byte{0x01}
	allowed := []*chaintypes.CodeVersion{nil, {Signature: m}}
	assert.NoError(t, CheckMeasurement(m, allowed))
}
