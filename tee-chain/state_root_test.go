package teechain

import (
	"testing"

	dbstore "github.com/computeflux/tee-provider/pkg/storage"
	"github.com/stretchr/testify/require"
)

func TestConsensusStateKeyScope(t *testing.T) {
	allowed := [][]byte{
		[]byte("_contract_gov_public_join"),
		[]byte("_contract_auth_config"),
		[]byte("_contract_gateway_credits_aa"),
		[]byte("_contract_batch_hubcall_next_id"),
		[]byte("_contract_c2c_fx_config"),
		[]byte("_contract___inited_gateway"),
		[]byte("_contract___g_epoch"),
		[]byte("_contract___g_epoch_status"),
		[]byte("_contract___g_dkg_pub_key"),
		[]byte("_contract___g_dkg_pub_commits"),
		[]byte("_contract___g_validator0"),
		[]byte("_contract___g_tx_sync_transaction_1"),
		[]byte("_contract___nonce:0:abcd"),
		[]byte("_contract___relay_nonce_1"),
	}
	for _, key := range allowed {
		require.True(t, isConsensusStateKey(key), "expected %s to be consensus state", key)
	}

	denied := [][]byte{
		[]byte("G_partial_sig_1_1_node"),
		[]byte("G_tx_index_1_1_call"),
		[]byte("G_tx_err_pool_1_2"),
		[]byte("web3auth_sig:abc"),
		[]byte("_appstate"),
		// Trie persistence keys.
		[]byte("_trie_v1_node_abc"),
		[]byte("_trie_v1_val_abc"),
		// Legacy unprefixed delete patterns must not sneak in.
		[]byte("partial_sig_1_1_node"),
		[]byte("tx_index_1_1_call"),
	}
	for _, key := range denied {
		require.False(t, isConsensusStateKey(key), "expected %s to be node-local", key)
	}
}

func TestConsensusStateTrieScope(t *testing.T) {
	setupTestDB(t)

	// Consensus state.
	setConsensusKey(t, "_contract_gateway", "credits_aa", []byte("100"))
	nonceTxn := dbstore.SECRET_DB.NewTransaction()
	require.NoError(t, TxnSetCallerNonce(nonceTxn, []byte{0xab, 0xcd}, 0, 1))
	require.NoError(t, nonceTxn.Commit())
	setConsensusKey(t, GLOABL_STATE, "epoch", []byte("7"))
	setConsensusKey(t, GLOABL_STATE, "validator0", []byte("v"))
	setConsensusKey(t, "_contract___relay", "nonce_1", []byte("3"))

	// Node-local state.
	require.NoError(t, dbstore.SECRET_DB.SetKey("web3auth", "sig:abc", []byte("x")))
	require.NoError(t, dbstore.SECRET_DB.SetKey("G", PartialSigPrefix+"1_1_node", []byte("sig")))
	require.NoError(t, dbstore.SECRET_DB.SetKey("G", TxIndexPrefix+"1_1_call", []byte("call")))
	require.NoError(t, dbstore.SECRET_DB.SetKey("", "appstate", []byte("state")))

	tr, err := buildConsensusTrie()
	require.NoError(t, err)

	for _, key := range []string{
		"_contract_gateway_credits_aa",
		"_contract___nonce:0:abcd",
		"_contract___g_epoch",
		"_contract___g_validator0",
		"_contract___relay_nonce_1",
	} {
		// Probe with the raw DB key: the trie's key transform strips the scope
		// prefix internally (see trieKeyTransform).
		_, ok := tr.Get([]byte(key))
		require.True(t, ok, "expected %s in trie", key)
	}

	// Node-local keys are not in the consensus scope at all; the scoped trie
	// rejects them outright (fail-fast on a scope/allowlist mismatch), so
	// membership is checked via the scope predicate rather than Trie.Get.
	for _, key := range []string{
		"web3auth_sig:abc",
		"G_partial_sig_1_1_node",
		"G_tx_index_1_1_call",
		"_appstate",
	} {
		require.False(t, isConsensusStateKey([]byte(key)), "did not expect %s in trie", key)
	}

	before := tr.Root()

	// A non-consensus write must not change the consensus root.
	txn := dbstore.SECRET_DB.NewTrackedTransaction()
	require.NoError(t, txn.Set([]byte("web3auth_sig:def"), []byte("y")))
	applyBlockWrites(tr, txn)
	require.Equal(t, before, tr.Root())
	require.NoError(t, txn.Rollback())

	// A consensus write must change the root and be visible.
	txn = dbstore.SECRET_DB.NewTrackedTransaction()
	require.NoError(t, txn.Set([]byte("_contract_gateway_credits_aa"), []byte("200")))
	applyBlockWrites(tr, txn)

	require.NotEqual(t, before, tr.Root())
	value, ok := tr.Get([]byte("_contract_gateway_credits_aa"))
	require.True(t, ok)
	require.Equal(t, []byte("200"), value)

	require.NoError(t, txn.Rollback())
}

// The incremental root after applying a block's tracked writes must equal the
// root obtained by rebuilding from the committed database. This catches any
// mismatch between the consensus-key allowlist used at startup and the
// per-block delta filter.
func TestStateRootMatchesRebuildAfterCommit(t *testing.T) {
	setupTestDB(t)

	setConsensusKey(t, "_contract_gateway", "credits_aa", []byte("100"))
	setConsensusKey(t, "_contract_gateway", "credits_bb", []byte("1"))
	setConsensusKey(t, GLOABL_STATE, "epoch", []byte("7"))
	require.NoError(t, dbstore.SECRET_DB.SetKey("web3auth", "sig:seed", []byte("local")))

	tr, err := buildConsensusTrie()
	require.NoError(t, err)

	txn := dbstore.SECRET_DB.NewTrackedTransaction()
	require.NoError(t, txn.Set([]byte("_contract_gateway_credits_aa"), []byte("200")))
	require.NoError(t, txn.Set([]byte("_contract_gateway_credits_bb"), []byte("300")))
	require.NoError(t, txn.Set([]byte("web3auth_sig:new"), []byte("ignored")))
	require.NoError(t, txn.Delete([]byte("_contract___g_epoch")))

	applyBlockWrites(tr, txn)
	incremental := tr.Root()

	require.NoError(t, txn.Commit())

	rebuilt, err := buildConsensusTrie()
	require.NoError(t, err)
	require.Equal(t, incremental, rebuilt.Root(),
		"incremental root must match a rebuild from the committed database")
}

// TestBlockWritesVerifiedAgainstRebuild checks the block-level flow used by
// FinalizeBlock: apply the whole tracked write set to the incremental trie,
// then require its root to equal a full rebuild from the block view. It also
// checks that tampering with the incremental trie is detected.
func TestBlockWritesVerifiedAgainstRebuild(t *testing.T) {
	setupTestDB(t)

	setConsensusKey(t, "_contract_gateway", "credits_aa", []byte("100"))
	setConsensusKey(t, GLOABL_STATE, "epoch", []byte("1"))

	tr, err := buildConsensusTrie()
	require.NoError(t, err)
	app := &TeeChain{stateTrie: tr}

	before := tr.Root()

	// A block writes several consensus keys plus one node-local key.
	txn := dbstore.SECRET_DB.NewTrackedTransaction()
	require.NoError(t, txn.Set([]byte("_contract_gateway_credits_aa"), []byte("200")))
	require.NoError(t, txn.Set([]byte("_contract_gateway_credits_bb"), []byte("300")))
	require.NoError(t, txn.Delete([]byte("_contract___g_epoch")))
	require.NoError(t, txn.Set([]byte("web3auth_sig:abc"), []byte("local")))

	applyBlockWrites(tr, txn)
	require.NotEqual(t, before, tr.Root())
	require.NoError(t, app.VerifyStateRoot(txn), "block writes must match a full rebuild")

	// A node-local-only write must not move the root (same block transaction).
	rootBeforeLocal := tr.Root()
	require.NoError(t, txn.Set([]byte("web3auth_sig:def"), []byte("y")))
	applyBlockWrites(tr, txn)
	require.Equal(t, rootBeforeLocal, tr.Root())
	require.NoError(t, app.VerifyStateRoot(txn))

	// Mutating the incremental trie behind the block view must be detected.
	tr.Put([]byte("_contract_gateway_credits_aa"), []byte("999"))
	require.Error(t, app.VerifyStateRoot(txn))

	require.NoError(t, txn.Rollback())
}

func TestAppStateHashUsesStateRoot(t *testing.T) {
	root := make([]byte, 32)
	root[0] = 0xaa

	require.Equal(t, root, AppState{StateRoot: root}.Hash())

	// 无根 = 集成 bug，必须 fail-fast（不再回退到旧链的 8 字节历史哈希）。
	require.Panics(t, func() { AppState{}.Hash() })
}
