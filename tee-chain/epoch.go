package teechain

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"time"

	abci "github.com/cometbft/cometbft/abci/types"
	"github.com/computeflux/tee-provider/pkg/chains"
	teecrypto "github.com/computeflux/tee-provider/pkg/crypto"
	"github.com/computeflux/tee-provider/pkg/dkg"
	dkgtypes "github.com/computeflux/tee-provider/pkg/dkg/types"
	"github.com/computeflux/tee-provider/pkg/model"
	dbstore "github.com/computeflux/tee-provider/pkg/storage"
	types "github.com/computeflux/tee-provider/pkg/storage"
	"github.com/computeflux/tee-provider/pkg/util"
)

func (app *TeeChain) CheckEpochFromValidator() []byte {
	if chains.MainChain == nil {
		util.LogWithRed("CheckEpochFromValidator", "error chains.MainChain is nil")
		return nil
	}

	if app.dkg == nil {
		util.LogWithRed("CheckEpochFromValidator", "error app.dkg is nil")
		return nil
	}

	// Query epoch from main chain
	epoch, epochSolt, lastEpochBlock, now, _, err := chains.MainChain.GetEpoch()
	if err != nil {
		return nil
	}

	// STEP3 update new epoch to side chain (sync epoch form main chain)
	if app.GetEpoch() < epoch {
		util.LogWithYellow("NewEpoch", "P3")
		validators, err := chains.MainChain.GetValidatorList()
		if err != nil {
			return nil
		}

		sideValidators := make([]*model.SideValidator, 0, len(validators))
		for _, v := range validators {
			sideValidators = append(sideValidators, &model.SideValidator{
				Pubkey: v.ValidatorId.PublicKey,
				Power:  1,
			})
		}

		// 重同步中的节点（从创世回放重建共识状态）或没有进行中 DKG 轮次的节点，
		// NewDkgKeyShares / SystemPubKey 为 nil：直接解引用会在 enclave 内 segfault
		// （节点崩溃循环）。跳过本轮 P3：该纪元的 EpochEnd tx 要么已在侧链历史里
		// （回放会重建），要么等 DKG 轮次产生新纪元份额后再推。
		newShare := app.dkg.NewDkgKeyShares[teecrypto.SuiteEd25519]
		if newShare == nil {
			util.LogWithYellow("NewEpoch", "P3 skip: no pending DKG shares")
			return nil
		}
		sysPub := app.dkg.SystemPubKey()
		if sysPub == nil {
			util.LogWithYellow("NewEpoch", "P3 skip: no system pubkey")
			return nil
		}

		commits, _ := json.Marshal(newShare.CommitsWrap)
		tx := &model.SysCall{
			Payload: &model.SysCall_EpochEnd{
				EpochEnd: &model.EpochEnd{
					Epoch:      epoch,
					Validators: sideValidators,
					DkgPub:     sysPub.Byte(),
					DkgCommits: commits,
				},
			},
		}

		bt, err := app.GetCallBytesFromNode(tx)
		if err != nil {
			return nil
		}
		return bt
	}

	// Check if sync tx is submiting
	if IsHubSyncRuning() {
		// util.LogWithYellow("CheckEpochFromValidator", "Sync is running, please wait...")
		return nil
	}

	// Query local epoch
	epochStatus := app.GetEpochStatus()

	// STEP1 check new epoch
	if now-lastEpochBlock >= epochSolt-1 || epoch == 0 {
		if time.Now().Unix()-int64(epochStatus) > 120 {
			validators, err := chains.MainChain.GetNextEpochValidatorList()
			if err != nil {
				util.LogWithYellow("GetNextEpochValidatorList error:", err)
				return nil
			}

			util.LogWithYellow("NewEpoch", "P1 at epoch", epoch, "len(validators)", len(validators))
			err = app.dkg.TryEpochConsensus(dkgtypes.ConsensusMsg{
				Validators: validators,
				Epoch:      epoch + 1,
			}, app.newEpochSucceded, app.newEpochFail)
			if err == nil {
				tx := &model.SysCall{
					Payload: &model.SysCall_EpochStart{
						EpochStart: time.Now().Unix(), // start epoch, stop submit main chain tx
					},
				}

				bt, err := app.GetCallBytesFromNode(tx)
				if err != nil {
					return nil
				}
				return bt
			}
		}
		return nil
	}

	return nil
}

// STEP2
func (app *TeeChain) newEpochSucceded(signer *dkg.DssSigner, nodeId uint64) {
	util.LogWithYellow("NewEpoch", "P2 submit tx to main chain")
	if chains.MainChain == nil {
		util.LogWithRed("NewEpoch CheckEpochFromValidator", "error chains.MainChain is nil")
		return
	}

	// submit new epoch to main chain
	call, err := chains.MainChain.TxCallOfSetNextEpoch(nodeId, *signer.Pubkey())
	if err != nil {
		util.LogWithRed("NewEpoch TxCallOfSetNextEpoch", err.Error())
		return
	}

	err = chains.MainChain.SignAndSubmit(signer, *call, false, 0)
	if err != nil {
		util.LogWithRed("NewEpoch error SignAndSubmit", err.Error())
	}
}

// Callback when DKG consensus failed009
func (app *TeeChain) newEpochFail(err error) {
	util.LogWithYellow("NewEpoch", "P2 Error", err.Error())
}

// Callback when DKG consensus success
func (app *TeeChain) GetEpochStatus() int64 {
	bt, err := types.SECRET_DB.GetKey(GLOABL_STATE, "epoch_status")
	if err != nil {
		return 0
	}

	return util.BytesToInt64(bt)
}

// TxnSetEpochStatus writes the epoch status through the block transaction so it
// is committed atomically with the rest of the block and captured by the state
// trie's write set.
func TxnSetEpochStatus(txn *dbstore.Txn, status int64) error {
	return txn.SetKey(GLOABL_STATE, "epoch_status", util.Int64ToBytes(status))
}

// GetEpoch get last epoch
func (app *TeeChain) GetEpoch() uint32 {
	bt, err := types.SECRET_DB.GetKey(GLOABL_STATE, "epoch")
	if err != nil {
		return 0
	}

	bytesBuffer := bytes.NewBuffer(bt)
	var x uint32
	if err := binary.Read(bytesBuffer, binary.BigEndian, &x); err != nil {
		return 0
	}

	return x
}

// SetEpoch set new epoch
func (app *TeeChain) SetEpoch(epoch *model.EpochEnd, txn *types.Txn) error {
	// Save new epoch to DKG
	if app.dkg != nil {
		app.dkg.ToNewEpoch()
	}

	// Save new epoch to DB
	bytesBuffer := bytes.NewBuffer([]byte{})
	binary.Write(bytesBuffer, binary.BigEndian, epoch.Epoch)
	txn.SetKey(GLOABL_STATE, "epoch", bytesBuffer.Bytes())

	// Save DKG pub key
	txn.SetKey(GLOABL_STATE, DKG_PUB_KEY, epoch.DkgPub)
	txn.SetKey(GLOABL_STATE, DKG_PUB_COMMITS, epoch.DkgCommits)

	// Anchor the genesis-era group key/commits once (first SetEpoch). The auth
	// seed is sealed under the genesis-era group pubkey, so we freeze the anchor
	// here and never re-encrypt the seed. Reply verification uses the current
	// epoch commits: rotation is proactive secret sharing (individual shares
	// refresh, the group secret/pubkey stays constant), so current-era shares
	// still decrypt the genesis-sealed seed. See docs/encryption-design.md §2.1.
	if gpk, _ := txn.Get(dbstore.ComboNamespaceKey(GLOABL_STATE, DKG_GENESIS_PUB_KEY)); len(gpk) == 0 {
		if err := txn.SetKey(GLOABL_STATE, DKG_GENESIS_PUB_KEY, epoch.DkgPub); err != nil {
			return err
		}
		if err := txn.SetKey(GLOABL_STATE, DKG_GENESIS_PUB_COMMITS, epoch.DkgCommits); err != nil {
			return err
		}
	}

	// Delete old epoch validators
	err := txn.DeletekeysByPrefix([]byte("_contract___g_validator"))
	if err != nil {
		return err
	}

	// Save new epoch validators
	for i, v := range epoch.Validators {
		if err = types.TxnSetProtoMessage(txn, []byte("_contract___g_validator"+fmt.Sprint(i)), v); err != nil {
			return err
		}
	}

	return nil
}

// Get validators form local db
func (app *TeeChain) GetValidators() ([]*model.SideValidator, map[string]*teecrypto.PubKey, error) {
	var err error
	list, _, err := dbstore.DBGetProtoMessageList[model.SideValidator](dbstore.SECRET_DB, GLOABL_STATE, "validator")
	if err != nil {
		return nil, nil, err
	}

	validatorMap := map[string]*teecrypto.PubKey{}
	for _, v := range list {
		pub := teecrypto.PubKeyFromByte(v.Pubkey)
		validatorMap[pub.SS58()] = pub
	}

	return list, validatorMap, nil
}

// Init validator to db From init chain
func (app *TeeChain) initValidators(vs []abci.ValidatorUpdate) error {
	tx := types.SECRET_DB.NewTransaction()

	var err error
	for i, v := range vs {
		if err = types.TxnSetProtoMessage(tx, []byte("G_validator"+fmt.Sprint(i)), &model.SideValidator{
			Pubkey: v.PubKey.GetEd25519(),
			Power:  v.Power,
		}); err != nil {
			return err
		}
	}

	tx.Commit()
	return nil
}

// Calc validator updates
func (app *TeeChain) calcValidatorUpdates(epoch *model.EpochEnd) {
	oldValidators, _, _ := app.GetValidators()
	newValidators := epoch.Validators

	for _, newv := range newValidators {
		isIn := false
		for i, oldv := range oldValidators {
			// update validator
			if bytes.Equal(oldv.Pubkey, newv.Pubkey) {
				oldValidators[i].Power = newv.Power
				isIn = true
			}
		}

		// add new validator
		if !isIn {
			oldValidators = append(oldValidators, newv)
		}
	}

	for i, oldv := range oldValidators {
		isIn := false
		for _, newv := range newValidators {
			if bytes.Equal(oldv.Pubkey, newv.Pubkey) {
				isIn = true
			}
		}

		// delete old validator
		if !isIn {
			oldValidators[i].Power = 0
		}
	}

	ongoing := make([]abci.ValidatorUpdate, 0, len(oldValidators))
	for _, v := range oldValidators {
		ongoing = append(ongoing, abci.Ed25519ValidatorUpdate(v.Pubkey, v.Power))
	}

	app.onGoingValidators = ongoing
}
