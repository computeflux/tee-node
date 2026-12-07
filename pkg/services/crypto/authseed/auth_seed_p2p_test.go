package authseed

// Phase 1 auth seed P2P 接线单测（docs/encryption-implementation-plan.md Phase 1 §4）。
//
// 覆盖纯逻辑部分：proto 转换、等待 channel 清理（幂等 / 排空 / 防泄漏）、
// 以及「链上无 seed / DKG 未就绪 = 临时态」的失败语义。门限重加密 / 校验 / 重建的
// 密码学原语已由 pkg/proxy-reenc/mod_test.go 覆盖（含篡改 challenge/proof、错误
// reader 公钥、份额不足等），本文件不重复。

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/computeflux/tee-provider/pkg/model"
	teechain "github.com/computeflux/tee-provider/tee-chain"
	"github.com/computeflux/tee-provider/tee-chain/runtime/module/auth"
)

func TestSelfReplyToProto(t *testing.T) {
	// nil → nil（nil 安全）
	assert.Nil(t, selfReplyToProto(nil))

	rb := &reencReplyBytes{
		I:     3,
		V:     []byte{0x01, 0x02},
		Chall: []byte{0x03},
		Proof: []byte{0x04, 0x05},
	}
	got := selfReplyToProto(rb)
	require.NotNil(t, got)
	assert.Equal(t, uint32(3), got.GetI())
	assert.Equal(t, []byte{0x01, 0x02}, got.GetV())
	assert.Equal(t, []byte{0x03}, got.GetChall())
	assert.Equal(t, []byte{0x04, 0x05}, got.GetProof())
}

func TestCleanupAuthSeedRespChannel_RemovesAndDrains(t *testing.T) {
	const reqID = uint64(12345)

	// 预置一个已有积压消息的 channel。
	authSeedRespsMu.Lock()
	ch := make(chan *model.ReencryptAuthSeedRespMsg, 2)
	ch <- &model.ReencryptAuthSeedRespMsg{ReqId: reqID}
	ch <- &model.ReencryptAuthSeedRespMsg{ReqId: reqID}
	authSeedResps[reqID] = ch
	authSeedRespsMu.Unlock()

	cleanupAuthSeedRespChannel(reqID)

	// channel 已从表中移除。
	authSeedRespsMu.RLock()
	_, stillThere := authSeedResps[reqID]
	authSeedRespsMu.RUnlock()
	assert.False(t, stillThere, "channel must be removed from table")

	// 积压消息已排空（非阻塞读应失败）。
	select {
	case <-ch:
		t.Fatal("channel should have been drained")
	default:
	}
}

func TestCleanupAuthSeedRespChannel_Idempotent(t *testing.T) {
	const reqID = uint64(999)

	authSeedRespsMu.Lock()
	authSeedResps[reqID] = make(chan *model.ReencryptAuthSeedRespMsg, 1)
	authSeedRespsMu.Unlock()

	cleanupAuthSeedRespChannel(reqID)
	// 二次清理不存在的 key 不应 panic。
	assert.NotPanics(t, func() { cleanupAuthSeedRespChannel(reqID) })

	authSeedRespsMu.RLock()
	_, stillThere := authSeedResps[reqID]
	authSeedRespsMu.RUnlock()
	assert.False(t, stillThere)
}

func TestCleanupAuthSeedRespChannel_MissingKeyNoPanic(t *testing.T) {
	assert.NotPanics(t, func() { cleanupAuthSeedRespChannel(uint64(424242)) })
}

// TestReencryptAuthSeedViaP2P_NilSealedIsTemporary 验证「链上无 seed」属于临时态：
// 返回 ErrSeedNotSealed（可重试），而非有害态（ErrSeedCorrupt）。
func TestReencryptAuthSeedViaP2P_NilSealedIsTemporary(t *testing.T) {
	chain := &teechain.TeeChain{}

	seed, corrupt, err := ReencryptAuthSeedViaP2P(chain, nil)
	assert.Nil(t, seed)
	assert.False(t, corrupt, "nil sealed must not be flagged corrupt (harmful)")
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrSeedNotSealed)
	assert.NotErrorIs(t, err, ErrSeedCorrupt)
}

// TestErrSeedCorruptIsDistinct 钉住三类失败可区分：有害态（ErrSeedCorrupt）与
// 临时态（ErrDKGNotReady / ErrSeedNotSealed）互不混同。
func TestErrSeedCorruptIsDistinct(t *testing.T) {
	assert.NotErrorIs(t, ErrSeedCorrupt, teechain.ErrDKGNotReady)
	assert.NotErrorIs(t, ErrSeedCorrupt, ErrSeedNotSealed)
	assert.NotErrorIs(t, teechain.ErrDKGNotReady, ErrSeedCorrupt)
	assert.NotErrorIs(t, ErrSeedNotSealed, ErrSeedCorrupt)
}

// TestAuthSeedStoreFields 确认密封结构字段命名与 proto 搬运一致（防字段漂移）。
func TestAuthSeedStoreFields(t *testing.T) {
	sealed := &auth.AuthSeedStore{
		RawEncCmt:  []byte{0xaa},
		RawEncScrt: [][]byte{{0x01}, {0x02}},
		SeedCheck:  []byte{0xcc},
	}
	require.Len(t, sealed.RawEncScrt, 2)
	assert.Equal(t, []byte{0xcc}, sealed.SeedCheck)
}
