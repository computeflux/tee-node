package providerkey

// Phase 2 provider key 门限解密 P2P 接线单测（docs/encryption-implementation-plan.md Phase 2）。
//
// 覆盖纯逻辑部分：等待 channel 清理（幂等 / 排空 / 防泄漏）、proto 转换、
// 以及「DKG 未就绪 = 临时态」的失败语义。门限重加密 / 校验 / 重建的密码学原语
// 已由 pkg/proxy-reenc/mod_test.go 覆盖，本文件不重复。

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/computeflux/tee-provider/pkg/model"
	teechain "github.com/computeflux/tee-provider/tee-chain"
)

func TestCleanupProviderKeyRespChannel_RemovesAndDrains(t *testing.T) {
	const reqID = uint64(54321)

	providerKeyRespsMu.Lock()
	ch := make(chan *model.ReencryptProviderKeyRespMsg, 2)
	ch <- &model.ReencryptProviderKeyRespMsg{ReqId: reqID}
	ch <- &model.ReencryptProviderKeyRespMsg{ReqId: reqID}
	providerKeyResps[reqID] = ch
	providerKeyRespsMu.Unlock()

	cleanupProviderKeyRespChannel(reqID)

	providerKeyRespsMu.RLock()
	_, stillThere := providerKeyResps[reqID]
	providerKeyRespsMu.RUnlock()
	assert.False(t, stillThere, "channel must be removed from table")

	select {
	case <-ch:
		t.Fatal("channel should have been drained")
	default:
	}
}

func TestCleanupProviderKeyRespChannel_Idempotent(t *testing.T) {
	const reqID = uint64(888)

	providerKeyRespsMu.Lock()
	providerKeyResps[reqID] = make(chan *model.ReencryptProviderKeyRespMsg, 1)
	providerKeyRespsMu.Unlock()

	cleanupProviderKeyRespChannel(reqID)
	assert.NotPanics(t, func() { cleanupProviderKeyRespChannel(reqID) })

	providerKeyRespsMu.RLock()
	_, stillThere := providerKeyResps[reqID]
	providerKeyRespsMu.RUnlock()
	assert.False(t, stillThere)
}

func TestCleanupProviderKeyRespChannel_MissingKeyNoPanic(t *testing.T) {
	assert.NotPanics(t, func() { cleanupProviderKeyRespChannel(uint64(999999)) })
}

// TestReencryptProviderKeyViaP2P_DKGNotReadyIsTemporary 验证「DKG 未就绪」属于临时态：
// 返回 ErrDKGNotReady（可重试），调用方稍后重试，不判定节点有害。
func TestReencryptProviderKeyViaP2P_DKGNotReadyIsTemporary(t *testing.T) {
	chain := &teechain.TeeChain{} // dkg == nil → ErrDKGNotReady

	plaintext, err := ReencryptProviderKeyViaP2P(chain, 42, []byte{0x01}, [][]byte{{0x02}})
	assert.Nil(t, plaintext)
	require.Error(t, err)
	assert.ErrorIs(t, err, teechain.ErrDKGNotReady)
}

// TestProviderKeyReqMsgFields 确认 proto 消息字段命名与搬运一致（防字段漂移）。
func TestProviderKeyReqMsgFields(t *testing.T) {
	msg := &model.ReencryptProviderKeyReqMsg{
		ReqId:      7,
		KeyId:      42,
		ReaderPub:  []byte{0xaa},
		RawEncCmt:  []byte{0xbb},
		RawEncScrt: [][]byte{{0x01}, {0x02}},
		SelfReply:  &model.ReencryptReplyBytes{I: 1, V: []byte{0x03}},
	}
	assert.Equal(t, uint64(7), msg.GetReqId())
	assert.Equal(t, uint64(42), msg.GetKeyId())
	assert.Equal(t, []byte{0xbb}, msg.GetRawEncCmt())
	require.Len(t, msg.GetRawEncScrt(), 2)
	require.NotNil(t, msg.GetSelfReply())
	assert.Equal(t, uint32(1), msg.GetSelfReply().GetI())
}

// TestProviderKeyRespMsgFields 确认回复消息字段。
func TestProviderKeyRespMsgFields(t *testing.T) {
	msg := &model.ReencryptProviderKeyRespMsg{
		ReqId: 7,
		From:  "abcdef",
		Reply: &model.ReencryptReplyBytes{I: 2, V: []byte{0x04}},
		Error: "",
	}
	assert.Equal(t, uint64(7), msg.GetReqId())
	assert.Equal(t, "abcdef", msg.GetFrom())
	assert.Equal(t, "", msg.GetError())
	require.NotNil(t, msg.GetReply())
}

// TestSecretBoxProviderKeyPayload 确认 SecretBox 的 provider key oneof 分支可用。
func TestSecretBoxProviderKeyPayload(t *testing.T) {
	box := &model.SecretBox{
		Payload: &model.SecretBox_ProviderKeyReq{
			ProviderKeyReq: &model.ReencryptProviderKeyReqMsg{KeyId: 42},
		},
	}
	assert.Equal(t, uint64(42), box.GetProviderKeyReq().GetKeyId())

	box2 := &model.SecretBox{
		Payload: &model.SecretBox_ProviderKeyResp{
			ProviderKeyResp: &model.ReencryptProviderKeyRespMsg{ReqId: 9},
		},
	}
	assert.Equal(t, uint64(9), box2.GetProviderKeyResp().GetReqId())
}
