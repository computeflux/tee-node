package protocol

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestControlRoundTrip(t *testing.T) {
	m := ControlMessage{
		Type:     CtrlRegister,
		NodeID:   "node-cn-01",
		ProtoVer: ProtoVersion,
		Version:  "test",
		ProbeOK:  true,
		TS:       123456789,
	}
	var buf bytes.Buffer
	require.NoError(t, WriteControl(&buf, m))

	got, err := ReadControl(&buf)
	require.NoError(t, err)
	require.Equal(t, m, *got)
}

func TestControlOmitEmpty(t *testing.T) {
	var buf bytes.Buffer
	require.NoError(t, WriteControl(&buf, ControlMessage{Type: CtrlAck, Status: "ok"}))

	raw := buf.Bytes()
	require.NotContains(t, string(raw), "nodeId") // omitempty 生效
}

func TestReadControlEmptyInput(t *testing.T) {
	_, err := ReadControl(bytes.NewReader(nil))
	require.Error(t, err) // EOF
}

func TestWriteControlTooLarge(t *testing.T) {
	huge := make([]byte, maxControlMsg+1)
	for i := range huge {
		huge[i] = 'a'
	}
	var buf bytes.Buffer
	err := WriteControl(&buf, ControlMessage{Type: CtrlError, Status: string(huge)})
	require.Error(t, err)
}
