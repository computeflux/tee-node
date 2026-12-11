package main

import (
	"testing"

	"github.com/cockroachdb/pebble"
	"github.com/stretchr/testify/require"
)

// seedKeys covers every wipe target plus near-miss keys that must survive:
// "_appstate_v2" is NOT the exact AppStateKey, and node-local namespaces
// (DKG / random_shares / web3auth / G / PersistChan) must never be touched.
var seedKeys = [][]byte{
	// consensus scope — wiped
	[]byte("_contract_gov_config"),
	[]byte("_contract___g_epoch"),
	[]byte("_contract___g_dkg_pub_key"),
	[]byte("_contract_gateway_balances_aa"),
	[]byte("_contract___inited_gov"),
	[]byte("_trie_v1_node_aabb"),
	[]byte("_trie_v1_value_ccdd"),
	[]byte("_appstate"),
	// node-local — preserved
	[]byte("DKG_5GrwvaEF5zXb26Fz9rcQpDWS57CtERHpNehXCPcNoHGKutQY"),
	[]byte("random_shares_5GrwvaEF5zXb26Fz9rcQpDWS57CtERHpNehXCPcNoHGKutQY"),
	[]byte("web3auth_session_1"),
	[]byte("G_partial_sig_1"),
	[]byte("PersistChan_back_tx"),
	[]byte("_appstate_v2"), // near-miss: not the exact AppStateKey
}

func seedDB(t *testing.T) *pebble.DB {
	t.Helper()
	dir := t.TempDir()
	db, err := pebble.Open(dir, &pebble.Options{})
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	b := db.NewBatch()
	for _, k := range seedKeys {
		require.NoError(t, b.Set(k, []byte("v"), nil))
	}
	require.NoError(t, b.Commit(nil))
	return db
}

func countPrefix(t *testing.T, db *pebble.DB, prefix []byte) int {
	t.Helper()
	n := 0
	it, err := db.NewIter(&pebble.IterOptions{LowerBound: prefix, UpperBound: prefixUpperBoundForTest(prefix)})
	require.NoError(t, err)
	defer it.Close()
	for ok := it.First(); ok; ok = it.Next() {
		n++
	}
	require.NoError(t, it.Error())
	return n
}

func prefixUpperBoundForTest(p []byte) []byte {
	end := make([]byte, len(p))
	copy(end, p)
	for i := len(end) - 1; i >= 0; i-- {
		end[i]++
		if end[i] != 0 {
			return end
		}
	}
	return append(end, 0)
}

func get(t *testing.T, db *pebble.DB, key string) ([]byte, error) {
	t.Helper()
	v, closer, err := db.Get([]byte(key))
	if err != nil {
		return nil, err
	}
	defer closer.Close()
	return v, nil
}

func TestWipeDryRunDeletesNothing(t *testing.T) {
	db := seedDB(t)
	res, err := wipe(db, true)
	require.NoError(t, err)

	require.Equal(t, len(seedKeys), res.TotalKeys)
	require.Equal(t, 5, res.ConsensusKeys) // _contract_* x5
	require.Equal(t, 2, res.TrieKeys)      // _trie_v1_* x2
	require.Equal(t, 1, res.AppStateKeys)
	require.Equal(t, 0, res.Deleted)

	// nothing removed
	for _, k := range seedKeys {
		_, err := get(t, db, string(k))
		require.NoError(t, err, "dry-run must not delete %q", k)
	}
}

func TestWipeRemovesConsensusKeepsNodeLocal(t *testing.T) {
	db := seedDB(t)
	res, err := wipe(db, false)
	require.NoError(t, err)

	require.Equal(t, 8, res.Deleted) // 7 consensus + _appstate
	require.Equal(t, 0, countPrefix(t, db, consensusPrefix))
	require.Equal(t, 0, countPrefix(t, db, triePrefix))

	_, err = get(t, db, "_appstate")
	require.Error(t, err, "_appstate must be gone")

	// node-local data preserved
	preserved := []string{
		"DKG_5GrwvaEF5zXb26Fz9rcQpDWS57CtERHpNehXCPcNoHGKutQY",
		"random_shares_5GrwvaEF5zXb26Fz9rcQpDWS57CtERHpNehXCPcNoHGKutQY",
		"web3auth_session_1",
		"G_partial_sig_1",
		"PersistChan_back_tx",
		"_appstate_v2", // near-miss key must survive exact-key delete
	}
	for _, k := range preserved {
		v, err := get(t, db, k)
		require.NoError(t, err, "must preserve %q", k)
		require.Equal(t, []byte("v"), v)
	}

	// DKG namespace reported as preserved
	require.Equal(t, 1, res.KeptNamespaces["DKG"])
	require.Equal(t, 1, res.KeptNamespaces["web3auth"])
}

func TestCopyConsensusTransplantKeepsDstNodeLocal(t *testing.T) {
	srcDir := t.TempDir()
	dstDir := t.TempDir()
	src, err := pebble.Open(srcDir, &pebble.Options{})
	require.NoError(t, err)
	t.Cleanup(func() { src.Close() })
	dst, err := pebble.Open(dstDir, &pebble.Options{})
	require.NoError(t, err)
	t.Cleanup(func() { dst.Close() })

	// Source: healthy node's consensus state + its own node-local keys.
	srcKeys := [][]byte{
		[]byte("_contract_gov_config"),
		[]byte("_contract___g_epoch"),
		[]byte("_trie_v1_node_aabb"),
		[]byte("_appstate"),
		[]byte("DKG_srcNodeSS58"), // must NOT be transplanted
	}
	b := src.NewBatch()
	for _, k := range srcKeys {
		require.NoError(t, b.Set(k, []byte("src-val"), nil))
	}
	require.NoError(t, b.Commit(nil))

	// Dest: wiped consensus scope + the node's own preserved DKG state.
	db := dst.NewBatch()
	require.NoError(t, db.Set([]byte("_contract_stale"), []byte("old"), nil))
	require.NoError(t, db.Set([]byte("DKG_dstNodeSS58"), []byte("dst-dkg"), nil))
	require.NoError(t, db.Commit(nil))

	// Wipe dst's consensus scope first (as the script/tool flow does).
	_, err = wipe(dst, false)
	require.NoError(t, err)

	counts, err := copyConsensusScopes(src, dst, false)
	require.NoError(t, err)
	require.Equal(t, 2, counts.Consensus)
	require.Equal(t, 1, counts.Trie)
	require.Equal(t, 1, counts.AppState)

	require.NoError(t, verifyCopied(src, dst))

	// Transplanted values present.
	v, closer, err := dst.Get([]byte("_contract___g_epoch"))
	require.NoError(t, err)
	require.Equal(t, []byte("src-val"), v)
	closer.Close()

	// Stale dst consensus key gone; dst node-local DKG preserved.
	_, _, err = dst.Get([]byte("_contract_stale"))
	require.Error(t, err)
	v, closer, err = dst.Get([]byte("DKG_dstNodeSS58"))
	require.NoError(t, err)
	require.Equal(t, []byte("dst-dkg"), v)
	closer.Close()

	// Source node-local key was not transplanted into dst.
	_, _, err = dst.Get([]byte("DKG_srcNodeSS58"))
	require.Error(t, err)
}

func TestWipeIdempotentOnEmptyConsensus(t *testing.T) {
	db := seedDB(t)
	_, err := wipe(db, false)
	require.NoError(t, err)
	res, err := wipe(db, false)
	require.NoError(t, err)
	require.Equal(t, 0, res.ConsensusKeys)
	require.Equal(t, 0, res.TrieKeys)
	require.Equal(t, 0, res.AppStateKeys)
	require.Equal(t, 0, res.Deleted)
}
