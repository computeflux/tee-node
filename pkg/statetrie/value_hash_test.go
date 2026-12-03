package statetrie

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// ValueHashAt must work on root-only tries, i.e. without retaining externalized
// value bytes.
func TestValueHashAt(t *testing.T) {
	tr := NewRootOnly(DefaultMaxInlineValue)
	small := []byte("small")
	big := make([]byte, DefaultMaxInlineValue+8)
	big[0] = 0xab

	tr.Put([]byte("a"), small)
	tr.Put([]byte("b"), big)

	h, ok := tr.ValueHashAt([]byte("a"))
	require.True(t, ok)
	require.Equal(t, ValueHash(small), h)

	h, ok = tr.ValueHashAt([]byte("b"))
	require.True(t, ok)
	require.Equal(t, ValueHash(big), h)

	_, ok = tr.ValueHashAt([]byte("missing"))
	require.False(t, ok)

	tr.Delete([]byte("b"))
	_, ok = tr.ValueHashAt([]byte("b"))
	require.False(t, ok)
}
