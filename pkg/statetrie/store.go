package statetrie

import (
	"bytes"
	"fmt"
	"sort"

	"golang.org/x/crypto/blake2b"
)

// NodeStore is the persistence backend for trie nodes. Nodes are addressed by
// their blake2b-256 encoding hash; implementations must reject missing nodes
// with ErrNodeNotFound.
type NodeStore interface {
	GetNode(Hash) ([]byte, error)
	PutNode(Hash, []byte) error
	DeleteNode(Hash) error
}

// NodeEntry is one trie node to persist.
type NodeEntry struct {
	Hash     Hash
	Encoding []byte
}

// ValueHash returns the content hash used for hashed-value nodes and the value
// store.
func ValueHash(value []byte) Hash {
	return Hash(blake2b.Sum256(value))
}

// LoadTrie reconstructs a trie from its root hash and a node store. Children
// referenced by hash are resolved through the store; inline children are
// decoded from the parent. Externalized values are not loaded (the trie keeps
// only their hashes); use a ValueStore to fetch them for proofs.
func LoadTrie(store NodeStore, root Hash, maxInlineValue int) (*Trie, error) {
	return LoadTrieWithTransform(store, root, maxInlineValue, nil)
}

// LoadTrieWithTransform is LoadTrie plus a key transform installed on the
// returned trie. Persisted keys are already stored in the transformed key
// space, so the transform only affects subsequent Put/Delete/Get calls made
// with raw (untransformed) keys.
//
// Callers that use a scoped key transform (see tee-chain/state_root.go) must
// pass it here: otherwise block writes after a restart are inserted under the
// raw keys while the loaded state uses transformed keys, and the node computes
// a different state root than peers that never restarted.
func LoadTrieWithTransform(store NodeStore, root Hash, maxInlineValue int, keyTransform func([]byte) []byte) (*Trie, error) {
	if root == EmptyRoot {
		t := NewRootOnly(maxInlineValue)
		t.keyTransform = keyTransform
		return t, nil
	}

	load := func(h Hash) ([]byte, error) {
		return store.GetNode(h)
	}

	enc, err := load(root)
	if err != nil {
		return nil, fmt.Errorf("statetrie: load root %x: %w", root[:8], err)
	}
	if Hash(blake2b.Sum256(enc)) != root {
		return nil, fmt.Errorf("%w: root hash mismatch", ErrInvalidNode)
	}
	n, err := decodeNode(enc, load)
	if err != nil {
		return nil, err
	}
	if n == nil {
		return nil, fmt.Errorf("%w: empty root node", ErrInvalidNode)
	}

	t := &Trie{root: n, maxInlineValue: maxInlineValue, keyTransform: keyTransform}
	// Populate the hash cache once so the first block only re-encodes its
	// changed path instead of the whole loaded tree.
	t.ensureHash(t.root)
	return t, nil
}

// Collect returns every node that must be persisted for this trie: the root
// (always) and every non-root node referenced by hash (encoding >= 32 bytes).
// Non-root nodes whose encoding is smaller are inlined by their parent and are
// intentionally not returned.
func (t *Trie) Collect() []NodeEntry {
	if t.root == nil {
		return nil
	}

	out := make([]NodeEntry, 0, t.Len())
	var walk func(n *node)
	walk = func(n *node) {
		if n == nil {
			return
		}
		t.ensureHash(n)
		enc := t.encodeNode(n)
		if n == t.root || len(enc) >= hashLength {
			out = append(out, NodeEntry{Hash: n.hash, Encoding: enc})
		}
		if n.isLeaf {
			return
		}
		for _, c := range n.children {
			walk(c)
		}
	}
	walk(t.root)

	sort.Slice(out, func(i, j int) bool {
		return bytes.Compare(out[i].Hash[:], out[j].Hash[:]) < 0
	})
	return out
}

// BeginChangeTracking starts recording nodes re-encoded by subsequent
// mutations. Call it before applying a block's writes; call EndChangeTracking
// when done.
func (t *Trie) BeginChangeTracking() {
	t.trackChanges = true
	t.changed = make(map[Hash][]byte)
}

// EndChangeTracking stops recording and drops the collected nodes.
func (t *Trie) EndChangeTracking() {
	t.trackChanges = false
	t.changed = nil
}

// ChangedNodes returns the nodes re-encoded since BeginChangeTracking. Only
// hashed nodes and the root are returned (inline nodes are embedded in their
// parent). The result is sorted by hash for determinism.
func (t *Trie) ChangedNodes() []NodeEntry {
	if len(t.changed) == 0 {
		return nil
	}
	out := make([]NodeEntry, 0, len(t.changed))
	for h, enc := range t.changed {
		out = append(out, NodeEntry{Hash: h, Encoding: cloneBytes(enc)})
	}
	sort.Slice(out, func(i, j int) bool {
		return bytes.Compare(out[i].Hash[:], out[j].Hash[:]) < 0
	})
	return out
}
