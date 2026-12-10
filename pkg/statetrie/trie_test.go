package statetrie

import (
	"bytes"
	"encoding/hex"
	"testing"

	"golang.org/x/crypto/blake2b"
)

func hashOf(b []byte) Hash { return Hash(blake2b.Sum256(b)) }

func mustHashHex(t *testing.T, s string) Hash {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatalf("decode %q: %v", s, err)
	}
	if len(b) != hashLength {
		t.Fatalf("hash %q has length %d, want %d", s, len(b), hashLength)
	}
	var h Hash
	copy(h[:], b)
	return h
}

// TestKnownSubstrateVectors cross-checks the implementation against
// hard-coded Substrate/Gossamer expected roots. The Gossamer module itself is
// only used as a reference oracle; it is intentionally not a dependency
// (LGPL-3.0 and incompatible pinned dependencies).
func TestKnownSubstrateVectors(t *testing.T) {
	t.Run("empty", func(t *testing.T) {
		want := mustHashHex(t, "03170a2e7597b7b7e3d84c05391d139a62b157e78786d8c082f29dcf4c111314")
		if got := NewV0().Root(); got != want {
			t.Fatalf("root = %x, want %x", got, want)
		}
	})

	t.Run("leaf", func(t *testing.T) {
		// Gossamer Test_Trie_Hash/leaf_root.
		want := mustHashHex(t, "a8137ceeb4adeaac9e5b37e28e7d6478acbab06e9076e467a1d8a2294e4ad9a3")
		tr := NewV0()
		tr.root = &node{
			isLeaf:   true,
			partial:  []byte{1, 2, 3},
			hasValue: true,
			val:      valueRef{inline: []byte{1}},
		}
		if got := tr.Root(); got != want {
			t.Fatalf("root = %x, want %x (encoding %x)", got, want, tr.RootNodeEncoding())
		}
	})

	t.Run("branch_with_value", func(t *testing.T) {
		// Gossamer Test_Trie_Hash/branch_root. padRightChildren puts the
		// single child at index 0.
		want := mustHashHex(t, "aa7e5748b0274d18f51cfd364c4b564af5379dd7cbf58015f00ed3394821e3dd")
		tr := NewV0()
		b := &node{
			partial:  []byte{1, 2, 3},
			hasValue: true,
			val:      valueRef{inline: []byte("branch")},
		}
		b.children[0] = &node{
			isLeaf:   true,
			partial:  []byte{9},
			hasValue: true,
			val:      valueRef{inline: []byte{1}},
		}
		tr.root = b
		if got := tr.Root(); got != want {
			t.Fatalf("root = %x, want %x (encoding %x)", got, want, tr.RootNodeEncoding())
		}
	})

	t.Run("leaf_with_32_byte_inline_value", func(t *testing.T) {
		// Gossamer registerDeletedNodeHash / clean_node_with_hash_Merkle_value.
		want := mustHashHex(t, "98fcd66ba312c29ef193052fd0c14c6e38b158bd5c0235064594cacc1ab5965d")
		v := make([]byte, 32)
		for i := range v {
			v[i] = byte(i + 1)
		}
		tr := NewV0()
		tr.root = &node{
			isLeaf:   true,
			partial:  []byte{1},
			hasValue: true,
			val:      valueRef{inline: v},
		}
		if got := tr.Root(); got != want {
			t.Fatalf("root = %x, want %x (encoding %x)", got, want, tr.RootNodeEncoding())
		}
	})
}

func TestEmptyRoot(t *testing.T) {
	want := hashOf([]byte{0x00})
	if got := New().Root(); got != want {
		t.Fatalf("empty root = %x, want %x", got[:], want[:])
	}
	if got := NewV0().Root(); got != want {
		t.Fatalf("empty root V0 = %x, want %x", got[:], want[:])
	}
	if got := NewRootOnly(DefaultMaxInlineValue).Root(); got != want {
		t.Fatalf("empty root root-only = %x, want %x", got[:], want[:])
	}
	if !bytes.Equal(New().RootNodeEncoding(), []byte{0x00}) {
		t.Fatalf("empty root node encoding = %x", New().RootNodeEncoding())
	}
}

// Official sp-trie test: codec_trie_single_tuple.
func TestCodecSingleTuple(t *testing.T) {
	tr := NewV0()
	tr.Put([]byte{0xaa}, []byte{0xbb})

	want := []byte{0x42, 0xaa, 0x04, 0xbb}
	if got := tr.RootNodeEncoding(); !bytes.Equal(got, want) {
		t.Fatalf("root encoding = %x, want %x", got, want)
	}
	if got, wantRoot := tr.Root(), hashOf(want); got != wantRoot {
		t.Fatalf("root = %x, want %x", got[:], wantRoot[:])
	}
	if v, ok := tr.Get([]byte{0xaa}); !ok || !bytes.Equal(v, []byte{0xbb}) {
		t.Fatalf("Get = %x, %v", v, ok)
	}
}

// Official sp-trie test: codec_trie_two_tuples_disjoint_keys.
func TestCodecTwoTuplesDisjointKeys(t *testing.T) {
	tr := NewV0()
	tr.Put([]byte{0x48, 0x19}, []byte{0xfe})
	tr.Put([]byte{0x13, 0x14}, []byte{0xff})

	want := []byte{
		0x80,       // branch, no value, no partial key
		0x12, 0x00, // bitmap: children 1 and 4
		0x14,             // inline child, compact(5)
		0x43, 0x03, 0x14, // leaf, 3 nibbles [3,1,4]
		0x04, 0xff, // compact(1) + value
		0x14,             // inline child, compact(5)
		0x43, 0x08, 0x19, // leaf, 3 nibbles [8,1,9]
		0x04, 0xfe, // compact(1) + value
	}
	if got := tr.RootNodeEncoding(); !bytes.Equal(got, want) {
		t.Fatalf("root encoding =\n%x\nwant\n%x", got, want)
	}
	if got, wantRoot := tr.Root(), hashOf(want); got != wantRoot {
		t.Fatalf("root = %x, want %x", got[:], wantRoot[:])
	}
}

// Official sp-trie test: extension_and_branch_with_value_is_equivalent.
func TestBranchWithValueAndChildren(t *testing.T) {
	tr := NewV0()
	tr.Put([]byte{0xaa}, []byte{0xa0})
	tr.Put([]byte{0xaa, 0xaa}, []byte{0xaa})
	tr.Put([]byte{0xaa, 0xbb}, []byte{0xab})

	want := []byte{
		0xC2,       // branch with value, 2-nibble partial key
		0xaa,       // partial key
		0x00, 0x0C, // bitmap: children 10 (a) and 11 (b)
		0x04, 0xa0, // compact(1) + value 0xa0
		0x10,                   // inline child, compact(4)
		0x41, 0x0a, 0x04, 0xaa, // leaf [a] -> 0xaa
		0x10,                   // inline child, compact(4)
		0x41, 0x0b, 0x04, 0xab, // leaf [b] -> 0xab
	}
	if got := tr.RootNodeEncoding(); !bytes.Equal(got, want) {
		t.Fatalf("root encoding =\n%x\nwant\n%x", got, want)
	}
}

func TestInsertionOrderIndependent(t *testing.T) {
	pairs := testPairs(200)

	forward := BuildFromPairs(pairs, DefaultMaxInlineValue)

	reverse := NewRootOnly(DefaultMaxInlineValue)
	for i := len(pairs) - 1; i >= 0; i-- {
		reverse.Put(pairs[i].Key, pairs[i].Value)
	}

	// Stride permutation to exercise a different split/collapse order.
	strided := NewRootOnly(DefaultMaxInlineValue)
	const stride = 37
	for i := 0; i < len(pairs); i++ {
		p := pairs[(i*stride)%len(pairs)]
		strided.Put(p.Key, p.Value)
	}

	if forward.Root() != reverse.Root() {
		t.Fatalf("forward %x != reverse %x", forward.Root(), reverse.Root())
	}
	if forward.Root() != strided.Root() {
		t.Fatalf("forward %x != strided %x", forward.Root(), strided.Root())
	}
}

func TestPutGetDeleteRoundTrip(t *testing.T) {
	pairs := testPairs(120)
	tr := New()
	for _, p := range pairs {
		tr.Put(p.Key, p.Value)
	}
	if tr.Len() != len(pairs) {
		t.Fatalf("Len = %d, want %d", tr.Len(), len(pairs))
	}
	for _, p := range pairs {
		got, ok := tr.Get(p.Key)
		if !ok || !bytes.Equal(got, p.Value) {
			t.Fatalf("Get(%x) = %x, %v; want %x", p.Key, got, ok, p.Value)
		}
	}

	// Delete half of the keys.
	for i := 0; i < len(pairs); i += 2 {
		tr.Delete(pairs[i].Key)
	}
	for i, p := range pairs {
		got, ok := tr.Get(p.Key)
		if i%2 == 0 {
			if ok {
				t.Fatalf("Get(%x) after delete = %x, want missing", p.Key, got)
			}
		} else if !ok || !bytes.Equal(got, p.Value) {
			t.Fatalf("Get(%x) after delete = %x, %v; want %x", p.Key, got, ok, p.Value)
		}
	}

	// Delete the rest; the trie must return to the canonical empty root.
	for i := 1; i < len(pairs); i += 2 {
		tr.Delete(pairs[i].Key)
	}
	if tr.Len() != 0 {
		t.Fatalf("Len after delete all = %d", tr.Len())
	}
	if tr.Root() != EmptyRoot {
		t.Fatalf("root after delete all = %x, want empty %x", tr.Root(), EmptyRoot)
	}
}

func TestLargeValueExternalized(t *testing.T) {
	value := bytes.Repeat([]byte{0xbb}, DefaultMaxInlineValue)

	tr := New()
	tr.Put([]byte{0xaa}, value)

	enc := tr.RootNodeEncoding()
	if len(enc) != 1+1+hashLength {
		t.Fatalf("hashed leaf encoding len = %d, want %d", len(enc), 1+1+hashLength)
	}
	if enc[0] != 0x22 { // HashedValueLeaf, 2-nibble partial
		t.Fatalf("header = %#x, want 0x22 (hashed value leaf)", enc[0])
	}
	if enc[1] != 0xaa {
		t.Fatalf("partial = %#x", enc[1])
	}
	wantHash := blake2b.Sum256(value)
	if !bytes.Equal(enc[2:], wantHash[:]) {
		t.Fatalf("value hash = %x, want %x", enc[2:], wantHash)
	}

	// New keeps the out-of-line value so Get can resolve it.
	if got, ok := tr.Get([]byte{0xaa}); !ok || !bytes.Equal(got, value) {
		t.Fatalf("Get externalized = %x, %v", got, ok)
	}

	// Root-only must produce the same root but cannot resolve the value.
	ro := NewRootOnly(DefaultMaxInlineValue)
	ro.Put([]byte{0xaa}, value)
	if ro.Root() != tr.Root() {
		t.Fatalf("root-only root = %x, want %x", ro.Root(), tr.Root())
	}
	if _, ok := ro.Get([]byte{0xaa}); ok {
		t.Fatalf("root-only Get should not resolve externalized value")
	}
}

func TestHashEdgeAtThreshold(t *testing.T) {
	// Exactly 31 bytes must stay inline; 32 bytes must be externalized.
	tr31 := NewRootOnly(DefaultMaxInlineValue)
	tr31.Put([]byte{0xaa}, bytes.Repeat([]byte{0x01}, 31))
	if tr31.RootNodeEncoding()[0]&0xC0 != leafPrefixMask {
		t.Fatalf("31-byte value should use inline leaf header, got %#x", tr31.RootNodeEncoding()[0])
	}

	tr32 := NewRootOnly(DefaultMaxInlineValue)
	tr32.Put([]byte{0xaa}, bytes.Repeat([]byte{0x01}, 32))
	if tr32.RootNodeEncoding()[0]&0xE0 != altHashingLeafPrefixMask {
		t.Fatalf("32-byte value should use hashed leaf header, got %#x", tr32.RootNodeEncoding()[0])
	}
}

func TestExternalizedChildIsReferencedByHash(t *testing.T) {
	// Two keys share a 1-nibble prefix and diverge at the next nibble, so the
	// root is a branch with two leaf children. One leaf is >= 32 bytes and must
	// therefore be referenced by compact(32) || hash, the other inlined.
	tr := NewRootOnly(DefaultMaxInlineValue)
	tr.Put([]byte{0xaa}, bytes.Repeat([]byte{0x11}, 32))
	tr.Put([]byte{0xab}, []byte{0x22})

	enc := tr.RootNodeEncoding()
	// Header 0x81 (branch, no value, 1-nibble partial), partial 0x0a, bitmap.
	if enc[0] != 0x81 || enc[1] != 0x0a {
		t.Fatalf("root header/partial = %#x/%#x, want 0x81/0x0a", enc[0], enc[1])
	}
	if enc[2] != 0x00 || enc[3] != 0x0C {
		t.Fatalf("bitmap = %#x/%#x, want 0x00/0x0c", enc[2], enc[3])
	}
	// First child (nibble a) is hashed: compact(32) = 0x80.
	if enc[4] != 0x80 {
		t.Fatalf("first child ref = %#x, want 0x80 (hash ref)", enc[4])
	}
}

func TestEntriesSorted(t *testing.T) {
	pairs := testPairs(40)
	tr := BuildFromPairs(pairs, DefaultMaxInlineValue)
	entries := tr.Entries()
	if len(entries) != len(pairs) {
		t.Fatalf("entries = %d, want %d", len(entries), len(pairs))
	}
	for i := 1; i < len(entries); i++ {
		if bytes.Compare(entries[i-1].Key, entries[i].Key) >= 0 {
			t.Fatalf("entries not sorted at %d: %x >= %x", i, entries[i-1].Key, entries[i].Key)
		}
	}
}

func TestValueUpdateChangesRoot(t *testing.T) {
	tr := NewV0()
	tr.Put([]byte{0x01}, []byte{0xaa})
	r1 := tr.Root()
	tr.Put([]byte{0x01}, []byte{0xbb})
	r2 := tr.Root()
	if r1 == r2 {
		t.Fatalf("root did not change after value update: %x", r1)
	}
	if got, ok := tr.Get([]byte{0x01}); !ok || !bytes.Equal(got, []byte{0xbb}) {
		t.Fatalf("Get after update = %x, %v", got, ok)
	}
}

func TestNibbleHelpers(t *testing.T) {
	key := []byte{0x12, 0xab}
	if got := keyToNibbles(key); !bytes.Equal(got, []byte{1, 2, 0xa, 0xb}) {
		t.Fatalf("keyToNibbles = %v", got)
	}
	if got := nibblesToKey(keyToNibbles(key)); !bytes.Equal(got, key) {
		t.Fatalf("round trip = %x", got)
	}
	if got := packPartial([]byte{1, 2, 3}); !bytes.Equal(got, []byte{0x01, 0x23}) {
		t.Fatalf("packPartial odd = %x", got)
	}
	if got := packPartial([]byte{1, 2, 3, 4}); !bytes.Equal(got, []byte{0x12, 0x34}) {
		t.Fatalf("packPartial even = %x", got)
	}
}

// TestRootCacheMatchesRebuild verifies the incremental hash cache stays correct
// across arbitrary puts/deletes: after every mutation the cached root must equal
// a trie rebuilt from the current entries.
func TestRootCacheMatchesRebuild(t *testing.T) {
	pairs := testPairs(200)
	tr := NewV0()
	for _, p := range pairs {
		tr.Put(p.Key, p.Value)
	}

	check := func(step int) {
		t.Helper()
		entries := tr.Entries()
		pairs := make([]Pair, len(entries))
		for i, e := range entries {
			pairs[i] = Pair{Key: e.Key, Value: e.Value}
		}
		fresh := BuildFromPairs(pairs, 0)
		if got, want := tr.Root(), fresh.Root(); got != want {
			t.Fatalf("step %d: cached root %x != rebuilt %x", step, got, want)
		}
	}
	check(-1)

	for i := 0; i < 300; i++ {
		p := pairs[(i*37)%len(pairs)]
		switch i % 3 {
		case 0:
			tr.Put(p.Key, []byte{byte(i), byte(i + 1), byte(i + 2)})
		case 1:
			tr.Delete(p.Key)
		case 2:
			tr.Put([]byte{byte(i), 0xff}, bytes.Repeat([]byte{byte(i)}, 1+(i%40)))
		}
		check(i)
	}
}

// testPairs produces a deterministic set of keys and values, including values
// both below and above the externalization threshold.
func testPairs(n int) []Pair {
	pairs := make([]Pair, 0, n)
	for i := 0; i < n; i++ {
		key := []byte{byte(i), byte(i >> 8), byte(i * 7)}
		val := bytes.Repeat([]byte{byte(i + 1)}, 1+(i%40))
		pairs = append(pairs, Pair{Key: key, Value: val})
	}
	return pairs
}
