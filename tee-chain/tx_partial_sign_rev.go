package teechain

import (
	"fmt"
	"strings"

	"github.com/computeflux/tee-provider/pkg/chains"
	"github.com/computeflux/tee-provider/pkg/chaintypes"
	"github.com/computeflux/tee-provider/pkg/dkg"
	"github.com/computeflux/tee-provider/pkg/model"
	dbstore "github.com/computeflux/tee-provider/pkg/storage"
	"github.com/computeflux/tee-provider/pkg/util"
	"github.com/pkg/errors"
)

const TxIndexPrefix = "tx_index_"
const TxIndexCallSuffix = "_call"
const TxIndexHubCallsSuffix = "_hubcalls"
const PartialSigPrefix = "partial_sig_"

// hubCallsByIdsStore 用于持久化 hub call IDs（替代旧的 []*model.HubCall）。
// Nonce 为 BLS 网关 nonce（十进制字符串）：sendPartialSignByIds 读 nonce()+1
// 折入批次消息后随 ids 一起持久化，重建路径必须用同一 nonce，否则重建字节
// 与 partial-sign 的签名消息不一致。空 = 非网关链（substrate，无 nonce 概念）。
type hubCallsByIdsStore struct {
	Ids   []uint64 `json:"ids"`
	Nonce string   `json:"nonce,omitempty"`
}

// HandlePartialSign handles the block partial sign messages received via P2P.
func (s *TeeChain) revPartialSign(msgBox any) error {
	if s.txCh == nil {
		return errors.New("txCh is nil")
	}

	msg, ok := msgBox.(*model.BlockPartialSign)
	if !ok {
		return errors.New("invalid partial sign message type")
	}
	s.txCh.Push(msg)
	return nil
}

// handlePartialSign processes the received block partial signature.
func (s *TeeChain) handlePartialSign(msg *model.BlockPartialSign) error {
	if s.dkg == nil {
		return errors.New("handlePartialSign: dkg is nil")
	}

	// Save the received partial signature
	err := s.savePartialSig(msg.From, msg)
	if err != nil {
		util.LogWithRed("PartialSign", "SaveSig error", err)
		return err
	}

	// Retrieve all partial signatures for this (txIndex, chainId)
	sigs, err := s.SigListOfTx(msg.TxIndex, msg.ChainId)
	if err != nil {
		util.LogWithRed("PartialSign", "GetSigList error", err)
		return err
	}

	// Check if we have collected enough signatures
	if len(sigs) < s.dkg.Threshold {
		util.LogWithGray("PartialSign", "ALL =", len(sigs), "TH[+1] =", s.dkg.Threshold)
		return nil
	}

	// Deduplication (must happen BEFORE validation: the full set is validated
	// once per collection, not once per message).
	key := fmt.Sprintf("%d_%d", msg.TxIndex, msg.ChainId)
	s.syncMu.Lock()
	if s.syncInProgress[key] {
		s.syncMu.Unlock()
		util.LogWithGray("PartialSign", "sync already in progress for", key)
		return nil
	}
	s.syncMu.Unlock()

	// Validate the full partial-signature set against the exact batch call
	// BEFORE claiming the sync slot. If any share is stale (e.g. a retry batch
	// racing with late partial sigs from the previous attempt), release nothing
	// and let later messages re-trigger collection.
	valid, err := s.validatePartialSigs(msg.TxIndex, msg.ChainId, sigs)
	if err != nil {
		util.LogWithRed("PartialSign", "validate partial sigs error:", err)
		return nil
	}
	util.LogWithGreen("PartialSign", "ALL =", len(sigs), "TH[+1] =", s.dkg.Threshold)

	// Launch a detached goroutine for the main-chain submission
	go func(txIndex int64, chainId uint32, shares [][]byte) {
		defer func() {
			s.syncMu.Lock()
			delete(s.syncInProgress, key)
			s.syncMu.Unlock()
		}()

		err := s.SyncToHub(txIndex, chainId, shares)
		if err != nil {
			util.LogWithRed("handlePartialSign", "SyncToHub error:", err)
		}
	}(msg.TxIndex, msg.ChainId, valid)

	return nil
}

// validatePartialSigs rebuilds the batch call for (txIndex, chainId) and keeps
// only the partial signatures that verify against it. Returns an error when the
// valid count is below the DKG threshold (the batch's sig set is polluted).
func (s *TeeChain) validatePartialSigs(txIndex int64, chainId uint32, sigs []*model.BlockPartialSign) ([][]byte, error) {
	chain, err := chains.GetChainByID(chainId)
	if err != nil {
		return nil, errors.Wrap(err, "getChain error")
	}

	ids, batchNonce, _ := loadHubCallIds(txIndex, chainId)
	var call *chaintypes.ChainCall
	if len(ids) > 0 {
		call, err = buildBatchCallFromIDs(s.dkg, chainId, ids, batchNonce)
	} else {
		call, err = loadBatchCall(txIndex, chainId)
	}
	if err != nil || call == nil {
		return nil, errors.Wrap(err, "load batch call")
	}

	signer := dkg.NewDssSigner(s.dkg, 0, chain.GetCipher())
	signer.SetSigs(dkg.SigsOfMessages(sigs))
	if _, err := signer.Sign(call.EVM.Data); err != nil {
		return nil, err
	}

	valid := make([][]byte, 0, len(sigs))
	for _, sig := range sigs {
		valid = append(valid, sig.HubSig)
	}
	return valid, nil
}

// SyncToHub submits the aggregated threshold signature to the main chain.
// txIndex: 批次标记（首个 hub call ID）, chainId: 目标主链, sigs: 聚合后的部分签名
func (s *TeeChain) SyncToHub(txIndex int64, chainId uint32, sigs [][]byte) error {
	if s.dkg == nil {
		return errors.New("SyncToHub: dkg is nil")
	}

	chain, err := chains.GetChainByID(chainId)
	if err != nil {
		return errors.Wrap(err, "getChain error")
	}

	// 尝试从存储中恢复 hub call IDs（新路径）
	ids, batchNonce, _ := loadHubCallIds(txIndex, chainId)
	if len(ids) > 0 {
		// 新路径：从 batch store 重建 ChainCall（用持久化的同一 nonce）
		call, err := buildBatchCallFromIDs(s.dkg, chainId, ids, batchNonce)
		if err != nil {
			return errors.Wrap(err, "buildBatchCallFromIDs")
		}

		util.LogWithGray("SyncToHub", "chainId:", chainId, "sync sigs =", len(sigs))
		signer := dkg.NewDssSigner(s.dkg, 0, chain.GetCipher())
		signer.SetSigs(sigs)

		err = chain.SignAndSubmit(signer, *call, false, 0)
		if err != nil {
			logSyncToHubError(chainId, err)
			return s.submitSyncTxEnd(chainId, ids, false)
		}

		util.LogWithGreen("SyncToHub", "success", "chainId", chainId)
		return s.submitSyncTxEnd(chainId, ids, true)
	}

	// 回退路径：从 tx_index 存储加载已构造的 ChainCall
	call, err := loadBatchCall(txIndex, chainId)
	if err != nil {
		util.LogWithRed("SyncToHub", "error: call not found for txIndex:", txIndex, "chainId:", chainId)
		return errors.New("sync to hub error: call not found")
	}

	util.LogWithGray("SyncToHub", "chainId:", chainId, "sync sigs =", len(sigs))
	signer := dkg.NewDssSigner(s.dkg, 0, chain.GetCipher())
	signer.SetSigs(sigs)

	err = chain.SignAndSubmit(signer, *call, false, 0)
	if err != nil {
		logSyncToHubError(chainId, err)
		return s.submitSyncTxEnd(chainId, nil, false)
	}

	util.LogWithGreen("SyncToHub", "success", "chainId", chainId)
	return s.submitSyncTxEnd(chainId, nil, true)
}

// logSyncToHubError 记录 SyncToHub 提交失败。InvalidNonce 单独说明恢复路径：
// 网关 nonce 已前进（partial-sign 与提交之间有其它提交落链），本批签名绑定旧
// nonce 字节不可再用；本轮标记失败后，重试轮（SyncTxStart → sendPartialSignByIds）
// 会重读 nonce()+1、重新收集部分签名并重提（SyncTxStart 会先 DeleteSigOfTx 清掉
// 旧批次部分签名，不会污染新一轮）。
func logSyncToHubError(chainId uint32, err error) {
	if isInvalidNonceErr(err) {
		util.LogWithRed("SyncToHub", "chainId:", chainId, "gateway nonce advanced (InvalidNonce): batch signatures stale, failing round; retry will re-read nonce and re-partial-sign")
		return
	}
	util.LogWithRed("SyncToHub", "chainId:", chainId, "error =>", err.Error())
}

// isInvalidNonceErr 判断提交错误是否为网关 InvalidNonce revert。
// revertReason 会把自定义错误解码为 "reverted: InvalidNonce" 并包进 estimate gas 错误。
func isInvalidNonceErr(err error) bool {
	return err != nil && strings.Contains(err.Error(), "InvalidNonce")
}

// SavePartialSig saves the block partial signature to the global state.
func (s *TeeChain) savePartialSig(user_id string, msg *model.BlockPartialSign) error {
	bt, err := msg.MarshalVT()
	if err != nil {
		return errors.Wrap(err, "marshal partial sig error")
	}
	return dbstore.SECRET_DB.SetKey("G", PartialSigPrefix+fmt.Sprint(msg.TxIndex)+"_"+fmt.Sprint(msg.ChainId)+"_"+user_id, bt)
}

// SigListOfTx retrieves a list of block partial signatures for (txIndex, chainId).
func (s *TeeChain) SigListOfTx(txIndex int64, chainId uint32) ([]*model.BlockPartialSign, error) {
	bts, _, err := dbstore.GetList("G", PartialSigPrefix+fmt.Sprint(txIndex)+"_"+fmt.Sprint(chainId)+"_", nil, 5000)
	if err != nil {
		return nil, err
	}

	sigs := make([]*model.BlockPartialSign, 0, len(bts))
	for _, bt := range bts {
		msg := new(model.BlockPartialSign)
		err := msg.UnmarshalVT(bt)
		if err != nil {
			util.LogWithRed("GetSig", "Unmarshal error", err)
			continue
		}
		if msg.TxIndex == txIndex && msg.ChainId == chainId {
			sigs = append(sigs, msg)
		}
	}
	return sigs, nil
}

// DeleteSigOfTx deletes partial signatures for a txIndex within the given transaction.
// The deletion is only persisted when txn is committed by the caller.
// 前缀必须带 "G" 命名空间：partial sig 是节点本地簿记（raw "G" 命名空间，
// 见 state-key-inventory.md），裸 "partial_sig_" 前缀匹配不到任何键（静默 no-op）。
func (s *TeeChain) DeleteSigOfTx(txn *dbstore.Txn, txIndex int64) error {
	return txn.DeletekeysByPrefix([]byte("G_" + PartialSigPrefix + fmt.Sprint(txIndex) + "_"))
}
