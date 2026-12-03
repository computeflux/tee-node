// Package statetrie implements Substrate's Base-16 Modified Merkle Patricia
// Trie ("state trie") in pure Go.
//
// The node encoding is a direct port of Substrate's sp-trie node codec:
//
//   - base-16 (nibble) radix with path compression in leaf/branch partial keys;
//   - node kinds: leaf, branch without value, branch with value, and the
//     "hashed value" variants used when a value is stored out-of-line;
//   - SCALE compact length prefixes (not RLP);
//   - a 16-bit little-endian bitmap for branch children;
//   - child nodes shorter than 32 bytes are inlined, otherwise referenced by
//     compact(32) || blake2b-256(node);
//   - the root is always blake2b-256(root node encoding); the empty root is
//     blake2b-256([]byte{0x00}).
//
// Two layouts are supported, matching Substrate:
//
//   - LayoutV0 (MaxInlineValue = 0): every value is stored inline in the node.
//   - LayoutV1 (MaxInlineValue = 32, the default): values with
//     len(value) >= 32 are replaced by their 32-byte hash and stored
//     out-of-line (the "hashed value" node variants).
//
// The package intentionally has no dependency on the chain runtime so it can be
// used from tests and from a consensus-critical execution path without import
// cycles.
package statetrie

import (
	"bytes"
	"sort"

	"golang.org/x/crypto/blake2b"
)

// Hash is a blake2b-256 trie hash.
type Hash [hashLength]byte

// EmptyRoot is the canonical root of an empty trie: blake2b-256([0x00]).
var EmptyRoot = Hash(blake2b.Sum256([]byte{emptyTrieNode}))

// valueRef is a value stored in a trie node. When external is true the value is
// stored out-of-line and only its hash is committed in the node encoding.
type valueRef struct {
	external bool
	inline   []byte
	hash     Hash
}

// node is either a leaf (isLeaf) or a branch. Both carry a partial key (in
// nibbles). A branch may additionally carry a value when a key terminates
// exactly at that branch.
type node struct {
	isLeaf   bool
	partial  []byte
	hasValue bool
	val      valueRef
	children [16]*node

	// Cached subtree commitment. insert/remove call invalidate() on every node
	// they touch, so only the changed path is re-encoded on the next Root().
	// inline holds the encoding when it is shorter than hashLength (a parent
	// embeds such children directly); it is nil for larger nodes.
	cacheValid bool
	hash       Hash
	inline     []byte
}

// invalidate drops the cached commitment after a mutation.
func (n *node) invalidate() {
	n.cacheValid = false
	n.hash = Hash{}
	n.inline = nil
}

// Trie is a mutable in-memory Base-16 Modified Merkle Patricia Trie.
//
// It intentionally keeps the trie structure in memory and derives the root on
// demand. For the chain use case the authoritative key/value state remains in
// PebbleDB; the trie is rebuilt once at startup from the consensus namespace and
// then updated with each block's write set.
type Trie struct {
	root           *node
	maxInlineValue int
	// values holds out-of-line values keyed by their hash. It may be nil when
	// only the root is needed (see NewRootOnly), in which case Get cannot
	// resolve externalized values but root computation still works.
	values map[Hash][]byte

	// keyTransform maps a raw (database) key to the trie key. It is applied to
	// every Put/Delete/Get/Entries key, so the root commits the *transformed*
	// key space. The chain installs a scope-aware transform that strips the
	// consensus scope prefix (see tee-chain/state_root.go); nil means identity.
	keyTransform func([]byte) []byte

	// trackChanges, when true, records every node re-encoded after a mutation
	// (plus the root) in changed, so a block can persist only its changed nodes.
	trackChanges bool
	changed      map[Hash][]byte
}

// SetKeyTransform installs a key transform. The trie must be empty; it is meant
// to be called right after construction, before any Put.
func (t *Trie) SetKeyTransform(fn func([]byte) []byte) {
	if t.root != nil || t.Len() != 0 {
		panic("statetrie: SetKeyTransform on a non-empty trie")
	}
	t.keyTransform = fn
}

// transformKey applies the key transform, panicking if the transform rejects the
// key. Callers must keep their allowlist in sync so this never fires in the
// consensus path; the panic is a fail-fast for a scope/transform mismatch.
func (t *Trie) transformKey(key []byte) []byte {
	if t.keyTransform == nil {
		return key
	}
	out := t.keyTransform(key)
	if out == nil {
		panic("statetrie: key transform rejected key")
	}
	// Copy: the transform may return a sub-slice of the caller's buffer (e.g.
	// namespace stripping), and the trie stores partial keys long-term.
	return cloneBytes(out)
}

// New returns a LayoutV1 trie (values >= 32 bytes are stored out-of-line) that
// also keeps externalized values in memory so Get works.
func New() *Trie {
	return &Trie{maxInlineValue: DefaultMaxInlineValue, values: make(map[Hash][]byte)}
}

// NewV0 returns a LayoutV0 trie where every value is inlined.
func NewV0() *Trie {
	return &Trie{maxInlineValue: 0, values: make(map[Hash][]byte)}
}

// NewRootOnly returns a trie that computes roots without retaining out-of-line
// values. Get returns false for externalized values, but Root is unaffected.
func NewRootOnly(maxInlineValue int) *Trie {
	if maxInlineValue < 0 {
		maxInlineValue = 0
	}
	return &Trie{maxInlineValue: maxInlineValue}
}

// Pair is a key/value entry used by BuildFromPairs.
type Pair struct {
	Key   []byte
	Value []byte
}

// BuildFromPairs builds a trie from the given pairs. Pairs are sorted by key so
// construction is deterministic; the resulting root is independent of input
// order anyway because the trie structure is canonical.
func BuildFromPairs(pairs []Pair, maxInlineValue int) *Trie {
	t := NewRootOnly(maxInlineValue)
	sorted := make([]Pair, len(pairs))
	copy(sorted, pairs)
	sort.Slice(sorted, func(i, j int) bool {
		return bytes.Compare(sorted[i].Key, sorted[j].Key) < 0
	})
	for _, p := range sorted {
		t.Put(p.Key, p.Value)
	}
	return t
}

// Put inserts or replaces the value for key.
func (t *Trie) Put(key, value []byte) {
	t.root = insert(t.root, keyToNibbles(t.transformKey(key)), t.makeValueRef(value))
}

// Delete removes key from the trie. Deleting a missing key is a no-op.
func (t *Trie) Delete(key []byte) {
	t.root, _ = remove(t.root, keyToNibbles(t.transformKey(key)))
}

// Get returns the value for key and whether it exists.
func (t *Trie) Get(key []byte) ([]byte, bool) {
	return t.getNode(t.root, keyToNibbles(t.transformKey(key)))
}

// ValueHashAt returns the blake2b-256 content hash of the value stored at key
// and whether the key exists. Unlike Get, it also works for externalized values
// on root-only tries because it does not need the value bytes.
func (t *Trie) ValueHashAt(key []byte) (Hash, bool) {
	v, ok := t.getValueRef(t.root, keyToNibbles(t.transformKey(key)))
	if !ok {
		return Hash{}, false
	}
	if v.external {
		return v.hash, true
	}
	return Hash(blake2b.Sum256(v.inline)), true
}

// Len returns the number of key/value pairs in the trie.
func (t *Trie) Len() int {
	n := 0
	var walk func(*node)
	walk = func(n0 *node) {
		if n0 == nil {
			return
		}
		if n0.isLeaf {
			n++
			return
		}
		if n0.hasValue {
			n++
		}
		for _, c := range n0.children {
			walk(c)
		}
	}
	walk(t.root)
	return n
}

// Reset removes all entries.
func (t *Trie) Reset() {
	t.root = nil
	if t.values != nil {
		t.values = make(map[Hash][]byte)
	}
	if t.changed != nil {
		t.changed = make(map[Hash][]byte)
	}
}

// Root returns the blake2b-256 root of the trie. Node hashes are cached along
// the mutation path, so after a Put/Delete this only re-encodes the nodes that
// changed (O(depth) per change) instead of the whole state.
func (t *Trie) Root() Hash {
	if t.root == nil {
		return EmptyRoot
	}
	t.ensureHash(t.root)
	return t.root.hash
}

// RootNodeEncoding returns the encoded root node. This is primarily useful for
// tests and debugging; the committed root is RootNodeEncoding hashed with
// blake2b-256.
func (t *Trie) RootNodeEncoding() []byte {
	if t.root == nil {
		return []byte{emptyTrieNode}
	}
	if t.root.cacheValid && t.root.inline != nil {
		return cloneBytes(t.root.inline)
	}
	return t.encodeNode(t.root)
}

// ensureHash computes and caches the encoding hash of n, plus its inline
// encoding when it is small enough to be embedded by a parent.
func (t *Trie) ensureHash(n *node) {
	if n.cacheValid {
		return
	}
	enc := t.encodeNode(n)
	n.hash = Hash(blake2b.Sum256(enc))
	n.cacheValid = true
	if len(enc) < hashLength {
		n.inline = enc
	} else {
		n.inline = nil
	}

	// Record persisted nodes only: hashed children (>= 32 bytes) and the root
	// (which is always stored, even if small). Inline non-root nodes are
	// embedded in their parent and must not be written separately.
	if t.trackChanges && t.changed != nil && (len(enc) >= hashLength || n == t.root) {
		t.changed[n.hash] = cloneBytes(enc)
	}
}

// Entry is a decoded key/value pair.
type Entry struct {
	Key   []byte
	Value []byte
	// External is true when the value was stored out-of-line and could not be
	// resolved (the trie was created with NewRootOnly).
	External bool
}

// Entries returns all key/value pairs in lexicographic key order.
func (t *Trie) Entries() []Entry {
	out := make([]Entry, 0)
	var walk func(n *node, prefix []byte)
	walk = func(n *node, prefix []byte) {
		if n == nil {
			return
		}
		full := make([]byte, 0, len(prefix)+len(n.partial))
		full = append(full, prefix...)
		full = append(full, n.partial...)

		if n.isLeaf {
			v, ok := t.resolve(n.val)
			out = append(out, Entry{Key: nibblesToKey(full), Value: v, External: n.val.external && !ok})
			return
		}
		if n.hasValue {
			v, ok := t.resolve(n.val)
			out = append(out, Entry{Key: nibblesToKey(full), Value: v, External: n.val.external && !ok})
		}
		for i, c := range n.children {
			if c == nil {
				continue
			}
			childPrefix := make([]byte, 0, len(full)+1)
			childPrefix = append(childPrefix, full...)
			childPrefix = append(childPrefix, byte(i))
			walk(c, childPrefix)
		}
	}
	walk(t.root, nil)
	return out
}

// ── value handling ───────────────────────────────────────────────────────────

func (t *Trie) makeValueRef(value []byte) valueRef {
	v := cloneBytes(value)
	if t.maxInlineValue > 0 && len(v) >= t.maxInlineValue {
		h := Hash(blake2b.Sum256(v))
		if t.values != nil {
			t.values[h] = v
		}
		return valueRef{external: true, hash: h}
	}
	return valueRef{inline: v}
}

func (t *Trie) resolve(v valueRef) ([]byte, bool) {
	if !v.external {
		return v.inline, true
	}
	if t.values == nil {
		return nil, false
	}
	b, ok := t.values[v.hash]
	return b, ok
}

func (t *Trie) appendValue(dst []byte, v valueRef) []byte {
	if v.external {
		return append(dst, v.hash[:]...)
	}
	dst = encodeCompact(dst, uint64(len(v.inline)))
	return append(dst, v.inline...)
}

// ── traversal ────────────────────────────────────────────────────────────────

func (t *Trie) getNode(n *node, key []byte) ([]byte, bool) {
	v, ok := t.getValueRef(n, key)
	if !ok {
		return nil, false
	}
	return t.resolve(v)
}

// getValueRef returns the value reference stored at key without resolving an
// externalized value. It backs Get and ValueHashAt.
func (t *Trie) getValueRef(n *node, key []byte) (valueRef, bool) {
	if n == nil {
		return valueRef{}, false
	}
	if n.isLeaf {
		if n.hasValue && bytes.Equal(n.partial, key) {
			return n.val, true
		}
		return valueRef{}, false
	}
	if !hasNibblePrefix(key, n.partial) {
		return valueRef{}, false
	}
	if len(key) == len(n.partial) {
		if n.hasValue {
			return n.val, true
		}
		return valueRef{}, false
	}
	return t.getValueRef(n.children[key[len(n.partial)]], key[len(n.partial)+1:])
}

// ── insertion / deletion ─────────────────────────────────────────────────────

func insert(n *node, key []byte, val valueRef) *node {
	if n == nil {
		return &node{isLeaf: true, partial: cloneBytes(key), hasValue: true, val: val}
	}
	n.invalidate()

	common := commonPrefix(n.partial, key)

	if n.isLeaf {
		if common == len(n.partial) && common == len(key) {
			n.val = val
			return n
		}
		if common == len(n.partial) {
			// The existing leaf key is a strict prefix of the new key: the leaf
			// becomes a branch that holds the old value and continues with the
			// remaining new key.
			b := &node{partial: cloneBytes(n.partial), hasValue: true, val: n.val}
			idx := key[common]
			b.children[idx] = &node{
				isLeaf:   true,
				partial:  cloneBytes(key[common+1:]),
				hasValue: true,
				val:      val,
			}
			return b
		}

		// Split the leaf at the common prefix.
		b := &node{partial: cloneBytes(n.partial[:common])}
		oldIdx := n.partial[common]
		n.partial = cloneBytes(n.partial[common+1:])
		b.children[oldIdx] = n

		if common == len(key) {
			b.hasValue = true
			b.val = val
		} else {
			idx := key[common]
			b.children[idx] = &node{
				isLeaf:   true,
				partial:  cloneBytes(key[common+1:]),
				hasValue: true,
				val:      val,
			}
		}
		return b
	}

	// Branch.
	if common == len(n.partial) {
		if common == len(key) {
			n.hasValue = true
			n.val = val
			return n
		}
		idx := key[common]
		n.children[idx] = insert(n.children[idx], key[common+1:], val)
		return normalize(n)
	}

	// Split the branch partial key at the common prefix.
	b := &node{partial: cloneBytes(n.partial[:common])}
	oldIdx := n.partial[common]
	n.partial = cloneBytes(n.partial[common+1:])
	b.children[oldIdx] = n

	if common == len(key) {
		b.hasValue = true
		b.val = val
	} else {
		idx := key[common]
		b.children[idx] = &node{
			isLeaf:   true,
			partial:  cloneBytes(key[common+1:]),
			hasValue: true,
			val:      val,
		}
	}
	return b
}

func remove(n *node, key []byte) (*node, bool) {
	if n == nil {
		return nil, false
	}
	n.invalidate()
	if n.isLeaf {
		if n.hasValue && bytes.Equal(n.partial, key) {
			return nil, true
		}
		return n, false
	}
	if !hasNibblePrefix(key, n.partial) {
		return n, false
	}
	if len(key) == len(n.partial) {
		if !n.hasValue {
			return n, false
		}
		n.hasValue = false
		n.val = valueRef{}
		return normalize(n), true
	}
	idx := key[len(n.partial)]
	child, ok := remove(n.children[idx], key[len(n.partial)+1:])
	if !ok {
		return n, false
	}
	n.children[idx] = child
	return normalize(n), true
}

// normalize restores the canonical trie shape after a mutation:
//
//   - a branch with no children and a value becomes a leaf;
//   - a branch with one child and no value is merged with that child, folding
//     the branch partial + child nibble + child partial into one partial key.
//
// Substrate's trie_db uses the same simplification in its `fix` routine.
func normalize(n *node) *node {
	if n == nil || n.isLeaf {
		return n
	}

	count := 0
	idx := -1
	for i, c := range n.children {
		if c != nil {
			count++
			idx = i
		}
	}

	if count == 0 {
		if n.hasValue {
			return &node{isLeaf: true, partial: n.partial, hasValue: true, val: n.val}
		}
		return nil
	}

	if count == 1 && !n.hasValue {
		child := n.children[idx]
		merged := make([]byte, 0, len(n.partial)+1+len(child.partial))
		merged = append(merged, n.partial...)
		merged = append(merged, byte(idx))
		merged = append(merged, child.partial...)

		if child.isLeaf {
			return &node{isLeaf: true, partial: merged, hasValue: true, val: child.val}
		}
		return &node{
			partial:  merged,
			hasValue: child.hasValue,
			val:      child.val,
			children: child.children,
		}
	}

	return n
}

// ── encoding ─────────────────────────────────────────────────────────────────

func (t *Trie) encodeNode(n *node) []byte {
	if n.isLeaf {
		var dst []byte
		if n.val.external {
			dst = appendSizeAndPrefix(dst, len(n.partial), altHashingLeafPrefixMask, 3)
		} else {
			dst = appendSizeAndPrefix(dst, len(n.partial), leafPrefixMask, 2)
		}
		dst = append(dst, packPartial(n.partial)...)
		return t.appendValue(dst, n.val)
	}

	var dst []byte
	switch {
	case n.hasValue && n.val.external:
		dst = appendSizeAndPrefix(dst, len(n.partial), altHashingBranchWithValueMask, 4)
	case n.hasValue:
		dst = appendSizeAndPrefix(dst, len(n.partial), branchWithValueMask, 2)
	default:
		dst = appendSizeAndPrefix(dst, len(n.partial), branchWithoutValueMask, 2)
	}
	dst = append(dst, packPartial(n.partial)...)

	bitmapPos := len(dst)
	dst = append(dst, 0x00, 0x00) // bitmap placeholder, filled after children

	if n.hasValue {
		dst = t.appendValue(dst, n.val)
	}

	var bitmap uint16
	for i, c := range n.children {
		if c == nil {
			continue
		}
		bitmap |= 1 << uint(i)
		t.ensureHash(c)
		if c.inline != nil {
			dst = encodeCompact(dst, uint64(len(c.inline)))
			dst = append(dst, c.inline...)
		} else {
			dst = encodeCompact(dst, hashLength)
			dst = append(dst, c.hash[:]...)
		}
	}
	dst[bitmapPos] = byte(bitmap)
	dst[bitmapPos+1] = byte(bitmap >> 8)
	return dst
}

// ── helpers ──────────────────────────────────────────────────────────────────

func cloneBytes(b []byte) []byte {
	if b == nil {
		return nil
	}
	out := make([]byte, len(b))
	copy(out, b)
	return out
}
