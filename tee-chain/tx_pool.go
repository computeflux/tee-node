package teechain

import (
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"time"

	teecrypto "github.com/computeflux/tee-provider/pkg/crypto"
	"github.com/computeflux/tee-provider/pkg/model"
	dbstore "github.com/computeflux/tee-provider/pkg/storage"
	"github.com/computeflux/tee-provider/pkg/util"
	"github.com/computeflux/tee-provider/tee-chain/runtime/module/batch"
	"github.com/computeflux/tee-provider/tee-chain/runtime/store"
)

const contractPoolNS = "POOL_TX"

const (
	// batchFlightGrace：SubmitTx 经 mempool 异步 CheckTx，交易落地（登记 pending /
	// 进入 mempool）需要短暂时间；宽限期内不判定在途交易丢失。
	batchFlightGrace = 5 * time.Second
	// batchFlightTimeout：在途 batch tx 超过此时长仍未上链且已离开 mempool，视为
	// 丢失，清除在途标记放行后续提交（pool key 已随提交删除，调用无法追回，仅解除
	// 阻塞，避免后续提交被永久卡死）。
	batchFlightTimeout = 60 * time.Second
)

// batchFlight 记录一笔已提交、尚未确认上链的 batch tx（单飞标记）。
type batchFlight struct {
	txHash      [32]byte // sha256(tx bytes)，用于查询 pending 注册表
	nonce       uint64
	at          time.Time
	stuckLogged bool
}

// HasPendingContract 检查指定 dedupKey 是否已在交易池中有待处理的调用。
func (app *TeeChain) HasPendingContract(dedupKey string) bool {
	pending, _ := dbstore.DBGetJson[batch.BatchCall](dbstore.SECRET_DB, contractPoolNS, dedupKey)
	return pending != nil
}

// SubmitContract 将合约调用写入交易池（持久化到 DB）
func (app *TeeChain) SubmitContract(contract string, method []byte, argsBytes [][]byte) error {
	return app.SubmitContractWithDedup(contract, method, argsBytes, "")
}

// SubmitContractWithDedup 将合约调用写入交易池，支持去重 key。
// 若 dedupKey 非空，同一 dedupKey 的新调用会覆盖旧调用，保证池中只有一个。
func (app *TeeChain) SubmitContractWithDedup(contract string, method []byte, argsBytes [][]byte, dedupKey string) error {
	call := &batch.BatchCall{
		Name:   []byte(contract),
		Method: method,
		Args:   argsBytes,
	}

	var key string
	if dedupKey != "" {
		key = dedupKey
		_ = dbstore.SECRET_DB.DeleteKey(contractPoolNS, key)
	} else {
		key = contractPoolKey()
	}

	if err := dbstore.DBSetJson(dbstore.SECRET_DB, contractPoolNS, key, call); err != nil {
		return fmt.Errorf("persist contract call: %w", err)
	}

	// 如果上一个区块 commit 超过 3 秒，立即触发 ApplyToChain，减少交易等待时间
	if !app.lastCommitAt.IsZero() && time.Since(app.lastCommitAt) > 3*time.Second {
		util.LogWithYellow("TX-POOL", "last commit > 3s, notify apply immediately")
		app.notifyApplyToChain()
	}

	util.LogWithGreen("TX-POOL", "add tx of", contract)
	return nil
}

// notifyApplyToChain 非阻塞通知后台 goroutine 执行 ApplyToChain
func (app *TeeChain) notifyApplyToChain() {
	if app.txReadyCh == nil {
		return
	}
	select {
	case app.txReadyCh <- struct{}{}:
	default:
	}
}

// applyTxLoop 后台 goroutine，监听 txReadyCh 异步执行 ApplyToChain
func (app *TeeChain) applyTxLoop() {
	for range app.txReadyCh {
		app.ApplyToChain()
	}
}

// ApplyToChain 从交易池取出所有合约调用，打包为 batch 合约单交易提交。
// 多笔 pending call 合并为 execute_batch，共用节点 nonce，原子执行。
//
// 单飞（single-flight）：同一时刻只允许一笔 batch tx 在途。GetNodeNextNonce 只读
// DB 中已提交 nonce + 1，若前一笔尚未上链就再次提交，两笔会算出相同 nonce；后一笔
// 虽能通过 CheckTx（此时 DB 尚未前进），却会在前一笔上链后被 mempool recheck 淘汰，
// 而 pool key 已随提交删除 → 调用静默丢失（setAuthConfig 两步提交 52ms 间隔即触发）。
// 因此前一笔确认上链（或确认丢失）之前不再提交新交易，新调用留在池中，由 Commit
// 钩子 / 下一次提交触发的本轮处理。
//
// 仅由 applyTxLoop 单 goroutine 调用。
func (app *TeeChain) ApplyToChain() {
	if app.NodePriv == nil {
		return
	}

	signer := app.NodePriv.ToSigner(teecrypto.SuiteEd25519)

	// 0) 在途 batch tx 状态机：未确认前不提交新交易，避免 nonce 冲突
	if f := app.batchFlight; f != nil {
		switch {
		case GetNodeNextNonce(signer) > f.nonce:
			// 已上链（DB 已提交 nonce 前进）：解除在途标记
			util.LogWithGreen("TX-POOL", fmt.Sprintf("batch tx nonce=%d committed", f.nonce))
			app.batchFlight = nil
		case time.Since(f.at) < batchFlightGrace:
			// 异步 CheckTx 尚未落地，等待下一轮
			return
		case IsPendingTxHash(f.txHash[:]):
			// 仍在 mempool 中排队等上链：本轮不提交
			if !f.stuckLogged && time.Since(f.at) > batchFlightTimeout {
				f.stuckLogged = true
				util.LogWithYellow("TX-POOL", fmt.Sprintf("batch tx nonce=%d not committed after %s, still in mempool", f.nonce, time.Since(f.at).Round(time.Second)))
			}
			return
		default:
			// 既未上链也不在 mempool（被 CheckTx 拒绝 / app 连接异常等）：视为丢失，
			// 解除在途标记，让池中剩余调用继续提交
			util.LogWithRed("TX-POOL", fmt.Sprintf("batch tx nonce=%d lost (not committed, not in mempool) after %s, unblock", f.nonce, time.Since(f.at).Round(time.Second)))
			app.batchFlight = nil
		}
	}

	calls, keys, err := dbstore.DBGetJsonList[batch.BatchCall](dbstore.SECRET_DB, contractPoolNS, "")
	if err != nil {
		util.LogWithRed("TX-POOL", "read pool failed:", err)
		return
	}
	if len(calls) == 0 {
		return
	}

	util.LogWithGreen("TX-POOL", fmt.Sprintf("applying %d pending contract calls via batch", len(calls)))

	// 1) 收集有效的 pending calls
	batchCalls := make([]batch.BatchCall, 0, len(calls))
	validKeys := make([][]byte, 0, len(calls))
	for i, c := range calls {
		if c == nil {
			_ = dbstore.SECRET_DB.DeleteByteKey(keys[i])
			continue
		}
		batchCalls = append(batchCalls, *c)
		validKeys = append(validKeys, keys[i])
	}

	if len(batchCalls) == 0 {
		return
	}

	// 2) 编码参数：SCALE([]BatchCall)
	argsBytes, err := store.ScaleEncode(batchCalls)
	if err != nil {
		util.LogWithRed("TX-POOL", "encode batch calls failed:", err)
		return
	}

	// 3) 构造 batch 合约 execute_batch 调用
	nonce := GetNodeNextNonce(signer)
	call := &model.SysCall{
		Payload: &model.SysCall_Contract{
			Contract: &model.ContractCall{
				Name:   []byte("batch"),
				Method: store.MethodToSelectorBytes("execute_batch"),
				Args:   [][]byte{argsBytes},
				Nonce:  nonce,
			},
		},
	}

	// 4) 签名并提交单笔 batch 交易
	tx, err := signTx(call, signer)
	if err != nil {
		util.LogWithRed("TX-POOL", "sign batch tx failed:", err)
		return
	}

	if err := SubmitTx(tx); err != nil {
		util.LogWithRed("TX-POOL", "submit batch tx failed:", err)
		return
	}

	// 5) 登记在途单飞标记，并清空池中的 pending calls
	h := sha256.Sum256(GetTxBytes(tx))
	app.batchFlight = &batchFlight{txHash: h, nonce: nonce, at: time.Now()}
	for _, k := range validKeys {
		if err := dbstore.SECRET_DB.DeleteByteKey(k); err != nil {
			util.LogWithRed("TX-POOL", "delete key failed:", err)
		}
	}

	util.LogWithGreen("TX-POOL", fmt.Sprintf("batch apply complete nonce=%d calls=%d", nonce, len(batchCalls)))
}

func contractPoolKey() string {
	b := make([]byte, 4)
	rand.Read(b)
	return fmt.Sprintf("%d:%x", time.Now().UnixNano(), b)
}
