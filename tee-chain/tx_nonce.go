package teechain

import (
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/cockroachdb/pebble"
	dbstore "github.com/computeflux/tee-provider/pkg/storage"
	"github.com/wetee-dao/ink.go"
)

const callerNoncePrefix = "_contract___nonce"

func GetNodeNextNonce(node ink.SignerType) uint64 {
	return GetNextCallerNonce(node.Public(), 0)
}

// GetNextCallerNonce 返回下一个可用 nonce（只读，不写 DB）。
// DB 仅在 FinalizeTx 成功提交时通过 txn 更新。
func GetNextCallerNonce(caller []byte, callerType uint32) uint64 {
	key := GetCallerNonceKey(caller, callerType)
	bt, err := dbstore.SECRET_DB.GetFromByteKey([]byte(key))
	// 长度不足 8 字节视为无效数据，避免 binary.BigEndian.Uint64 panic（CheckTx 路径）
	if err != nil || len(bt) < 8 {
		return 1
	}
	return binary.BigEndian.Uint64(bt) + 1
}

func TxnGetCurrentCallerNonce(txn *dbstore.Txn, caller []byte, callerType uint32) (uint64, error) {
	key := GetCallerNonceKey(caller, callerType)
	bt, err := txn.Get([]byte(key))
	if err != nil {
		if errors.Is(err, pebble.ErrNotFound) {
			return 0, nil
		}
		return 0, err
	}
	if len(bt) < 8 {
		return 0, nil
	}
	return binary.BigEndian.Uint64(bt), nil
}

func TxnSetCallerNonce(txn *dbstore.Txn, caller []byte, callerType uint32, nonce uint64) error {
	key := GetCallerNonceKey(caller, callerType)
	return txn.Set([]byte(key), uint64BigEndian(nonce))
}

func GetCallerNonceKey(caller []byte, callerType uint32) string {
	return fmt.Sprintf("%s:%d:%x", callerNoncePrefix, callerType, caller)
}

// GetCallerNonceKeyPrefix 返回 nonce 键的公共前缀（含分隔符），供按前缀遍历使用。
func GetCallerNonceKeyPrefix() string {
	return callerNoncePrefix + ":"
}

func uint64BigEndian(v uint64) []byte {
	b := make([]byte, 8)
	binary.BigEndian.PutUint64(b, v)
	return b
}
