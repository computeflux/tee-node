// Package podsecret 的本地秘密存储（从 tee-chain 迁出；旧版 Pod 秘密，保留实现）。
package podsecret

import (
	"bytes"
	"fmt"
	"strconv"
	"strings"

	"github.com/centrifuge/go-substrate-rpc-client/v4/types"
	teecrypto "github.com/computeflux/tee-provider/pkg/crypto"
	"github.com/computeflux/tee-provider/pkg/model"
	"github.com/computeflux/tee-provider/pkg/model/protoio"
	proxy_reenc "github.com/computeflux/tee-provider/pkg/proxy-reenc"
	dbstore "github.com/computeflux/tee-provider/pkg/storage"
	store "github.com/computeflux/tee-provider/pkg/storage"
	teechain "github.com/computeflux/tee-provider/tee-chain"
	"go.dedis.ch/kyber/v4/suites"
)

const (
	SecretSpace = "secret"
	DiskSpace   = "disk"
)

// Encrypt 用当前 DKG 群公钥门限加密数据，返回 protobuf 编码的 SecretStore 字节。
func Encrypt(chain *teechain.TeeChain, data []byte) ([]byte, error) {
	// 获取DKG的公钥，用于加密过程
	suite := suites.MustFind("Ed25519")
	dkgPubKey, err := chain.GetDkgPubkey()
	if err != nil {
		return nil, fmt.Errorf("get dkg pubkey: %w", err)
	}
	dkgPub := teecrypto.PubKeyFromByte(dkgPubKey.ToBytes())

	// 加密秘密环境变量
	encCmt, encScrt := proxy_reenc.EncryptSecret(suite, dkgPub.Point(), data)

	// 将加密的承诺（encCmt）转换为字节切片格式
	rawEncCmt, err := encCmt.MarshalBinary()
	if err != nil {
		return nil, fmt.Errorf("marshal encCmt: %s", err)
	}

	// 将加密的秘密（encScrt）转换为字节切片格式
	rawEncScrt := make([][]byte, len(encScrt))
	for i, encScrti := range encScrt {
		rawEncScrti, err := encScrti.MarshalBinary()
		if err != nil {
			return nil, fmt.Errorf("marshal encScrt: %s", err)
		}
		rawEncScrt[i] = rawEncScrti
	}

	// save to db
	secretStore := &model.SecretStore{
		RawEncCmt:  rawEncCmt,
		RawEncScrt: rawEncScrt,
	}

	buf := new(bytes.Buffer)
	protoio.WriteMessage(secretStore, buf)

	return buf.Bytes(), nil
}

// SaveSecret 写入一条秘密记录。
func SaveSecret(user types.H160, index uint64, data []byte, txn *store.Txn) error {
	return txn.Set(store.ComboNamespaceKey(SecretSpace, user.Hex()+"_"+fmt.Sprint(index)), data)
}

// GetSecrets 按索引读取秘密记录。
func GetSecrets(user types.H160, indexs []uint64) (map[uint64]*model.SecretStore, error) {
	list, keys, err := dbstore.DBGetProtoMessageList[model.SecretStore](dbstore.SECRET_DB, SecretSpace, user.Hex())
	if err != nil {
		return nil, err
	}

	ids := make(map[uint64]*model.SecretStore)
	for _, index := range indexs {
		ids[index] = new(model.SecretStore)
	}

	for i, key := range keys {
		parts := strings.Split(string(key), "_")
		if len(parts) < 3 {
			return nil, fmt.Errorf("invalid key format: %s", string(key))
		}
		k := parts[2]
		index, err := strconv.ParseUint(k, 10, 64)
		if err != nil {
			return nil, err
		}

		if _, ok := ids[index]; ok {
			ids[index] = list[i]
		}
	}

	return ids, nil
}

// SaveDiskKey 写入一条 disk key 记录。
func SaveDiskKey(user types.H160, index uint64, data []byte, txn *store.Txn) error {
	return txn.Set(store.ComboNamespaceKey(DiskSpace, user.Hex()+"_"+fmt.Sprint(index)), data)
}

// GetDiskKeys 按索引读取 disk key 记录。
func GetDiskKeys(user types.H160, indexs []uint64) (map[uint64]*model.SecretStore, error) {
	list, keys, err := dbstore.DBGetProtoMessageList[model.SecretStore](dbstore.SECRET_DB, DiskSpace, user.Hex())
	if err != nil {
		return nil, err
	}

	ids := make(map[uint64]*model.SecretStore)
	for _, index := range indexs {
		ids[index] = new(model.SecretStore)
	}

	for i, key := range keys {
		parts := strings.Split(string(key), "_")
		if len(parts) < 3 {
			return nil, fmt.Errorf("invalid key format: %s", string(key))
		}
		k := parts[2]
		index, err := strconv.ParseUint(k, 10, 64)
		if err != nil {
			return nil, err
		}

		if _, ok := ids[index]; ok {
			ids[index] = list[i]
		}
	}

	return ids, nil
}
