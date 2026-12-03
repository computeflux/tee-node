package teechain

import (
	"context"
	"testing"
	"time"

	abci "github.com/cometbft/cometbft/abci/types"
	dbstore "github.com/computeflux/tee-provider/pkg/types"
	"github.com/computeflux/tee-provider/pkg/types/chaintypes"
	"github.com/computeflux/tee-provider/pkg/types/crypto"
	"github.com/computeflux/tee-provider/tee-chain/relay"
	"github.com/computeflux/tee-provider/tee-chain/runtime/module"
	"github.com/computeflux/tee-provider/tee-chain/runtime/store"
	"github.com/stretchr/testify/require"
)

// TestFinalizeBlockStateRootMatchesRebuild exercises the real block pipeline:
// FinalizeBlock applies the block's write set to the incremental trie and
// verifies it against a full rebuild, Commit persists the batch, and the next
// block continues from that state. The AppHash of every block must equal the
// root obtained by rebuilding from the committed database.
func TestFinalizeBlockStateRootMatchesRebuild(t *testing.T) {
	app, priv := setupFinalizeTxTest(t)

	// The helper seeds runtime_at_height_1; also seed height 2 so the second
	// block resolves the native runtime without an exact height lookup miss.
	seed := dbstore.SECRET_DB.NewTransaction()
	runtimeAtHeight := &store.StoreMapping[uint64, uint32]{Namespace: "_contract_gov", KeyPrefix: "runtime_at_height_"}
	require.NoError(t, runtimeAtHeight.Set(seed, 2, module.NativeVersion))
	require.NoError(t, seed.Commit())

	tr, err := buildConsensusTrie()
	require.NoError(t, err)
	app.stateTrie = tr

	signer := priv.ToSigner(crypto.SuiteEd25519)

	final := func(height int64) []byte {
		resp, err := app.Commit(context.Background(), &abci.RequestCommit{})
		require.NoError(t, err)
		_ = resp
		return append([]byte(nil), app.state.StateRoot...)
	}

	finalize := func(height int64, nonce uint64) []byte {
		userAddr := chaintypes.UniAddr{T: 1, V: []byte{0xaa, 0xbb}}
		userBytes, err := store.ScaleEncode(userAddr)
		require.NoError(t, err)
		amountBytes, err := store.ScaleEncode(nonce * 1000)
		require.NoError(t, err)

		ev := relay.SyncEvent{
			ChainID:        1,
			Nonce:          nonce,
			BlockNum:       nonce,
			TargetContract: []byte("gateway"),
			EventType:      []byte("Recharge"),
			EventData:      [][]byte{userBytes, amountBytes},
		}
		tx, err := signTx(relay.MakeRelaySysCall(ev), signer)
		require.NoError(t, err)

		resp, err := app.FinalizeBlock(context.Background(), &abci.RequestFinalizeBlock{
			Height: height,
			Time:   time.Unix(1700000000+height, 0),
			Txs:    [][]byte{GetTxBytes(tx)},
		})
		require.NoError(t, err)
		require.Len(t, resp.TxResults, 1)
		require.Equal(t, uint32(abci.CodeTypeOK), resp.TxResults[0].Code)

		// AppHash is the consensus trie root computed for this block.
		require.Len(t, resp.AppHash, 32)
		require.Equal(t, resp.AppHash, app.state.Hash())
		return append([]byte(nil), resp.AppHash...)
	}

	hash1 := finalize(1, 1)
	require.Equal(t, hash1, final(1))

	// After commit, a full rebuild from the committed DB must produce the same
	// root that was returned as the AppHash.
	rebuilt, err := buildConsensusTrie()
	require.NoError(t, err)
	r1 := rebuilt.Root()
	require.Equal(t, r1[:], hash1,
		"AppHash must equal the root rebuilt from committed state")

	// The next block starts from the committed trie, adds its own writes, and
	// still verifies against a rebuild of the whole state.
	hash2 := finalize(2, 2)
	require.Equal(t, hash2, final(2))
	require.NotEqual(t, hash1, hash2, "block 2 writes must change the state root")

	rebuilt, err = buildConsensusTrie()
	require.NoError(t, err)
	r2 := rebuilt.Root()
	require.Equal(t, r2[:], hash2)
}

// TestFinalizeBlockPersistsTrieNodes exercises the node-store persistence path:
// after each committed block the block's root (and its parent root) must be
// loadable from the _trie_v1_ node store and reproduce the same root, so the
// incremental path is self-consistent with persisted nodes.
func TestFinalizeBlockPersistsTrieNodes(t *testing.T) {
	app, priv := setupFinalizeTxTest(t)

	seed := dbstore.SECRET_DB.NewTransaction()
	runtimeAtHeight := &store.StoreMapping[uint64, uint32]{Namespace: "_contract_gov", KeyPrefix: "runtime_at_height_"}
	require.NoError(t, runtimeAtHeight.Set(seed, 2, module.NativeVersion))
	require.NoError(t, seed.Commit())

	tr, err := buildConsensusTrie()
	require.NoError(t, err)
	app.stateTrie = tr

	signer := priv.ToSigner(crypto.SuiteEd25519)

	final := func(height int64) []byte {
		_, err := app.Commit(context.Background(), &abci.RequestCommit{})
		require.NoError(t, err)
		return append([]byte(nil), app.state.StateRoot...)
	}

	finalize := func(height int64, nonce uint64) []byte {
		userAddr := chaintypes.UniAddr{T: 1, V: []byte{0xaa, 0xbb}}
		userBytes, err := store.ScaleEncode(userAddr)
		require.NoError(t, err)
		amountBytes, err := store.ScaleEncode(nonce * 1000)
		require.NoError(t, err)

		ev := relay.SyncEvent{
			ChainID:        1,
			Nonce:          nonce,
			BlockNum:       nonce,
			TargetContract: []byte("gateway"),
			EventType:      []byte("Recharge"),
			EventData:      [][]byte{userBytes, amountBytes},
		}
		tx, err := signTx(relay.MakeRelaySysCall(ev), signer)
		require.NoError(t, err)

		resp, err := app.FinalizeBlock(context.Background(), &abci.RequestFinalizeBlock{
			Height: height,
			Time:   time.Unix(1700000000+height, 0),
			Txs:    [][]byte{GetTxBytes(tx)},
		})
		require.NoError(t, err)
		require.Len(t, resp.TxResults, 1)
		require.Equal(t, uint32(abci.CodeTypeOK), resp.TxResults[0].Code)
		return append([]byte(nil), resp.AppHash...)
	}

	hash1 := finalize(1, 1)
	final(1)

	hash2 := finalize(2, 2)
	final(2)

	// After both commits, the committed node store must contain the root of
	// every block (the GenesisBase bootstrap covers the pre-block root).
	checkTxn := dbstore.SECRET_DB.NewTransaction()
	defer checkTxn.Rollback()

	h2, ok := stateRootHash(hash2)
	require.True(t, ok)
	require.True(t, trieRootExists(checkTxn, h2), "block-2 root must be persisted")

	h1, ok := stateRootHash(hash1)
	require.True(t, ok)
	require.True(t, trieRootExists(checkTxn, h1), "block-1 root must be persisted")

	loaded, err := loadTrieFromStore(checkTxn, h2)
	require.NoError(t, err)
	require.Equal(t, h2, loaded.Root())

	// AppState must be committed atomically with the block batch.
	state, err := loadAppState()
	require.NoError(t, err)
	require.Equal(t, int64(2), state.Height)
	require.Equal(t, hash2, state.StateRoot)
}
