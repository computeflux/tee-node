package teechain

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	abci "github.com/cometbft/cometbft/abci/types"
	"github.com/cometbft/cometbft/crypto"
	"github.com/cometbft/cometbft/version"
	teecrypto "github.com/computeflux/tee-provider/pkg/crypto"
	"github.com/computeflux/tee-provider/pkg/model"
	"github.com/computeflux/tee-provider/pkg/model/protoio"
	"github.com/computeflux/tee-provider/pkg/statetrie"
	types "github.com/computeflux/tee-provider/pkg/storage"
	"github.com/computeflux/tee-provider/pkg/teetypes"
	cstore "github.com/computeflux/tee-provider/tee-chain/runtime/store"
	"github.com/computeflux/tee-provider/tee-chain/runtime/wasm"
	"github.com/pkg/errors"

	"google.golang.org/protobuf/proto"

	"github.com/computeflux/tee-provider/pkg/dkg"
	bftbridge "github.com/computeflux/tee-provider/pkg/network/bft-bridge"
	"github.com/computeflux/tee-provider/pkg/util"
	"github.com/computeflux/tee-provider/tee-chain/relay"
)

const ApplicationVersion = 1

type TeeChain struct {
	abci.BaseApplication
	state AppState

	dkg      *dkg.DKG
	p2p      *bftbridge.BTFReactor
	NodePriv *teecrypto.PrivKey

	txCh      *types.PersistChan[*model.BlockPartialSign]
	txReadyCh chan struct{} // 通知 ApplyToChain 可以提交新交易到区块

	onGoingBlock        *types.Txn
	onGoingValidators   []abci.ValidatorUpdate
	currProposerAddress []byte
	lastCommitAt        time.Time // 上次 Commit 的时间

	relay      *relay.Engine
	relayCache *relayCache

	// stateTrie is the in-memory consensus state trie. It is rebuilt from the
	// committed consensus key/value set at startup and updated with each
	// block's tracked plaintext write set in FinalizeBlock.
	stateTrie *statetrie.Trie

	lastProposerWasMe atomic.Bool // 上一个区块是否由本节点出块
	relayWorkerOnce   sync.Once   // 保证 relay worker 只启动一次

	syncMu         sync.Mutex
	syncInProgress map[string]bool // key: "{txIndex}_{chainId}"，防止重复提交主链

	// batchFlight 记录已提交、尚未确认上链的 batch tx（单飞标记，见 ApplyToChain）。
	// 仅由 applyTxLoop 单 goroutine 读写，无需加锁。
	batchFlight *batchFlight
}

// myProposerAddress 返回本节点对应的 CometBFT proposer address
func (app *TeeChain) myProposerAddress() []byte {
	if app.NodePriv == nil {
		return nil
	}
	pub := app.NodePriv.GetPublicForSuite(teecrypto.SuiteEd25519)
	return crypto.AddressHash(pub.PublicKey)
}

func NewTeeChain(light bool) (*TeeChain, error) {
	state, err := loadAppState()
	if err != nil {
		return nil, errors.Wrap(err, "LoadAppState")
	}

	c := &TeeChain{
		state:          state,
		syncInProgress: make(map[string]bool),
	}

	// Load the consensus state trie. Preferred path (plan §4.4): read the
	// persisted StateRoot and load the trie from the node store (`_trie_v1_`).
	// If the root blob is missing / a node is missing / decoding fails, log
	// ERROR and fall back to a full rebuild from contract keys plus bootstrap
	// the node store — never continue silently with a broken store.
	if types.SECRET_DB != nil {
		start := time.Now()
		var tr *statetrie.Trie
		loaded := false
		if root, ok := stateRootHash(state.StateRoot); ok {
			loadTxn := types.SECRET_DB.NewTransaction()
			tr, err = loadTrieFromStore(loadTxn, root)
			loadTxn.Rollback()
			if err == nil && tr.Root() == root {
				loaded = true
				util.LogWithGreen("StateRoot", "loaded trie from store",
					fmt.Sprintf("root=%x in %s", root[:8], time.Since(start)))
			} else {
				util.LogError("StateRoot", "load trie from store failed, falling back to full rebuild",
					fmt.Sprintf("root=%x", root[:8]), err)
			}
		}
		if !loaded {
			tr, err = buildConsensusTrie()
			if err != nil {
				return nil, errors.Wrap(err, "build consensus state trie")
			}
			c.stateTrie = tr
			root := tr.Root()
			bootTxn := types.SECRET_DB.NewTransaction()
			bootTrie, bootValues, berr := buildConsensusTrieFromWithValues(bootTxn)
			if berr != nil {
				bootTxn.Rollback()
				return nil, errors.Wrap(berr, "bootstrap consensus trie store")
			}
			if err := bootstrapTrieStore(bootTxn, bootTrie, bootValues); err != nil {
				bootTxn.Rollback()
				return nil, errors.Wrap(err, "bootstrap consensus trie store")
			}
			if err := bootTxn.Commit(); err != nil {
				return nil, errors.Wrap(err, "bootstrap consensus trie store commit")
			}
			// Verify the bootstrap round-trips: reloading from the store must
			// reproduce the same root.
			rtTxn := types.SECRET_DB.NewTransaction()
			rt, lerr := loadTrieFromStore(rtTxn, root)
			rtTxn.Rollback()
			if lerr != nil || rt.Root() != root {
				return nil, fmt.Errorf("bootstrap trie store verify failed: root=%x load=%v", root[:8], lerr)
			}
			if len(state.StateRoot) == 32 && !bytes.Equal(state.StateRoot, root[:]) {
				return nil, fmt.Errorf("state root mismatch at startup: app_state=%x rebuilt=%x",
					state.StateRoot[:8], root[:8])
			}
			c.state.StateRoot = append([]byte(nil), root[:]...)
			util.LogWithGreen("StateRoot", "startup root (rebuilt+bootstrapped)",
				hex.EncodeToString(root[:]))
		} else {
			// Anchor the loaded trie to the actual contract KV state. The node
			// store and AppState.StateRoot must agree with a full rebuild;
			// otherwise state/trie drift has occurred and the node must not
			// start (CometBFT's stored AppHash would also disagree).
			rebuilt, rerr := buildConsensusTrie()
			if rerr != nil {
				return nil, errors.Wrap(rerr, "verify loaded state trie against contract storage")
			}
			rebuiltRoot := rebuilt.Root()
			loadedRoot, ok := stateRootHash(c.state.StateRoot)
			if !ok || rebuiltRoot != loadedRoot {
				return nil, fmt.Errorf("state root mismatch at startup: app_state=%x rebuilt=%x",
					loadedRoot[:8], rebuiltRoot[:8])
			}
			util.LogWithGreen("StateRoot", "startup root verified against contract storage",
				hex.EncodeToString(rebuiltRoot[:8]))
			c.stateTrie = tr
		}
	}

	// 预热 wasm 包级字节缓存：重启后第一次 wasm 合约调用不再走 gov 查字节
	// genesis 启动时 state.RuntimeVersion=0 跳过此步，由首次 FinalizeTx 写入
	if types.SECRET_DB != nil {
		if err := preloadWasmCache(state.RuntimeVersion); err != nil {
			util.LogError("NewTeeChain preload wasm cache", err)
		}
	}

	if err := CheckRuntimeV0(); err != nil {
		return nil, err
	}

	if !light {
		txCh, err := types.NewPersistChan[*model.BlockPartialSign]("back_tx", 1000)
		if err != nil {
			return nil, err
		}
		c.txCh = txCh

		// 初始化交易就绪通知 channel
		c.txReadyCh = make(chan struct{}, 1)

		// 启动后台 goroutine 异步执行 ApplyToChain
		go c.applyTxLoop()

		// 启动错误池后台清理（回收过期条目，防止 DB 残留 key 无限增长）
		go txErrPool.cleanupLoop()
	}

	return c, nil
}

// preloadWasmCache 启动时为指定 version 预填 wasm 包级字节缓存。
// 失败不致命，LoadModule 仍可走 gov fallback。
func preloadWasmCache(version uint32) error {
	txn := types.SECRET_DB.NewTransaction()
	defer txn.Rollback()
	return wasm.RefreshCurrentVersion(version, getGovQuery(txn))
}

func (app *TeeChain) Info(_ context.Context, info *abci.RequestInfo) (*abci.ResponseInfo, error) {
	return &abci.ResponseInfo{
		Version:          version.ABCIVersion,
		AppVersion:       ApplicationVersion,
		LastBlockHeight:  app.state.Height,
		LastBlockAppHash: app.state.Hash(),
	}, nil
}

func (app *TeeChain) Query(ctx context.Context, query *abci.RequestQuery) (*abci.ResponseQuery, error) {
	util.LogWithGreen("Query")
	resp := abci.ResponseQuery{Key: query.Data}

	return &resp, nil
}

func (app *TeeChain) InitChain(_ context.Context, req *abci.RequestInitChain) (*abci.ResponseInitChain, error) {
	util.LogWithGreen("InitChain")
	app.initValidators(req.Validators)

	// 从 genesis app_state 读取初始 WASM 和 sudo 账户
	initRuntimeFromGenesis := func() (wasm []byte, sudo cstore.UniAddr) {
		if len(req.AppStateBytes) == 0 {
			return
		}
		var state struct {
			Runtime struct {
				Wasm string `json:"wasm"` // base64
			} `json:"runtime"`
			Sudo string `json:"sudo"` // hex address
		}
		if err := json.Unmarshal(req.AppStateBytes, &state); err != nil {
			util.LogError("InitChain parse app_state", err)
			return
		}
		if state.Runtime.Wasm != "" {
			b, err := base64.StdEncoding.DecodeString(state.Runtime.Wasm)
			if err != nil {
				util.LogError("InitChain decode wasm", err)
			} else {
				wasm = b
			}
		}
		if state.Sudo != "" {
			sudoBytes, err := hex.DecodeString(strings.TrimPrefix(state.Sudo, "0x"))
			if err != nil {
				util.LogError("InitChain decode sudo hex", err)
			} else if err := cstore.ScaleDecode(&sudo, sudoBytes); err != nil {
				util.LogError("InitChain decode sudo codec", err)
			}
		}
		return
	}

	wasm, sudo := initRuntimeFromGenesis()
	if len(wasm) == 0 {
		return nil, fmt.Errorf("genesis app_state.wasm is empty")
	}
	if len(sudo.V) == 0 {
		return nil, fmt.Errorf("genesis app_state.sudo is empty")
	}

	// InitChain must be idempotent. CometBFT sends InitChain whenever the app
	// reports height 0 from Info, which includes any restart before the first
	// Commit. InitGenesis (SetSudo + RuntimeUpgrade v1) is NOT idempotent: a
	// second run hits `runtime upgrade: invalid version (must be current + 1)`
	// because runtime_version is already 1, crashing the node in a loop. Only
	// initialize genesis state when the chain has no runtime version yet.
	txn := types.SECRET_DB.NewTransaction()
	version, err := GetCurrentRuntimeVersion(txn)
	txn.Rollback()
	if err != nil {
		return nil, fmt.Errorf("get runtime version: %w", err)
	}
	if version == 0 {
		if err := InitGenesis(wasm, sudo); err != nil {
			return nil, fmt.Errorf("init runtime version: %w", err)
		}
	} else {
		util.LogWithYellow("InitChain", "genesis already initialized, skipping InitGenesis",
			fmt.Sprintf("runtime_version=%d", version))
	}

	// InitGenesis and initValidators commit their own transactions, so rebuild
	// the trie to include all genesis state, bootstrap the node store from it
	// (so block 1 can load the genesis root), and store the genesis root in
	// AppState (Hash() enforces the 32-byte state root as AppHash).
	{
		txn := types.SECRET_DB.NewTransaction()
		tr, values, err := buildConsensusTrieFromWithValues(txn)
		if err != nil {
			txn.Rollback()
			return nil, fmt.Errorf("rebuild consensus state trie: %w", err)
		}
		if err := bootstrapTrieStore(txn, tr, values); err != nil {
			txn.Rollback()
			return nil, fmt.Errorf("bootstrap trie store at genesis: %w", err)
		}
		root := tr.Root()
		app.state.StateRoot = append([]byte(nil), root[:]...)
		if err := types.TxnSetJson(txn, []byte(stateKey), &app.state); err != nil {
			txn.Rollback()
			return nil, fmt.Errorf("persist genesis app state: %w", err)
		}
		if err := txn.Commit(); err != nil {
			return nil, fmt.Errorf("commit genesis trie store: %w", err)
		}
		app.stateTrie = tr
		util.LogWithGreen("StateRoot", "genesis root", hex.EncodeToString(root[:]))
	}

	appHash := app.state.Hash()

	// This parameter can also be set in the genesis file
	if req.ConsensusParams != nil && req.ConsensusParams.Abci != nil {
		req.ConsensusParams.Abci.VoteExtensionsEnableHeight = 1
	}
	return &abci.ResponseInitChain{ConsensusParams: req.ConsensusParams, AppHash: appHash}, nil
}

func (app *TeeChain) CheckTx(_ context.Context, req *abci.RequestCheckTx) (*abci.ResponseCheckTx, error) {
	fmt.Println()
	util.LogWithGreen("START BLOCK", "--------------------------------------------------------------")
	ok := app.checkTx(req.Tx)
	if ok == 0 {
		LogWithTime("🚀 CheckTx", "ok")
	} else {
		LogWithTime("🚀 CheckTx", "fail")
	}

	return &abci.ResponseCheckTx{Code: ok}, nil
}

func (app *TeeChain) PrepareProposal(_ context.Context, req *abci.RequestPrepareProposal) (*abci.ResponsePrepareProposal, error) {
	finalProposal := make([][]byte, 0, len(req.Txs)+32)

	// ── Relay: 出块节点拉取主链事件 ──────
	// relay 事件放在区块尾部执行：同一区块内的普通合约交易（如 ApplyWithdraw）
	// 可能新增提现记录，而 relay 的 WithdrawalDone/WithdrawalCancelled 需要读取
	// 并更新这条记录。放在头部会“更新先于新增”，导致当前块新增的值无法被更新。
	// ProcessProposal 的 ProcessTx 本就不执行 relay 交易，因此该顺序与提案校验
	// 语义一致；relay 交易之间仍保持严格 nonce 顺序。
	var relayTxs [][]byte
	if app.relay != nil && app.dkg != nil {
		relayTxs = app.prepareRelayTxs()
	}

	// Check if the current epoch is valid
	epochTx := app.CheckEpochFromValidator()
	// finalProposal 已在上面声明
	if len(epochTx) > 0 {
		finalProposal = append(finalProposal, epochTx)
	}

	// 如果有未提交到主链的交易（同步进行中），只打包 mempool 中的 SyncTxEnd 等系统交易
	if IsHubSyncRuning() {
		util.LogWithYellow("PrepareProposal", "pending sync to main chain, only pack system txs")
		app.PrepareTx(req.Txs, &finalProposal, req.Height, req.Time, false)
	} else {
		epochStatus := app.GetEpochStatus()

		// Check if it is in the epoch transition phase
		if len(epochTx) == 0 && time.Now().Unix()-int64(epochStatus) > 120 {
			app.PrepareTx(req.Txs, &finalProposal, req.Height, req.Time, true)
		} else {
			app.PrepareTx(req.Txs, &finalProposal, req.Height, req.Time, false)
		}
	}

	// relay 事件最后执行（区块内仍保持严格 nonce 顺序）
	if len(relayTxs) > 0 {
		finalProposal = append(finalProposal, relayTxs...)
		LogWithTime(fmt.Sprintf("🎁 Relay: %d events (after user txs)", len(relayTxs)))
	}

	LogWithTime("🎁 PrepareProposal " + fmt.Sprint(len(finalProposal)) + " txs")
	return &abci.ResponsePrepareProposal{Txs: finalProposal}, nil
}

func (app *TeeChain) ProcessProposal(_ context.Context, req *abci.RequestProcessProposal) (*abci.ResponseProcessProposal, error) {
	LogWithTime("🌈 ProcessProposal")

	// ── Relay: 验证出块节点预置的 relay tx ──────────────
	if app.relay != nil {
		// 跟踪区块内每个链的预期 nonce (一个区块可能有多个 relay tx)
		chainExpected := make(map[uint32]uint64)
		for _, txbt := range req.Txs {
			if !app.verifyRelayTx(txbt, chainExpected) {
				LogWithTime("🌈 ProcessProposal: invalid relay tx, REJECT")
				return &abci.ResponseProcessProposal{Status: abci.ResponseProcessProposal_REJECT}, nil
			}
		}
	}

	status := app.ProcessTx(req.Txs, req.Height, req.Time)
	return &abci.ResponseProcessProposal{Status: status}, nil
}

// verifyRelayTx 验证单笔 relay tx (ProcessProposal 调用, chainExpected 跟踪区块内 nonce)
func (app *TeeChain) verifyRelayTx(txbt []byte, chainExpected map[uint32]uint64) bool {
	txbox := new(model.Tx)
	if err := protoio.Unmarshal(txbt, txbox); err != nil {
		return true
	}

	call := new(model.SysCall)
	if err := protoio.Unmarshal(txbox.Call, call); err != nil {
		return true
	}

	rs, ok := call.Payload.(*model.SysCall_RelaySync)
	if !ok {
		return true // 非 relay tx, 放行
	}
	if rs.RelaySync == nil {
		LogWithTime("Relay reject: nil RelaySync payload")
		return false
	}

	ev := relay.FromRelaySysCall(rs.RelaySync)
	// 获取已提交 DB 的 last + 区块内预期值取最大
	dbLast, dbErr := app.relay.LastNonce(ev.ChainID)
	if dbErr != nil {
		LogWithTime("Relay reject:", dbErr)
		return false
	}
	expected := dbLast + 1
	if blkExpected, exists := chainExpected[ev.ChainID]; exists && blkExpected > expected {
		expected = blkExpected
	}
	if ev.Nonce != expected {
		LogWithTime("Relay reject:", fmt.Sprintf("chain=%d nonce=%d expected=%d (db=%d)", ev.ChainID, ev.Nonce, expected, dbLast))
		return false
	}
	// 更新区块内预期值 (下一个 relay tx 的 nonce 必须 +1)
	chainExpected[ev.ChainID] = expected + 1
	return true
}

func (app *TeeChain) FinalizeBlock(_ context.Context, req *abci.RequestFinalizeBlock) (*abci.ResponseFinalizeBlock, error) {
	// Iterate over Tx in current block
	app.onGoingBlock = types.SECRET_DB.NewTrackedTransaction()
	respTxs, err := app.FinalizeTx(req.Txs, app.onGoingBlock, req.Height, req.Time, req.ProposerAddress)
	if err != nil {
		// FinalizeTx did not touch the trie, so it still reflects the last
		// committed block; rolling back the batch is enough.
		app.onGoingBlock.Rollback()
		app.onGoingBlock = nil
		return nil, err
	}

	// Sync validator updates to consensus
	var validatorUpdates []abci.ValidatorUpdate
	if app.onGoingValidators != nil {
		validatorUpdates = app.onGoingValidators
		ss58 := []string{}
		for _, v := range app.onGoingValidators {
			ss58 = append(ss58, teecrypto.PubKeyFromByte(v.PubKey.GetEd25519()).SS58())
		}
		util.LogWithPurple("Validator updates", ss58)
	}

	// save proposer of currut block
	app.currProposerAddress = req.ProposerAddress
	app.lastProposerWasMe.Store(bytes.Equal(req.ProposerAddress, app.myProposerAddress()))

	// Substrate-style finalization: apply the block changeset to the in-memory
	// trie, take its root, and persist the re-encoded nodes atomically with the
	// block. Node hashes are cached along the mutation path, so this is
	// O(changes*log N), not a full state rescan.
	if app.stateTrie != nil {
		app.stateTrie.BeginChangeTracking()
		applyBlockWrites(app.stateTrie, app.onGoingBlock)
		if err := verifyBlockWrites(app.stateTrie, app.onGoingBlock); err != nil {
			app.stateTrie.EndChangeTracking()
			app.onGoingBlock.Rollback()
			app.onGoingBlock = nil
			app.restoreStateTrieAfterBlockFailure()
			return nil, fmt.Errorf("state write verification failed at height %d: %w", req.Height, err)
		}
		root := app.stateTrie.Root()

		bootNodes, bootValues := 0, 0

		// Bootstrap the node store once (genesis state only), so the first
		// persisted block can load its parent root from the store. Written through
		// the block transaction, so it commits exactly when the block commits.
		// Idempotent: nodes are content-addressed, re-writing identical nodes is a
		// no-op. Only runs when the parent root is not in the store (first block
		// after genesis, or a node whose store was never bootstrapped).
		prevRoot, rootOK := stateRootHash(app.state.StateRoot)
		if !rootOK || !trieRootExists(app.onGoingBlock, prevRoot) {
			bootTxn := types.SECRET_DB.NewTransaction()
			bootTrie, bootValMap, berr := buildConsensusTrieFromWithValues(bootTxn)
			if berr != nil {
				bootTxn.Rollback()
				app.stateTrie.EndChangeTracking()
				app.onGoingBlock.Rollback()
				app.onGoingBlock = nil
				app.restoreStateTrieAfterBlockFailure()
				return nil, fmt.Errorf("bootstrap trie store at height %d: %w", req.Height, berr)
			}
			// The rebuilt trie must reproduce the parent root. A mismatch means
			// the committed DB and AppState.StateRoot have drifted (for example a
			// consensus key was written outside the block transaction).
			if rootOK {
				if gotRoot := bootTrie.Root(); gotRoot != prevRoot {
					bootTxn.Rollback()
					app.stateTrie.EndChangeTracking()
					app.onGoingBlock.Rollback()
					app.onGoingBlock = nil
					app.restoreStateTrieAfterBlockFailure()
					return nil, fmt.Errorf("bootstrap root mismatch at height %d: state=%x db=%x",
						req.Height, prevRoot[:8], gotRoot[:8])
				}
			}
			if err := bootstrapTrieStore(app.onGoingBlock, bootTrie, bootValMap); err != nil {
				bootTxn.Rollback()
				app.stateTrie.EndChangeTracking()
				app.onGoingBlock.Rollback()
				app.onGoingBlock = nil
				app.restoreStateTrieAfterBlockFailure()
				return nil, fmt.Errorf("bootstrap trie store at height %d: %w", req.Height, err)
			}
			bootTxn.Rollback()
			bootNodes, bootValues = len(bootTrie.Collect()), len(bootValMap)
		}

		persistNodes, persistValues, perr := persistTrieChanges(app.onGoingBlock, app.stateTrie)
		if perr != nil {
			app.stateTrie.EndChangeTracking()
			app.onGoingBlock.Rollback()
			app.onGoingBlock = nil
			app.restoreStateTrieAfterBlockFailure()
			return nil, fmt.Errorf("persist trie at height %d: %w", req.Height, perr)
		}
		if verr := verifyPersistedTrie(app.onGoingBlock, app.stateTrie, root); verr != nil {
			app.stateTrie.EndChangeTracking()
			app.onGoingBlock.Rollback()
			app.onGoingBlock = nil
			app.restoreStateTrieAfterBlockFailure()
			return nil, fmt.Errorf("state persistence verification failed at height %d: %w", req.Height, verr)
		}
		app.stateTrie.EndChangeTracking()

		app.state.StateRoot = append([]byte(nil), root[:]...)
		LogWithTime("🧮 State root", fmt.Sprintf("%s nodes=%d values=%d boot=%d/%d",
			hex.EncodeToString(root[:8]), persistNodes, persistValues, bootNodes, bootValues))
	}

	app.state.Height = req.Height
	// 已上链交易从 pending 池移除，tx_status 改由 TxIndexer 报 committed
	RemovePendingTxs(req.Txs)
	// Persist AppState immediately (and again atomically in Commit): FinalizeBlock
	// is an idempotent replay point, so it must be readable from the DB before
	// Commit runs; Commit's in-batch write is the authoritative one.
	if err := saveAppState(&app.state); err != nil {
		return nil, err
	}

	response := &abci.ResponseFinalizeBlock{
		TxResults:        respTxs,
		AppHash:          app.state.Hash(),
		ValidatorUpdates: validatorUpdates,
	}

	LogWithTime("📦 Finalize Block =>", util.Green+" "+fmt.Sprint(req.Height)+" "+util.Reset)
	return response, nil
}

// Commit the application state
func (app *TeeChain) Commit(_ context.Context, _ *abci.RequestCommit) (*abci.ResponseCommit, error) {
	defer func() {
		app.onGoingBlock = nil
	}()
	if app.onGoingBlock == nil {
		return nil, fmt.Errorf("no ongoing block to commit")
	}
	// Write AppState through the same batch as the state writes and trie nodes,
	// then commit: state, trie nodes and app state become visible atomically.
	if err := types.TxnSetJson(app.onGoingBlock, []byte(stateKey), &app.state); err != nil {
		return nil, err
	}
	if err := app.onGoingBlock.Commit(); err != nil {
		return nil, err
	}

	app.onGoingValidators = nil

	app.lastCommitAt = time.Now()
	LogWithTime("💤 Commit")
	util.LogWithGreen("END BLOCK  ", "--------------------------------------------------------------")

	// 异步通知 ApplyToChain 可以提交新交易到区块
	app.notifyApplyToChain()
	return &abci.ResponseCommit{}, nil
}

func (app *TeeChain) ExtendVote(_ context.Context, req *abci.RequestExtendVote) (*abci.ResponseExtendVote, error) {
	// 检查 DKG 是否初始化
	if app.dkg == nil || app.dkg.Signer == nil {
		return &abci.ResponseExtendVote{VoteExtension: []byte("")}, nil
	}

	// 构造投票数据用于 TEE 证明
	voteData := make([]byte, 16)
	binary.BigEndian.PutUint64(voteData[0:8], uint64(req.Height))
	copy(voteData[8:16], req.Hash[:8])

	// 创建 TEE 调用
	teeCall := &model.TeeCall{
		Tx: &model.TeeCall_Text{Text: voteData},
	}

	// 生成 TEE 证明
	signer := app.dkg.Signer.ToSigner(teecrypto.SuiteEd25519)
	if err := teetypes.IssueReport(signer, teeCall); err != nil {
		LogWithTime("💊 ExtendVote: IssueReport error: " + err.Error())
		return &abci.ResponseExtendVote{VoteExtension: []byte("")}, nil
	}

	// 序列化 TEE 证明
	voteExtension, err := protoio.Marshal(teeCall)
	if err != nil {
		LogWithTime("💊 ExtendVote: Marshal error: " + err.Error())
		return &abci.ResponseExtendVote{VoteExtension: []byte("")}, nil
	}

	LogWithTime("💊 Issue TEE report")
	return &abci.ResponseExtendVote{VoteExtension: voteExtension}, nil
}

func (app *TeeChain) VerifyVoteExtension(_ context.Context, req *abci.RequestVerifyVoteExtension) (*abci.ResponseVerifyVoteExtension, error) {
	if len(req.VoteExtension) == 0 {
		return &abci.ResponseVerifyVoteExtension{Status: abci.ResponseVerifyVoteExtension_ACCEPT}, nil
	}

	// 解析 TEE 证明
	teeCall := &model.TeeCall{}
	if err := proto.Unmarshal(req.VoteExtension, teeCall); err != nil {
		LogWithTime("💊 VerifyVoteExtension: Unmarshal error: " + err.Error())
		return &abci.ResponseVerifyVoteExtension{Status: abci.ResponseVerifyVoteExtension_REJECT}, nil
	}

	// 验证 TEE 证明
	result, err := teetypes.VerifyReport(teeCall)
	if err != nil {
		LogWithTime("💊 VerifyVoteExtension: VerifyReport error: " + err.Error())
		return &abci.ResponseVerifyVoteExtension{Status: abci.ResponseVerifyVoteExtension_REJECT}, nil
	}

	// 只对当前高度附近的投票检查时间戳有效性（5分钟内）
	// 历史区块的投票扩展可能已经过期，但仍然需要验证其签名有效性
	// if time.Now().Unix()-teeCall.Time > 300 {
	// 	LogWithTime("💊 VerifyVoteExtension: timestamp too old")
	// 	return &abci.ResponseVerifyVoteExtension{Status: abci.ResponseVerifyVoteExtension_REJECT}, nil
	// }

	// 记录验证结果
	_ = result // TeeVerifyResult 包含 CodeSigner, CodeSignature 等信息
	LogWithTime("💊 Verify TEE report")
	return &abci.ResponseVerifyVoteExtension{Status: abci.ResponseVerifyVoteExtension_ACCEPT}, nil
}
