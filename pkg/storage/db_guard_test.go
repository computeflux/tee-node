package storage

import (
	"testing"

	"github.com/cockroachdb/pebble"
	"github.com/stretchr/testify/require"
)

// plainSealer is a no-op sealer so the guard tests do not depend on the TEE
// product key / ego runtime.
type plainSealer struct{}

func (plainSealer) Encrypt(b []byte) ([]byte, error) { return b, nil }
func (plainSealer) Decrypt(b []byte) ([]byte, error) { return b, nil }

func TestDirectConsensusWriteGuard(t *testing.T) {
	require.Error(t, rejectDirectConsensusWrite([]byte("_contract_gateway_credits_aa")))
	require.Error(t, rejectDirectConsensusWrite([]byte("_contract___g_epoch")))
	require.NoError(t, rejectDirectConsensusWrite([]byte("WEB3AUTH_u:x")))
	require.NoError(t, rejectDirectConsensusWrite([]byte("_appstate")))
	require.NoError(t, rejectDirectConsensusWrite([]byte("_trie_v1_node_abc")))
}

func TestDB_RejectsDirectConsensusWrites(t *testing.T) {
	db, err := OpenDB(plainSealer{}, t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	require.ErrorContains(t, db.SetKey("_contract_gateway", "credits_aa", []byte("1")), "refusing direct write")
	require.ErrorContains(t, db.SetKey("", "_contract___g_epoch", []byte("1")), "refusing direct write")
	require.ErrorContains(t, db.DeleteKey("_contract_gateway", "credits_aa"), "refusing direct write")
	require.ErrorContains(t, db.DeleteByteKey([]byte("_contract___g_epoch")), "refusing direct write")
	require.ErrorContains(t, db.CacheKey("_contract_gateway", "credits_aa", []byte("1"), 0), "refusing direct write")
	require.ErrorContains(t, db.CacheByteKey([]byte("_contract_gateway_credits_aa"), []byte("1"), 0), "refusing direct write")
	require.ErrorContains(t, db.DeleteCacheByteKey([]byte("_contract_gateway_credits_aa")), "refusing direct write")

	// Node-local writes and reads remain allowed.
	require.NoError(t, db.SetKey("WEB3AUTH", "u:x", []byte("1")))
	require.NoError(t, db.SetKey("", "_appstate", []byte("1")))
	v, err := db.GetKey("", "_appstate")
	require.NoError(t, err)
	require.Equal(t, []byte("1"), v)

	_, err = db.GetKey("_contract_gateway", "credits_aa")
	require.ErrorIs(t, err, pebble.ErrNotFound)
}
