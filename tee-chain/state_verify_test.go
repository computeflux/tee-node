package teechain

import (
	"bytes"
	"testing"

	"github.com/computeflux/tee-provider/pkg/statetrie"
	dbstore "github.com/computeflux/tee-provider/pkg/storage"
	"github.com/stretchr/testify/require"
)

// verifyBlockWrites must detect a write set that was not applied to the trie.
func TestVerifyBlockWrites(t *testing.T) {
	setupTestDB(t)
	txn := dbstore.SECRET_DB.NewTrackedTransaction()
	defer txn.Rollback()

	tr := newConsensusTrie()
	key := []byte("_contract_gateway_verify_test")
	require.NoError(t, txn.Set(key, []byte("value")))

	require.Error(t, verifyBlockWrites(tr, txn), "unapplied write must be detected")

	applyBlockWrites(tr, txn)
	require.NoError(t, verifyBlockWrites(tr, txn))

	require.NoError(t, txn.Delete(key))
	require.Error(t, verifyBlockWrites(tr, txn), "unapplied delete must be detected")

	applyBlockWrites(tr, txn)
	require.NoError(t, verifyBlockWrites(tr, txn))
}

// verifyBlockWrites must use content hashes for externalized values, because
// root-only tries do not retain their bytes.
func TestVerifyBlockWrites_ExternalValue(t *testing.T) {
	setupTestDB(t)
	txn := dbstore.SECRET_DB.NewTrackedTransaction()
	defer txn.Rollback()

	tr := newConsensusTrie()
	big := bytes.Repeat([]byte{0xab}, statetrie.DefaultMaxInlineValue+8)
	require.NoError(t, txn.Set([]byte("_contract_gateway_verify_big"), big))

	applyBlockWrites(tr, txn)
	require.NoError(t, verifyBlockWrites(tr, txn))
}

// verifyPersistedTrie must detect missing changed nodes and external values.
func TestVerifyPersistedTrie(t *testing.T) {
	setupTestDB(t)
	txn := dbstore.SECRET_DB.NewTrackedTransaction()
	defer txn.Rollback()

	tr := newConsensusTrie()
	tr.BeginChangeTracking()
	defer tr.EndChangeTracking()

	big := bytes.Repeat([]byte{0xcd}, statetrie.DefaultMaxInlineValue+8)
	require.NoError(t, txn.Set([]byte("_contract_gateway_verify_small"), []byte("small")))
	require.NoError(t, txn.Set([]byte("_contract_gateway_verify_big"), big))

	applyBlockWrites(tr, txn)
	require.NoError(t, verifyBlockWrites(tr, txn))
	root := tr.Root()

	_, _, err := persistTrieChanges(txn, tr)
	require.NoError(t, err)
	require.NoError(t, verifyPersistedTrie(txn, tr, root))

	// A missing external value must be detected.
	h := statetrie.ValueHash(big)
	require.NoError(t, txn.DeleteInternal(trieStoreKey(trieValuePrefix, h)))
	require.Error(t, verifyPersistedTrie(txn, tr, root))
}

func TestVerifyPersistedTrie_MissingRoot(t *testing.T) {
	setupTestDB(t)
	txn := dbstore.SECRET_DB.NewTrackedTransaction()
	defer txn.Rollback()

	tr := newConsensusTrie()
	tr.BeginChangeTracking()
	defer tr.EndChangeTracking()

	require.NoError(t, txn.Set([]byte("_contract_gateway_verify_root"), []byte("v")))
	applyBlockWrites(tr, txn)
	root := tr.Root()

	_, _, err := persistTrieChanges(txn, tr)
	require.NoError(t, err)
	require.NoError(t, verifyPersistedTrie(txn, tr, root))

	require.NoError(t, txn.DeleteInternal(trieStoreKey(trieNodePrefix, root)))
	require.Error(t, verifyPersistedTrie(txn, tr, root))
}
