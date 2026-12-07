package teechain

// Persistent trie node storage.
//
// Layout (all under the internal prefix, never part of the consensus state
// root):
//
//	_trie_v1_node_<32B hash> -> node encoding (sealed at rest)
//	_trie_v1_val_<32B hash>  -> externalized value (sealed at rest)
//	_trie_v1_meta_<name>     -> metadata (format version)
//
// Node hashes are always computed over the plaintext encoding; the DB layer
// only adds sealing. Writes go through the block transaction, so state writes,
// trie nodes and AppState commit atomically.

import (
	"bytes"
	"fmt"

	"github.com/computeflux/tee-provider/pkg/statetrie"
	dbstore "github.com/computeflux/tee-provider/pkg/storage"
)

const (
	trieNodePrefix  = dbstore.TrieInternalPrefix + "node_"
	trieValuePrefix = dbstore.TrieInternalPrefix + "val_"
	trieMetaPrefix  = dbstore.TrieInternalPrefix + "meta_"

	trieFormatVersion = byte(1)
)

func trieStoreKey(prefix string, h statetrie.Hash) []byte {
	k := make([]byte, len(prefix)+len(h))
	copy(k, prefix)
	copy(k[len(prefix):], h[:])
	return k
}

// txnTrieStore adapts the block transaction to statetrie.NodeStore. Internal
// writes are sealed but not tracked, so they never enter the consensus trie.
type txnTrieStore struct {
	txn *dbstore.Txn
}

func (s txnTrieStore) GetNode(h statetrie.Hash) ([]byte, error) {
	b, err := s.txn.GetInternal(trieStoreKey(trieNodePrefix, h))
	if err != nil {
		return nil, err
	}
	if b == nil {
		return nil, statetrie.ErrNodeNotFound
	}
	return b, nil
}

func (s txnTrieStore) PutNode(h statetrie.Hash, enc []byte) error {
	return s.txn.SetInternal(trieStoreKey(trieNodePrefix, h), enc)
}

func (s txnTrieStore) DeleteNode(h statetrie.Hash) error {
	return s.txn.DeleteInternal(trieStoreKey(trieNodePrefix, h))
}

func (s txnTrieStore) GetValue(h statetrie.Hash) ([]byte, error) {
	b, err := s.txn.GetInternal(trieStoreKey(trieValuePrefix, h))
	if err != nil {
		return nil, err
	}
	if b == nil {
		return nil, statetrie.ErrNodeNotFound
	}
	return b, nil
}

func (s txnTrieStore) PutValue(h statetrie.Hash, value []byte) error {
	return s.txn.SetInternal(trieStoreKey(trieValuePrefix, h), value)
}

func (s txnTrieStore) DeleteValue(h statetrie.Hash) error {
	return s.txn.DeleteInternal(trieStoreKey(trieValuePrefix, h))
}

// stateRootHash converts a persisted AppState.StateRoot into a trie hash.
func stateRootHash(b []byte) (statetrie.Hash, bool) {
	var h statetrie.Hash
	if len(b) != len(h) {
		return h, false
	}
	copy(h[:], b)
	return h, true
}

// trieRootExists reports whether the root node is already persisted.
func trieRootExists(txn *dbstore.Txn, root statetrie.Hash) bool {
	b, err := txn.GetInternal(trieStoreKey(trieNodePrefix, root))
	return err == nil && len(b) > 0
}

// buildConsensusTrieFromWithValues rebuilds the consensus trie and also returns
// the externalized values (len >= 32) keyed by content hash, so a bootstrap can
// persist them without a second scan.
func buildConsensusTrieFromWithValues(txn *dbstore.Txn) (*statetrie.Trie, map[statetrie.Hash][]byte, error) {
	tr := newConsensusTrie()
	values := make(map[statetrie.Hash][]byte)

	seen := make(map[string]struct{})
	for _, p := range consensusStatePrefixes {
		keys, vals, err := txn.ListByPrefix([]byte(p))
		if err != nil {
			return nil, nil, err
		}
		for i, key := range keys {
			if !isConsensusStateKey(key) {
				continue
			}
			ks := string(key)
			if _, ok := seen[ks]; ok {
				continue // 前缀不重叠；保留去重作为防御
			}
			seen[ks] = struct{}{}
			tr.Put(key, vals[i])
			if len(vals[i]) >= statetrie.DefaultMaxInlineValue {
				values[statetrie.ValueHash(vals[i])] = append([]byte(nil), vals[i]...)
			}
		}
	}
	return tr, values, nil
}

// bootstrapTrieStore writes every node and external value of tr into txn. It is
// used on first start, after InitChain, or when the node store is missing or
// corrupt and the state was rebuilt from contract storage.
func bootstrapTrieStore(txn *dbstore.Txn, tr *statetrie.Trie, values map[statetrie.Hash][]byte) error {
	store := txnTrieStore{txn}

	for _, n := range tr.Collect() {
		if err := store.PutNode(n.Hash, n.Encoding); err != nil {
			return fmt.Errorf("bootstrap node %x: %w", n.Hash[:8], err)
		}
	}
	for h, v := range values {
		if err := store.PutValue(h, v); err != nil {
			return fmt.Errorf("bootstrap value %x: %w", h[:8], err)
		}
	}
	if err := txn.SetInternal([]byte(trieMetaPrefix+"version"), []byte{trieFormatVersion}); err != nil {
		return fmt.Errorf("bootstrap meta: %w", err)
	}
	return nil
}

// persistTrieChanges writes the nodes re-encoded by the block's changeset plus
// the externalized values it introduced. It must be called with change tracking
// enabled and before the trie's root is consumed by FinalizeBlock.
func persistTrieChanges(txn *dbstore.Txn, tr *statetrie.Trie) (nodes, values int, err error) {
	store := txnTrieStore{txn}

	for _, n := range tr.ChangedNodes() {
		if err := store.PutNode(n.Hash, n.Encoding); err != nil {
			return nodes, values, fmt.Errorf("persist node %x: %w", n.Hash[:8], err)
		}
		nodes++
	}

	seen := make(map[statetrie.Hash]struct{})
	for _, op := range txn.Writes() {
		if op.Delete || !isConsensusStateKey(op.Key) {
			continue
		}
		if len(op.Value) < statetrie.DefaultMaxInlineValue {
			continue
		}
		h := statetrie.ValueHash(op.Value)
		if _, ok := seen[h]; ok {
			continue
		}
		seen[h] = struct{}{}
		if err := store.PutValue(h, op.Value); err != nil {
			return nodes, values, fmt.Errorf("persist value %x: %w", h[:8], err)
		}
		values++
	}
	return nodes, values, nil
}

// verifyPersistedTrie checks that the block transaction contains the exact
// encoding of every node changed by this block, the root node, and every
// externalized value written by this block. It runs every block immediately
// after persistTrieChanges (and before EndChangeTracking), so a persistence bug
// fails the block instead of leaving a trie that cannot be loaded at the
// committed root.
//
// Together with verifyBlockWrites and the verified startup load/rebuild, this
// gives an inductive guarantee: the base state is checked at startup, and every
// block's transition and persistence are checked before the block commits.
// Cross-node consistency is enforced by CometBFT through the AppHash; bugs in
// statetrie itself are covered by its test vectors and are shared by any
// in-process re-computation.
func verifyPersistedTrie(txn *dbstore.Txn, tr *statetrie.Trie, root statetrie.Hash) error {
	for _, n := range tr.ChangedNodes() {
		got, err := txn.GetInternal(trieStoreKey(trieNodePrefix, n.Hash))
		if err != nil {
			return fmt.Errorf("persist verify: node %x: %w", n.Hash[:8], err)
		}
		if !bytes.Equal(got, n.Encoding) {
			return fmt.Errorf("persist verify: node %x encoding mismatch", n.Hash[:8])
		}
	}

	if root != statetrie.EmptyRoot {
		got, err := txn.GetInternal(trieStoreKey(trieNodePrefix, root))
		if err != nil {
			return fmt.Errorf("persist verify: root %x: %w", root[:8], err)
		}
		if !bytes.Equal(got, tr.RootNodeEncoding()) {
			return fmt.Errorf("persist verify: root %x encoding mismatch", root[:8])
		}
	}

	seen := make(map[statetrie.Hash]struct{})
	for _, op := range txn.Writes() {
		if op.Delete || !isConsensusStateKey(op.Key) || len(op.Value) < statetrie.DefaultMaxInlineValue {
			continue
		}
		h := statetrie.ValueHash(op.Value)
		if _, ok := seen[h]; ok {
			continue
		}
		seen[h] = struct{}{}
		got, err := txn.GetInternal(trieStoreKey(trieValuePrefix, h))
		if err != nil {
			return fmt.Errorf("persist verify: value %x: %w", h[:8], err)
		}
		if !bytes.Equal(got, op.Value) {
			return fmt.Errorf("persist verify: value %x content mismatch", h[:8])
		}
	}
	return nil
}

// loadTrieFromStore loads the trie rooted at root from the block view. The
// consensus key transform is installed on the loaded trie: persisted nodes are
// already in the transformed key space, but subsequent block writes arrive as
// raw `_contract_` keys and must be transformed identically to the in-memory
// build path. Without it, a restarted node diverges from peers on the first
// block it applies after loading.
func loadTrieFromStore(txn *dbstore.Txn, root statetrie.Hash) (*statetrie.Trie, error) {
	return statetrie.LoadTrieWithTransform(txnTrieStore{txn}, root, statetrie.DefaultMaxInlineValue, trieKeyTransform)
}
