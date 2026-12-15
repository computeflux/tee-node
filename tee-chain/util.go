package teechain

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/centrifuge/go-substrate-rpc-client/v4/types"
	"github.com/cometbft/cometbft/crypto"
	dkgtypes "github.com/computeflux/tee-provider/pkg/dkg/types"
	store "github.com/computeflux/tee-provider/pkg/storage"
)

const (
	CodeTypeOK              uint32 = 0
	CodeTypeEncodingError   uint32 = 1
	CodeTypeInvalidTxFormat uint32 = 2
	CodeTypeBanned          uint32 = 3
	CodeInvalidTEE          uint32 = 4
	CodeInvalidNode         uint32 = 5
	CodeTypeInvalidNonce    uint32 = 6
)

const (
	// GLOABL_STATE is the namespace for epoch / DKG / validator consensus state.
	// It lives under the consensus scope prefix as `_contract___g_` so these keys
	// participate in the state root (see tee-chain/state_root.go). Node-local
	// G_* bookkeeping (partial sigs, tx index, tx error pool) uses the raw "G"
	// namespace and stays out of the root.
	GLOABL_STATE    = "_contract___g"
	DKG_PUB_KEY     = "dkg_pub_key"
	DKG_PUB_COMMITS = "dkg_pub_commits"

	// Genesis-era anchors: frozen on the first SetEpoch and never rotated. The auth
	// seed is sealed under the genesis pubkey (SealAuthSeed / injection gate). Reply
	// verification uses the current epoch commits: rotation is proactive secret
	// sharing (group secret/pubkey constant), so both generations decrypt the seed.
	DKG_GENESIS_PUB_KEY     = "dkg_genesis_pub_key"
	DKG_GENESIS_PUB_COMMITS = "dkg_genesis_pub_commits"
)

func LogWithTime(a ...any) {
	dim := "\033[2m"
	reset := "\033[0m"
	tag := dim + "> " + time.Now().Format("01/02 15:04:05") + reset
	a = append([]any{tag}, a...)
	fmt.Println(a...)
}

func (s *TeeChain) ProposerAddressToNodeKey(proposer []byte) ([]byte, error) {
	if s.dkg == nil {
		return nil, errors.New("dkg is nil")
	}
	for _, node := range s.dkg.Nodes {
		if bytes.Equal(proposer, crypto.AddressHash(node.ValidatorId.PublicKey)) {
			return node.P2pId.Byte(), nil
		}
	}
	return nil, errors.New("ProposerAddress not in DKG")
}

func (s *TeeChain) GetDkgPubkey() (*types.AccountID, error) {
	key, err := store.SECRET_DB.GetKey(GLOABL_STATE, DKG_PUB_KEY)
	if err != nil {
		return nil, errors.New("get G-dkg_pub_key error")
	}

	account, err := types.NewAccountID(key)
	if err != nil {
		return nil, errors.New("get G-dkg_pub_key error")
	}

	return account, nil
}

func GetDkgCommits() (*dkgtypes.KyberPoints, error) {
	bt, err := store.SECRET_DB.GetKey(GLOABL_STATE, DKG_PUB_COMMITS)
	if err != nil {
		return nil, errors.New("get G-dkg_pub_commits error")
	}

	points := &dkgtypes.KyberPoints{}
	err = json.Unmarshal(bt, points)
	if err != nil {
		return nil, errors.New("get G-dkg_pub_commits error")
	}

	return points, nil
}

// GetGenesisDkgCommits returns the frozen genesis-era group commitments. These are
// the sealing anchor for the auth seed (SealAuthSeed / injection readiness gate).
// Re-encryption reply verification uses the CURRENT epoch commits instead
// (GetDkgCommits): rotation is proactive secret sharing — individual shares refresh
// while the group secret/pubkey stays constant, so current-era shares still decrypt
// the genesis-sealed seed, and only current-era commits match the responders'
// signing shares. See docs/encryption-design.md §2.1.
func GetGenesisDkgCommits() (*dkgtypes.KyberPoints, error) {
	bt, err := store.SECRET_DB.GetKey(GLOABL_STATE, DKG_GENESIS_PUB_COMMITS)
	if err != nil {
		return nil, errors.New("get G-dkg_genesis_pub_commits error")
	}

	points := &dkgtypes.KyberPoints{}
	err = json.Unmarshal(bt, points)
	if err != nil {
		return nil, errors.New("get G-dkg_genesis_pub_commits error")
	}

	return points, nil
}
