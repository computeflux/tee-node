package statetrie

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"
)

// mapStore is an in-memory NodeStore used by decode/load tests.
type mapStore map[Hash][]byte

func (m mapStore) GetNode(h Hash) ([]byte, error) {
	if b, ok := m[h]; ok {
		return b, nil
	}
	return nil, ErrNodeNotFound
}

func (m mapStore) PutNode(h Hash, b []byte) error {
	m[h] = append([]byte(nil), b...)
	return nil
}

func (m mapStore) DeleteNode(h Hash) error {
	delete(m, h)
	return nil
}

func storeFor(t *testing.T, tr *Trie) (mapStore, nodeLoader) {
	t.Helper()
	store := mapStore{}
	for _, e := range tr.Collect() {
		require.NoError(t, store.PutNode(e.Hash, e.Encoding))
	}
	return store, func(h Hash) ([]byte, error) { return store.GetNode(h) }
}

// TestDecodeNodeRoundTrip verifies decodeNode is the exact inverse of
// encodeNode for every node kind.
func TestDecodeNodeRoundTrip(t *testing.T) {
	cases := map[string]*Trie{
		"single tuple": func() *Trie {
			return BuildFromPairs([]Pair{{Key: []byte{0xaa}, Value: []byte{0xbb}}}, DefaultMaxInlineValue)
		}(),
		"two disjoint": func() *Trie {
			return BuildFromPairs([]Pair{
				{Key: []byte{0x48, 0x19}, Value: []byte{0xfe}},
				{Key: []byte{0x13, 0x14}, Value: []byte{0xff}},
			}, DefaultMaxInlineValue)
		}(),
		"branch with value": func() *Trie {
			return BuildFromPairs([]Pair{
				{Key: []byte{0xaa}, Value: []byte{0xa0}},
				{Key: []byte{0xaa, 0xaa}, Value: []byte{0xaa}},
				{Key: []byte{0xaa, 0xbb}, Value: []byte{0xab}},
			}, DefaultMaxInlineValue)
		}(),
		"hashed value and hashed child": func() *Trie {
			return BuildFromPairs([]Pair{
				{Key: []byte{0xaa}, Value: bytes.Repeat([]byte{0x11}, 32)},
				{Key: []byte{0xab}, Value: []byte{0x22}},
			}, DefaultMaxInlineValue)
		}(),
		"larger tree": func() *Trie {
			pairs := testPairs(200)
			return BuildFromPairs(pairs, DefaultMaxInlineValue)
		}(),
	}

	for name, tr := range cases {
		t.Run(name, func(t *testing.T) {
			_, loader := storeFor(t, tr)
			enc := tr.RootNodeEncoding()

			decoded, err := decodeNode(enc, loader)
			require.NoError(t, err)
			require.NotNil(t, decoded)

			// Re-encoding the decoded node must reproduce the exact bytes.
			fresh := &Trie{maxInlineValue: tr.maxInlineValue}
			require.Equal(t, enc, fresh.encodeNode(decoded))

			require.Equal(t, tr.Root(), ValueHash(enc))
		})
	}
}

func TestDecodeNodeRejectsMalformed(t *testing.T) {
	t.Run("truncated value", func(t *testing.T) {
		_, err := decodeNode([]byte{0x42, 0xaa, 0x04}, nil)
		require.ErrorIs(t, err, ErrInvalidNode)
	})

	t.Run("trailing bytes", func(t *testing.T) {
		_, err := decodeNode([]byte{0x42, 0xaa, 0x04, 0xbb, 0x00}, nil)
		require.ErrorIs(t, err, ErrInvalidNode)
	})

	t.Run("non-canonical odd partial", func(t *testing.T) {
		_, err := decodeNode([]byte{0x41, 0x1a, 0x04, 0xbb}, nil)
		require.ErrorIs(t, err, ErrInvalidNode)
	})

	t.Run("hashed child without loader", func(t *testing.T) {
		tr := BuildFromPairs([]Pair{
			{Key: []byte{0xaa}, Value: bytes.Repeat([]byte{0x11}, 32)},
			{Key: []byte{0xab}, Value: []byte{0x22}},
		}, DefaultMaxInlineValue)
		_, err := decodeNode(tr.RootNodeEncoding(), nil)
		require.ErrorIs(t, err, ErrInvalidNode)
	})

	t.Run("child hash mismatch", func(t *testing.T) {
		tr := BuildFromPairs([]Pair{
			{Key: []byte{0xaa}, Value: bytes.Repeat([]byte{0x11}, 32)},
			{Key: []byte{0xab}, Value: []byte{0x22}},
		}, DefaultMaxInlineValue)
		bad := func(Hash) ([]byte, error) { return []byte{0x42, 0xaa, 0x04, 0xbb}, nil }
		_, err := decodeNode(tr.RootNodeEncoding(), bad)
		require.ErrorIs(t, err, ErrInvalidNode)
	})
}

// TestCollectLoadAndChangeTracking covers the persistence round-trip: full
// collect + load, then incremental (changed-only) persistence on top.
func TestCollectLoadAndChangeTracking(t *testing.T) {
	tr := NewRootOnly(DefaultMaxInlineValue)
	for i := 0; i < 64; i++ {
		key := []byte{byte(i), byte(i >> 8)}
		val := bytes.Repeat([]byte{byte(i + 1)}, 8+(i%40))
		tr.Put(key, val)
	}

	root0 := tr.Root()
	store, _ := storeFor(t, tr)

	loaded0, err := LoadTrie(store, root0, DefaultMaxInlineValue)
	require.NoError(t, err)
	require.Equal(t, root0, loaded0.Root())

	// No mutation -> no changed nodes.
	tr.BeginChangeTracking()
	require.Empty(t, tr.ChangedNodes())
	tr.EndChangeTracking()

	// Incremental block: one put (large value) and one delete.
	tr.BeginChangeTracking()
	tr.Put([]byte{0x05, 0x00}, bytes.Repeat([]byte{0xee}, 48))
	tr.Delete([]byte{0x06, 0x00})
	root1 := tr.Root()
	changes := tr.ChangedNodes()
	tr.EndChangeTracking()

	require.NotEmpty(t, changes)
	require.NotEqual(t, root0, root1)
	for _, e := range changes {
		require.NoError(t, store.PutNode(e.Hash, e.Encoding))
	}

	loaded1, err := LoadTrie(store, root1, DefaultMaxInlineValue)
	require.NoError(t, err)
	require.Equal(t, root1, loaded1.Root())
}

func TestLoadTrieMissingRoot(t *testing.T) {
	_, err := LoadTrie(mapStore{}, Hash{0x01}, DefaultMaxInlineValue)
	require.ErrorIs(t, err, ErrNodeNotFound)
}
