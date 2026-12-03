package gateway

import (
	"math/big"
	"testing"

	"github.com/computeflux/tee-provider/tee-chain/runtime/store"
	"github.com/stretchr/testify/require"
)

// 主链 relay 事件可能引用本子网不存在的提现（新链重放主链历史事件、
// 状态迁移等）。此时必须跳过而不是让整个区块失败。
func TestWithdrawalDone_MissingRecordSkipped(t *testing.T) {
	gw, rt := newTestGateway()
	rt.Caller = store.UniAddr{} // relay 以系统账户调用（T=0）

	err := GatewayMutation{Gateway: *gw}.WithdrawalDone(12)
	require.NoError(t, err)
}

func TestWithdrawalCancelled_MissingRecordSkipped(t *testing.T) {
	gw, rt := newTestGateway()
	rt.Caller = store.UniAddr{}

	err := GatewayMutation{Gateway: *gw}.WithdrawalCancelled(12)
	require.NoError(t, err)
}

// 同一区块（同一 txn）内先新增提现记录，再执行 relay 的 WithdrawalDone，
// 应该能读取并更新这条记录。
func TestWithdrawalDone_UpdatesRecordInsertedInSameTxn(t *testing.T) {
	gw, rt := newTestGateway()
	txn := gw.api.GetTxn()

	id, err := gw.withdrawNonces.Insert(txn, WithdrawApply{
		User:   rt.Caller,
		Nonce:  0,
		Credit: store.NewU256(big.NewInt(1)),
		Status: WithdrawPending,
	})
	require.NoError(t, err)
	require.Equal(t, uint64(0), id)

	rt.Caller = store.UniAddr{} // relay 以系统账户调用（T=0）
	require.NoError(t, GatewayMutation{Gateway: *gw}.WithdrawalDone(id))

	wa, err := gw.withdrawNonces.Get(txn, id)
	require.NoError(t, err)
	require.NotNil(t, wa)
	require.Equal(t, WithdrawDone, wa.Status)
}

// 已有终态（Cancelled）不能被迟到的 Done 覆盖。
func TestWithdrawalDone_DoesNotOverwriteCancelled(t *testing.T) {
	gw, rt := newTestGateway()
	txn := gw.api.GetTxn()

	id, err := gw.withdrawNonces.Insert(txn, WithdrawApply{
		User:   rt.Caller,
		Nonce:  0,
		Credit: store.NewU256(big.NewInt(1)),
		Status: WithdrawCancelled,
	})
	require.NoError(t, err)

	rt.Caller = store.UniAddr{}
	require.NoError(t, GatewayMutation{Gateway: *gw}.WithdrawalDone(id))

	wa, err := gw.withdrawNonces.Get(txn, id)
	require.NoError(t, err)
	require.NotNil(t, wa)
	require.Equal(t, WithdrawCancelled, wa.Status)
}
