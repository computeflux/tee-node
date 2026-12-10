package teechain

import (
	"bytes"
	"fmt"

	"github.com/computeflux/tee-provider/pkg/statetrie"
	dbstore "github.com/computeflux/tee-provider/pkg/storage"
	"github.com/computeflux/tee-provider/pkg/util"
)

// TODO(statetrie): 区块集成已在 tee-chain/consensus.go 中暂时注释；
// 本文件保留供单测与恢复时使用，勿删除。

// Consensus state trie scope.
//
// The application DB mixes consensus state with node-local operational data
// (Web3Auth sessions/caches, gateway caches, partial signatures, tx index,
// tx error pool, sealed secrets, disk pins, ...). Every consensus key lives
// under the single `_contract_` scope prefix; everything else is node-local and
// must never affect the state root.
//
// Layout of the scope:
//
//   - `_contract_<pkg>_*`  contract state (generated namespaces, see
//     tools/contractgen: StoreValue/StoreMapping/StoreList2D/… namespaces are
//     `_contract_<pkg>`, e.g. `_contract_gov_config`).
//   - `_contract___inited_*` contract-init flags (runtime.go).
//   - `_contract___g_*`      epoch / DKG / validator state (GLOABL_STATE) and
//     the hub-sync batch markers (HubSyncStep2/End write block time in the
//     block txn, so they are deterministic consensus state).
//   - `_contract___relay_*`  relay event nonces (replay protection).
//   - `_contract___nonce:*`  caller nonces for contract calls (tx_nonce.go,
//     fmt.Sprintf; written in the FinalizeTx path, identical on every node).
//
// The scope is exactly this one prefix (plus the denied internal prefixes
// below). Node-local caches deliberately keep their own namespaces (WEB3AUTH,
// GATEWAY, secret, disk, …) and node-local G_* bookkeeping (partial sigs, tx
// index, tx error pool) keeps the raw "G" namespace, so a prefix test on
// `_contract_` excludes all of them.
var consensusStatePrefixes = []string{
	dbstore.ConsensusStatePrefix,
}

// consensusStateDeniedPrefixes are keys under a consensus scope prefix that are
// internal bookkeeping and must never be committed by the state root.
var consensusStateDeniedPrefixes = [][]byte{
	// Trie persistence keys (nodes/values/refcounts) are internal.
	[]byte(dbstore.TrieInternalPrefix),
}

// isConsensusStateKey reports whether key belongs to the consensus state root.
func isConsensusStateKey(key []byte) bool {
	for _, p := range consensusStateDeniedPrefixes {
		if bytes.HasPrefix(key, p) {
			return false
		}
	}
	for _, p := range consensusStatePrefixes {
		if bytes.HasPrefix(key, []byte(p)) {
			return true
		}
	}
	return false
}

// trieKeyTransform is the consensus trie's key transform. The scope prefixes are
// part of the DB key layout, not the logical state identity, so they are
// stripped before committing: the trie commits the *prefix-stripped* key space,
// which shortens every root path (cheaper per-block re-encode, compact proofs)
// and keeps a single contract's keys contiguous. Keys outside the consensus
// scope are rejected (nil) so a scope mismatch fails loudly instead of silently
// widening the root.
func trieKeyTransform(key []byte) []byte {
	if !isConsensusStateKey(key) {
		return nil
	}
	for _, p := range consensusStatePrefixes {
		if bytes.HasPrefix(key, []byte(p)) {
			return key[len(p):]
		}
	}
	return key
}

// newConsensusTrie creates an empty consensus trie with the scope key transform
// installed. Every consensus trie (startup rebuild, audit, bootstrap, block
// apply) must come from here so all of them commit the identical key space.
func newConsensusTrie() *statetrie.Trie {
	tr := statetrie.NewRootOnly(statetrie.DefaultMaxInlineValue)
	tr.SetKeyTransform(trieKeyTransform)
	return tr
}

// buildConsensusTrie reconstructs the state trie from the committed consensus
// key/value set. It is called once at startup, and again after InitChain (which
// writes genesis state through its own committed transactions).
func buildConsensusTrie() (*statetrie.Trie, error) {
	if dbstore.SECRET_DB == nil {
		return nil, fmt.Errorf("buildConsensusTrie: SECRET_DB is nil")
	}

	txn := dbstore.SECRET_DB.NewTransaction()
	defer txn.Rollback()
	return buildConsensusTrieFrom(txn)
}

// buildConsensusTrieFrom rebuilds the state trie from txn's view (committed
// state plus any pending writes in a tracked/indexed batch).
func buildConsensusTrieFrom(txn *dbstore.Txn) (*statetrie.Trie, error) {
	tr, _, err := buildConsensusTrieFromWithValues(txn)
	return tr, err
}

// VerifyStateRoot rebuilds the consensus trie from txn's view (committed state
// plus the block's pending writes) and compares it with the in-memory
// incremental trie. Tests and offline consistency checks use it directly; the
// block finalization path only runs the incremental update (no periodic audit).
// A mismatch means the incremental trie drifted from the actual block write
// set.
func (app *TeeChain) VerifyStateRoot(txn *dbstore.Txn) error {
	if app.stateTrie == nil {
		return nil
	}
	ref, err := buildConsensusTrieFrom(txn)
	if err != nil {
		return err
	}
	got, want := app.stateTrie.Root(), ref.Root()
	if got != want {
		return fmt.Errorf("state root mismatch: incremental=%x rebuilt=%x", got[:8], want[:8])
	}
	return nil
}

// applyBlockWrites applies the block transaction's plaintext write set to the
// state trie. Non-consensus keys are ignored.
func applyBlockWrites(tr *statetrie.Trie, txn *dbstore.Txn) {
	for _, op := range txn.Writes() {
		if !isConsensusStateKey(op.Key) {
			continue
		}
		if op.Delete {
			tr.Delete(op.Key)
		} else {
			tr.Put(op.Key, op.Value)
		}
	}
}

// verifyBlockWrites checks that the in-memory trie reflects exactly the block's
// consensus write set. It runs every block right after applyBlockWrites, so a
// bug in write tracking, key transformation or Put/Delete fails the block
// instead of silently committing a wrong state root.
//
// Values are compared by blake2b content hash (ValueHashAt) so externalized
// values work on root-only tries; inline values are additionally compared
// byte-for-byte via Get.
func verifyBlockWrites(tr *statetrie.Trie, txn *dbstore.Txn) error {
	for _, op := range txn.Writes() {
		if !isConsensusStateKey(op.Key) {
			continue
		}
		if op.Delete {
			if _, exists := tr.ValueHashAt(op.Key); exists {
				return fmt.Errorf("state write verify: key %x still present after delete", op.Key)
			}
			continue
		}

		gotHash, exists := tr.ValueHashAt(op.Key)
		if !exists {
			return fmt.Errorf("state write verify: key %x missing after put", op.Key)
		}
		wantHash := statetrie.ValueHash(op.Value)
		if gotHash != wantHash {
			return fmt.Errorf("state write verify: key %x value hash mismatch (trie=%x write=%x)",
				op.Key, gotHash[:8], wantHash[:8])
		}
		// Inline values can be compared exactly; external values are not kept
		// in root-only tries, so Get returns false for them.
		if got, ok := tr.Get(op.Key); ok && !bytes.Equal(got, op.Value) {
			return fmt.Errorf("state write verify: key %x value mismatch", op.Key)
		}
	}
	return nil
}

// restoreStateTrieAfterBlockFailure rebuilds the in-memory trie from committed
// state after a block batch was rolled back, so it matches the DB again.
func (app *TeeChain) restoreStateTrieAfterBlockFailure() {
	if app.stateTrie == nil {
		return
	}
	tr, err := buildConsensusTrie()
	if err != nil {
		util.LogError("FinalizeBlock", "rebuild state trie after failed block", err)
		return
	}
	app.stateTrie = tr
}
