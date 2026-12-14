package revive

import (
	"errors"
	"fmt"
	"math/big"

	"github.com/centrifuge/go-substrate-rpc-client/v4/types"
	"github.com/computeflux/tee-provider/pkg/chaintypes"
	"github.com/computeflux/tee-provider/pkg/crypto"
	chain "github.com/wetee-dao/ink.go"
)

// Worker（K8sCluster）相关消息已在新版 subnet 合约中移除，对应的
// GetMintWorker / GetWorker / ResigerCluster 适配方法随之删除。

// maxQueryLimit 是新版合约查询接口（secrets / code_versions / get_events）的单页
// 上限：合约内 MAX_QUERY_ITEMS=100，传入更大的值会被 clamp，故直接传 100。
const maxQueryLimit = 100

// nodes

// GetBootPeers 返回主链 boot nodes。新版合约的 boot_nodes 返回
// Result<Vec<SecretNode>, Error>（生成物为 *util.Result[[]SecretNode, Error]），
// 需先解包 Result 再取 Ok 值；解码失败时返回明确错误而不是空列表。
func (c *Contract) GetBootPeers() ([]chaintypes.P2PAddr, error) {
	result, _, err := c.subnet.QueryBootNodes(chain.DefaultParamWithOrigin(types.AccountID(c.signer.AccountID())))
	if err != nil {
		return nil, err
	}
	if result == nil {
		return nil, errors.New("boot_nodes: empty result")
	}
	if result.IsErr {
		return nil, fmt.Errorf("boot_nodes: contract error: %s", result.E.Error())
	}

	nodes := result.V
	boots := make([]chaintypes.P2PAddr, 0, len(nodes))
	for _, n := range nodes {
		boots = append(boots, chaintypes.P2PAddr{
			Id: n.P2pId,
			Ip: chaintypes.Ip{
				Ipv4:   n.Ip.Ipv4,
				Ipv6:   n.Ip.Ipv6,
				Domain: n.Ip.Domain,
			},
			Port: uint16(n.Port),
		})
	}

	return boots, nil
}

func (c *Contract) GetNodes() ([]*chaintypes.Validator, []*crypto.PubKey, error) {
	dsecrets, _, err := c.subnet.QuerySecrets(maxQueryLimit, chain.DefaultParamWithOrigin(types.AccountID(c.signer.AccountID())))
	if err != nil {
		return nil, nil, err
	}

	nodes := make([]*crypto.PubKey, 0, len(*dsecrets))
	validators := make([]*chaintypes.Validator, 0, len(*dsecrets))

	for _, v := range *dsecrets {
		if !v.F1.TerminalBlock.IsNone() {
			continue
		}
		nodes = append(nodes, crypto.PubKeyFromByte(v.F1.P2pId[:]))
		validators = append(validators, &chaintypes.Validator{
			NodeID:      v.F0,
			P2pId:       *crypto.PubKeyFromByte(v.F1.P2pId[:]),
			ValidatorId: *crypto.PubKeyFromByte(v.F1.ValidatorId[:]),
		})
	}

	return validators, nodes, nil
}

func (c *Contract) GetValidatorList() ([]*chaintypes.Validator, error) {
	dsecrets, _, err := c.subnet.QueryValidators(chain.DefaultParamWithOrigin(types.AccountID(c.signer.AccountID())))
	if err != nil {
		return nil, err
	}

	validators := make([]*chaintypes.Validator, 0, len(*dsecrets))
	for _, v := range *dsecrets {
		validators = append(validators, &chaintypes.Validator{
			NodeID:         uint64(v.F0),
			P2pId:          *crypto.PubKeyFromByte(v.F1.P2pId[:]),
			ValidatorId:    *crypto.PubKeyFromByte(v.F1.ValidatorId[:]),
			ValidatorIdBLS: *crypto.PubKeyFromBLS12381Byte(v.F1.Bls[:]),
		})
	}

	return validators, nil
}

// epoch
func (c *Contract) GetEpoch() (uint32, uint32, uint32, uint32, crypto.PubKey, error) {
	d, _, err := c.subnet.QueryEpochInfo(chain.DefaultParamWithOrigin(types.AccountID(c.signer.AccountID())))
	if err != nil {
		return 0, 0, 0, 0, crypto.PubKey{}, err
	}

	return d.Epoch, d.EpochSlot, d.LastEpochBlock, d.Now, *crypto.PubKeyFromByte(d.TeeChainPub[:]), nil
}

// code versions
func (c *Contract) GetCodeVersions() ([]*chaintypes.CodeVersion, error) {
	versions, _, err := c.subnet.QueryCodeVersions(maxQueryLimit, chain.DefaultParamWithOrigin(types.AccountID(c.signer.AccountID())))
	if err != nil {
		return nil, err
	}

	out := make([]*chaintypes.CodeVersion, 0, len(*versions))
	for _, v := range *versions {
		out = append(out, &chaintypes.CodeVersion{
			Signer:    v.F1.Signer,
			Signature: v.F1.Signature,
		})
	}
	return out, nil
}

// go to new epoch
func (c *Contract) SetNewEpoch(nodeId uint64) error {
	return c.subnet.ExecSetNextEpoch(nodeId, chain.ExecParams{
		Signer:    c.signer,
		PayAmount: types.NewU128(*big.NewInt(0)),
	})
}

func (c *Contract) TxCallOfSetNextEpoch(nodeId uint64, signer crypto.PubKey) (*chaintypes.ChainCall, error) {
	call, err := c.subnet.CallOfSetNextEpoch(nodeId, chain.DryRunParams{
		Origin:    types.AccountID(signer.AccountID()),
		PayAmount: types.NewU128(*big.NewInt(0)),
	})
	if err != nil {
		return nil, err
	}
	return &chaintypes.ChainCall{Substrate: *call}, nil
}

func (c *Contract) GetNextEpochValidatorList() ([]*chaintypes.Validator, error) {
	dsecrets, _, err := c.subnet.QueryNextEpochValidators(chain.DefaultParamWithOrigin(types.AccountID(c.signer.AccountID())))
	if err != nil {
		return nil, err
	}

	validators := make([]*chaintypes.Validator, 0, len(dsecrets.V))
	for _, v := range dsecrets.V {
		validators = append(validators, &chaintypes.Validator{
			NodeID:         v.F0,
			P2pId:          *crypto.PubKeyFromByte(v.F1.P2pId[:]),
			ValidatorId:    *crypto.PubKeyFromByte(v.F1.ValidatorId[:]),
			ValidatorIdBLS: *crypto.PubKeyFromBLS12381Byte(v.F1.Bls[:]),
		})
	}

	return validators, nil
}
