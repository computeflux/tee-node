// Package podsecret 是旧版 Pod 秘密上传/加密/门限重加密的 P2P 服务
// （从 tee-chain 迁出；当前业务暂未使用，保留实现，不删除）。
//
// P2P 订阅仍由 tee-chain 的 "secret" 主题分发到本包的 HandleSecretBox
// （通过 tee-chain.RegisterSecretBoxHandler 注册）。
package podsecret

import (
	"fmt"
	"sync"
	"time"

	"github.com/centrifuge/go-substrate-rpc-client/v4/types"
	"github.com/pkg/errors"
	"go.dedis.ch/kyber/v4/share"
	"go.dedis.ch/kyber/v4/suites"

	"github.com/computeflux/tee-provider/pkg/chains"
	"github.com/computeflux/tee-provider/pkg/crypto"
	"github.com/computeflux/tee-provider/pkg/model"
	proxy_reenc "github.com/computeflux/tee-provider/pkg/proxy-reenc"
	"github.com/computeflux/tee-provider/pkg/util"
	teechain "github.com/computeflux/tee-provider/tee-chain"
)

// PreRecerve is the channel to receive DecryptShares
var preRecerve map[uint64]chan *model.DecryptSharesResp = make(map[uint64]chan *model.DecryptSharesResp)
var preRecerveMu sync.RWMutex

// HandleSecretBox 处理旧版 Pod 秘密相关的 P2P 消息（Req / SharesResp）。
// 返回 handled=false 表示不是本包负责的 payload（交给其它注册处理器）。
func HandleSecretBox(chain *teechain.TeeChain, mbox *model.SecretBox) (bool, error) {
	switch msg := mbox.Payload.(type) {
	case *model.SecretBox_Req:
		return true, HandleReencryptReq(chain, msg.Req, mbox.From)
	case *model.SecretBox_SharesResp:
		return true, VerifyReencryptResp(chain, msg.SharesResp)
	default:
		return false, nil
	}
}

// parseH160 将字节转换为 H160，长度不是 20 时返回错误。
// types.H160([]byte) 是数组转换，长度不匹配会 panic，而 NameSpace 来自不可信请求方（API/P2P）。
func parseH160(b []byte) (types.H160, error) {
	if len(b) != 20 {
		return types.H160{}, fmt.Errorf("invalid H160 length: %d", len(b))
	}
	return types.H160(b), nil
}

// BroadcastReencryptReq 向全体验证者广播旧版 Pod 秘密重加密请求并汇聚结果
// （当前业务暂未使用，保留实现）。
func BroadcastReencryptReq(chain *teechain.TeeChain, req *model.PodStart) (*model.DecryptResp, error) {
	suite := suites.MustFind("Ed25519")
	validators, err := chains.MainChain.GetValidatorList()
	if err != nil {
		return nil, fmt.Errorf("get validator list: %w", err)
	}
	threshold := len(validators)*2/3 + 1
	validatorP2Pkeys := make([]*crypto.PubKey, 0, len(validators))
	for _, v := range validators {
		validatorP2Pkeys = append(validatorP2Pkeys, &v.P2pId)
	}

	// 初始化重新加密回复
	preRecerveMu.Lock()
	preRecerve[req.Id] = make(chan *model.DecryptSharesResp, len(validators))
	preRecerveMu.Unlock()

	// send decrypt secret request to all nodes
	dshares := make([]*model.DecryptSharesResp, 0, threshold)
	err = chain.P2PSend(&model.PeerMsg{
		To: model.SendToNodes(validatorP2Pkeys),
		Payload: &model.PeerMsg_SecretBox{
			SecretBox: &model.SecretBox{
				Payload: &model.SecretBox_Req{Req: req},
			},
		},
	})
	if err != nil {
		return nil, fmt.Errorf("send decrypt secret: %w", err)
	}

	// 收集至少达到阈值数量的节点响应
	var timeoutErr error
collect:
	for range threshold {
		preRecerveMu.RLock()
		ch, ok := preRecerve[req.Id]
		preRecerveMu.RUnlock()
		if !ok {
			return nil, fmt.Errorf("preRecerve channel not found for req %d", req.Id)
		}
		select {
		case d := <-ch:
			if d.Error != nil {
				timeoutErr = fmt.Errorf("%s", "HandleDecryptSecret error: "+string(d.Error))
				break collect
			}
			dshares = append(dshares, d)
		case <-time.After(30 * time.Second):
			util.LogError("BroadcastDecryptSecret", "Timeout receiving from channel")
			timeoutErr = fmt.Errorf("timeout receiving from channel")
			break collect
		}
	}
	// drain remaining messages and clean up channel to avoid goroutine leaks
	preRecerveMu.Lock()
	ch := preRecerve[req.Id]
	delete(preRecerve, req.Id)
	preRecerveMu.Unlock()
	if ch != nil {
		for {
			select {
			case <-ch:
			default:
				goto drained
			}
		}
	drained:
	}
	if timeoutErr != nil {
		return nil, timeoutErr
	}

	nameSpace, err := parseH160(req.NameSpace)
	if err != nil {
		return nil, fmt.Errorf("invalid namespace: %w", err)
	}
	dkgPubKey, err := chain.GetDkgPubkey()
	if err != nil {
		return nil, fmt.Errorf("get dkg pubkey: %w", err)
	}

	// shares 收集解密后的份额
	secretShares := make(map[uint64][]*share.PubShare)
	diskShares := make(map[uint64][]*share.PubShare)
	for _, d := range dshares {
		for index, s := range d.SecretShares {
			if _, ok := secretShares[uint64(index)]; !ok {
				secretShares[uint64(index)] = make([]*share.PubShare, 0, threshold)
			}

			reply, err := DecodeDecryptShare(s, suite)
			if err != nil {
				return nil, fmt.Errorf("decode decrypt share: %w", err)
			}

			secretShares[uint64(index)] = append(secretShares[uint64(index)], &reply.Share)
		}
		for index, s := range d.DiskShares {
			if _, ok := diskShares[uint64(index)]; !ok {
				diskShares[uint64(index)] = make([]*share.PubShare, 0, threshold)
			}

			reply, err := DecodeDecryptShare(s, suite)
			if err != nil {
				return nil, fmt.Errorf("decode decrypt share: %w", err)
			}

			diskShares[uint64(index)] = append(diskShares[uint64(index)], &reply.Share)
		}
	}

	secrets, err := GetSecrets(nameSpace, req.Secrets)
	if err != nil {
		return nil, fmt.Errorf("get secret: %w", err)
	}
	encodeSecret := make(map[uint64]*model.Secret)
	for index, shares := range secretShares {
		// 从收集的响应中恢复重加密承诺
		xncCmt, err := proxy_reenc.Recover(suite, shares, uint32(threshold), uint32(len(validators)))
		if err != nil {
			return nil, fmt.Errorf("recover reencrypt reply: %s", err)
		}

		bt, err := xncCmt.MarshalBinary()
		if err != nil {
			return nil, fmt.Errorf("marshal xnc cmt: %s", err)
		}

		encodeSecret[index] = &model.Secret{
			EncScrt: secrets[index].RawEncScrt,
			XncCmt:  bt,
		}
	}

	diskKeys, err := GetDiskKeys(nameSpace, req.Disks)
	if err != nil {
		return nil, fmt.Errorf("get diskKeys: %w", err)
	}
	encodeDiskKey := make(map[uint64]*model.Secret)
	for index, shares := range diskShares {
		// 从收集的响应中恢复重加密承诺
		xncCmt, err := proxy_reenc.Recover(suite, shares, uint32(threshold), uint32(len(validators)))
		if err != nil {
			return nil, fmt.Errorf("recover reencrypt reply: %s", err)
		}

		bt, err := xncCmt.MarshalBinary()
		if err != nil {
			return nil, fmt.Errorf("marshal xnc cmt: %s", err)
		}

		encodeDiskKey[index] = &model.Secret{
			EncScrt: diskKeys[index].RawEncScrt,
			XncCmt:  bt,
		}
	}

	return &model.DecryptResp{
		DkgKey:   dkgPubKey.ToBytes(),
		Secrets:  encodeSecret,
		DiskKeys: encodeDiskKey,
	}, nil
}

// HandleReencryptReq 处理旧版 Pod 秘密重加密请求：用本节点 DKG 份额重加密
// 请求中的秘密与 disk key，并经 P2P 回份额。
func HandleReencryptReq(chain *teechain.TeeChain, req *model.PodStart, from string) error {
	if !chain.DKGInitialized() {
		return fmt.Errorf("dkg is nil")
	}

	// 获取重新加密所需的公钥和密文
	clientPubKey := crypto.PubKeyFromByte(req.PubKey)
	if clientPubKey == nil {
		return fmt.Errorf("client pubkey is nil")
	}
	// 获取命名空间
	nameSpace, err := parseH160(req.NameSpace)
	if err != nil {
		return fmt.Errorf("invalid namespace: %w", err)
	}
	// 获取本节点的份额，并进行重新加密操作
	dkgShare, err := chain.DKGShare()
	if err != nil {
		return fmt.Errorf("get dkg share: %w", err)
	}

	// 重加密所有 secret
	secrets, err := GetSecrets(nameSpace, req.Secrets)
	if err != nil {
		return fmt.Errorf("get secret: %w", err)
	}
	secretShares := make(map[uint64]*model.DecryptShare)
	for index, secret := range secrets {
		reply, err := proxy_reenc.Reencrypt(*dkgShare, secret, *clientPubKey)
		if err != nil {
			return fmt.Errorf("reencrypt: %w", err)
		}

		// 编码重新加密的密文份额响应
		eshare, err := EncodeDecryptShare(reply, req.Id)
		if err != nil {
			return fmt.Errorf("encode decrypt share: %w", err)
		}

		// 构建重新加密的密文份额响应
		secretShares[index] = eshare
	}

	// 重加密所有的 disk key
	disKeys, err := GetDiskKeys(nameSpace, req.Disks)
	if err != nil {
		return fmt.Errorf("get diskKeys: %w", err)
	}
	diskShares := make(map[uint64]*model.DecryptShare)
	for index, disKey := range disKeys {
		reply, err := proxy_reenc.Reencrypt(*dkgShare, disKey, *clientPubKey)
		if err != nil {
			return fmt.Errorf("reencrypt: %w", err)
		}

		// 编码重新加密的密文份额响应
		eshare, err := EncodeDecryptShare(reply, req.Id)
		if err != nil {
			return fmt.Errorf("encode decrypt share: %w", err)
		}

		// 构建重新加密的密文份额响应
		diskShares[index] = eshare
	}

	// 发送重新加密的密文份额响应
	formPubKey, err := crypto.PubKeyFromHex(from)
	if err != nil {
		return fmt.Errorf("pubkey from hex: %w", err)
	}
	err = chain.P2PSend(&model.PeerMsg{
		To: model.SendToNode(formPubKey),
		Payload: &model.PeerMsg_SecretBox{
			SecretBox: &model.SecretBox{
				Payload: &model.SecretBox_SharesResp{
					SharesResp: &model.DecryptSharesResp{
						Req:          req,
						SecretShares: secretShares,
						DiskShares:   diskShares,
					},
				},
			},
		},
	})
	if err != nil {
		return errors.Wrap(err, "P2P Send error")
	}

	return nil
}

// VerifyReencryptResp 验证收到的旧版 Pod 秘密重加密回复（NIZK + 承诺一致性）。
func VerifyReencryptResp(chain *teechain.TeeChain, shares *model.DecryptSharesResp) error {
	suite := suites.MustFind("Ed25519")
	if shares == nil || shares.Req == nil {
		return fmt.Errorf("invalid decrypt shares resp: nil req")
	}
	req := shares.Req

	// 获取分布式密钥的份额和多项式承诺
	commits, err := teechain.GetDkgCommits()
	if err != nil {
		return fmt.Errorf("get dkg commits: %w", err)
	}
	poly := share.NewPubPoly(suite, nil, commits.Public)

	// 解析程序的空间
	nameSpace, err := parseH160(req.NameSpace)
	if err != nil {
		return fmt.Errorf("invalid namespace: %w", err)
	}
	// 解析客户端的公钥
	clientPubKey := crypto.PubKeyFromByte(req.PubKey)
	if clientPubKey == nil {
		return fmt.Errorf("client pubkey is nil")
	}

	// 验证所有的重新加密回复
	secrets, err := GetSecrets(nameSpace, req.Secrets)
	if err != nil {
		return fmt.Errorf("get secret: %w", err)
	}
	for index, shareMsg := range shares.SecretShares {
		reply, err := DecodeDecryptShare(shareMsg, suite)
		if err != nil {
			return fmt.Errorf("decode decrypt share: %w", err)
		}

		// 响应方可能发送未请求的索引，此时 secrets[index] 为 nil，
		// proxy_reenc.Verify 内部会解引用 panic，必须先校验
		secret, ok := secrets[index]
		if !ok {
			shares.Error = []byte("Verify error: unexpected secret index")
			return sendReencryptResp(req.Id, shares)
		}

		// 验证重新加密的回复
		err = proxy_reenc.Verify(poly, secret, *clientPubKey, reply)
		if err != nil {
			shares.Error = []byte("Verify error")
			return sendReencryptResp(req.Id, shares)
		}
	}

	diskKeys, err := GetDiskKeys(nameSpace, req.Disks)
	if err != nil {
		return fmt.Errorf("get diskKey: %w", err)
	}
	for index, diskKeyShare := range shares.DiskShares {
		reply, err := DecodeDecryptShare(diskKeyShare, suite)
		if err != nil {
			return fmt.Errorf("decode decrypt share: %w", err)
		}

		diskKey, ok := diskKeys[index]
		if !ok {
			shares.Error = []byte("Verify error: unexpected disk key index")
			return sendReencryptResp(req.Id, shares)
		}

		// 验证重新加密的回复
		err = proxy_reenc.Verify(poly, diskKey, *clientPubKey, reply)
		if err != nil {
			shares.Error = []byte("Verify error")
			return sendReencryptResp(req.Id, shares)
		}
	}

	return sendReencryptResp(req.Id, shares)
}

// sendReencryptResp sends the reencrypt response to the preRecerve channel
// without blocking if the channel has been removed or is full.
func sendReencryptResp(id uint64, shares *model.DecryptSharesResp) error {
	preRecerveMu.RLock()
	ch, ok := preRecerve[id]
	preRecerveMu.RUnlock()
	if !ok {
		return nil // channel already cleaned up
	}
	select {
	case ch <- shares:
		return nil
	default:
		// channel is full or no longer being read
		return nil
	}
}
