package teechain

import (
	"bytes"
	"testing"

	"github.com/computeflux/tee-provider/pkg/statetrie"
	dbstore "github.com/computeflux/tee-provider/pkg/storage"
	"github.com/stretchr/testify/require"
)

func TestBootstrapTrieStoreAndLoad(t *testing.T) {
	setupTestDB(t)

	big := bytes.Repeat([]byte{0xab}, 40)
	localBig := bytes.Repeat([]byte{0x77}, 40)
	setConsensusKey(t, "_contract_gateway", "credits_aa", big)
	setConsensusKey(t, GLOABL_STATE, "epoch", []byte("1"))
	require.NoError(t, dbstore.SECRET_DB.SetKey("web3auth", "sig:big", localBig))

	txn := dbstore.SECRET_DB.NewTransaction()
	defer txn.Rollback()

	tr, values, err := buildConsensusTrieFromWithValues(txn)
	require.NoError(t, err)
	require.NoError(t, bootstrapTrieStore(txn, tr, values))

	root := tr.Root()
	require.True(t, trieRootExists(txn, root))
	require.False(t, trieRootExists(txn, statetrie.Hash{0x01}))

	loaded, err := loadTrieFromStore(txn, root)
	require.NoError(t, err)
	require.Equal(t, root, loaded.Root())

	store := txnTrieStore{txn}
	v, err := store.GetValue(statetrie.ValueHash(big))
	require.NoError(t, err)
	require.Equal(t, big, v)

	// Node-local values are not part of the consensus trie and must not be
	// persisted as trie values.
	_, err = store.GetValue(statetrie.ValueHash(localBig))
	require.ErrorIs(t, err, statetrie.ErrNodeNotFound)

	// Internal keys never enter the consensus state root.
	require.False(t, isConsensusStateKey([]byte(dbstore.TrieInternalPrefix+"node_abc")))
}

func TestPersistTrieChanges(t *testing.T) {
	setupTestDB(t)

	setConsensusKey(t, "_contract_gateway", "credits_aa", []byte("100"))
	setConsensusKey(t, GLOABL_STATE, "epoch", []byte("1"))

	// Bootstrap the node store from the committed state.
	bootTxn := dbstore.SECRET_DB.NewTransaction()
	bootTrie, values, err := buildConsensusTrieFromWithValues(bootTxn)
	require.NoError(t, err)
	require.NoError(t, bootstrapTrieStore(bootTxn, bootTrie, values))
	root0 := bootTrie.Root()
	require.NoError(t, bootTxn.Commit())

	// Simulate a restart: load the trie from the persisted root.
	loadTxn := dbstore.SECRET_DB.NewTransaction()
	tr, err := loadTrieFromStore(loadTxn, root0)
	require.NoError(t, err)
	require.NoError(t, loadTxn.Rollback())
	require.Equal(t, root0, tr.Root())

	// Apply one block's changes and persist only the changed nodes.
	blockTxn := dbstore.SECRET_DB.NewTrackedTransaction()
	defer blockTxn.Rollback()

	big := bytes.Repeat([]byte{0xcd}, 48)
	require.NoError(t, blockTxn.Set([]byte("_contract_gateway_credits_bb"), big))
	require.NoError(t, blockTxn.Delete([]byte("_contract___g_epoch")))
	require.NoError(t, blockTxn.Set([]byte("web3auth_sig:x"), []byte("local")))

	tr.BeginChangeTracking()
	applyBlockWrites(tr, blockTxn)
	root1 := tr.Root()
	nodes, vals, err := persistTrieChanges(blockTxn, tr)
	tr.EndChangeTracking()
	require.NoError(t, err)
	require.Positive(t, nodes)
	require.Equal(t, 1, vals, "only the consensus key with a 48-byte value is persisted")
	require.NotEqual(t, root0, root1)

	// Internal writes must not be captured as consensus writes.
	for _, op := range blockTxn.Writes() {
		require.False(t, bytes.HasPrefix(op.Key, []byte(dbstore.TrieInternalPrefix)),
			"internal key leaked into Writes(): %q", op.Key)
	}

	// The pending block view must already be loadable.
	reloaded, err := loadTrieFromStore(blockTxn, root1)
	require.NoError(t, err)
	require.Equal(t, root1, reloaded.Root())

	v, err := txnTrieStore{blockTxn}.GetValue(statetrie.ValueHash(big))
	require.NoError(t, err)
	require.Equal(t, big, v)

	require.NoError(t, blockTxn.Commit())

	// A fresh transaction sees the committed nodes.
	verifyTxn := dbstore.SECRET_DB.NewTransaction()
	defer verifyTxn.Rollback()
	final, err := loadTrieFromStore(verifyTxn, root1)
	require.NoError(t, err)
	require.Equal(t, root1, final.Root())
}

// TestLoadedTrieKeyTransform is a regression test for a state-root divergence: a
// node restarted mid-chain loads its trie from the persisted node store, while
// peers keep the trie built in memory. If the loaded trie lacks the consensus key
// transform (`_contract_` prefix stripped), applying the same block writes
// inserts them under raw keys and the restarted node commits a different
// AppHash, wedging consensus at the next height.
func TestLoadedTrieKeyTransform(t *testing.T) {
	setupTestDB(t)

	setConsensusKey(t, "_contract_gateway", "credits_aa", []byte("100"))
	setConsensusKey(t, GLOABL_STATE, "epoch", []byte("1"))

	bootTxn := dbstore.SECRET_DB.NewTransaction()
	bootTrie, values, err := buildConsensusTrieFromWithValues(bootTxn)
	require.NoError(t, err)
	require.NoError(t, bootstrapTrieStore(bootTxn, bootTrie, values))
	root0 := bootTrie.Root()
	require.NoError(t, bootTxn.Commit())

	// The in-memory trie kept by a node that never restarted.
	fresh, err := buildConsensusTrie()
	require.NoError(t, err)
	require.Equal(t, root0, fresh.Root())

	// The trie a restarted node loads from disk.
	loadTxn := dbstore.SECRET_DB.NewTransaction()
	defer loadTxn.Rollback()
	loaded, err := loadTrieFromStore(loadTxn, root0)
	require.NoError(t, err)
	require.Equal(t, root0, loaded.Root())

	// One block's write set, applied to both.
	status := []byte("1796278573")
	blockTxn := dbstore.SECRET_DB.NewTrackedTransaction()
	defer blockTxn.Rollback()
	require.NoError(t, blockTxn.SetKey(GLOABL_STATE, "epoch_status", status))

	fresh.BeginChangeTracking()
	applyBlockWrites(fresh, blockTxn)
	freshRoot := fresh.Root()
	fresh.EndChangeTracking()

	loaded.BeginChangeTracking()
	applyBlockWrites(loaded, blockTxn)
	loadedRoot := loaded.Root()
	loaded.EndChangeTracking()

	require.Equal(t, freshRoot, loadedRoot,
		"loaded trie must apply block writes in the same key space as the in-memory trie")

	// Raw DB keys must resolve through the installed transform.
	got, ok := loaded.Get([]byte("_contract___g_epoch_status"))
	require.True(t, ok)
	require.Equal(t, status, got)
}
