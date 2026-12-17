package storage

import (
	"bytes"
	"encoding/json"
	"errors"
	"sort"

	"github.com/cockroachdb/pebble"
	"github.com/computeflux/tee-provider/pkg/model/protoio"
	"github.com/computeflux/tee-provider/tee-chain/runtime/store"
	"google.golang.org/protobuf/proto"
)

type Txn struct {
	in *pebble.Batch

	// trackWrites, when true, records the plaintext write set of this
	// transaction. The consensus state trie uses it to apply exactly the
	// block's writes without re-scanning the whole database.
	trackWrites bool
	writes      map[string]WriteOp
}

// WriteOp is one plaintext mutation captured by a tracked transaction.
// Value is the plaintext (unsealed) value for puts; Delete marks removals.
type WriteOp struct {
	Key    []byte
	Value  []byte
	Delete bool
}

// TrieInternalPrefix is the key prefix for trie persistence data (nodes,
// external values, refcounts). These keys never participate in the consensus
// state root and are not captured by tracked transactions.
const TrieInternalPrefix = "_trie_v1_"

// AppStateKey is the DB key holding the serialized AppState. Commit writes it
// through the block transaction so state, trie nodes and app state commit
// atomically; the key lives outside the consensus state-root scope.
const AppStateKey = "_appstate"

var trieInternalPrefixBytes = []byte(TrieInternalPrefix)

func (db *DB) NewTransaction() *Txn {
	return &Txn{in: db.DB.NewIndexedBatch()}
}

// NewTrackedTransaction is like NewTransaction but also records the plaintext
// write set (see Txn.Writes). Used for the block transaction that computes the
// consensus state root.
func (db *DB) NewTrackedTransaction() *Txn {
	return &Txn{in: db.DB.NewIndexedBatch(), trackWrites: true, writes: make(map[string]WriteOp)}
}

func (txn *Txn) recordWrite(key, value []byte, del bool) {
	if !txn.trackWrites {
		return
	}
	// Trie persistence keys are internal bookkeeping, never consensus state.
	if bytes.HasPrefix(key, trieInternalPrefixBytes) {
		return
	}
	k := string(key)
	op := WriteOp{Key: append([]byte(nil), key...), Delete: del}
	if !del {
		op.Value = append([]byte(nil), value...)
	}
	txn.writes[k] = op
}

// Writes returns the captured plaintext writes, sorted by key. If the
// transaction is not tracked, it returns nil.
func (txn *Txn) Writes() []WriteOp {
	if !txn.trackWrites {
		return nil
	}
	ops := make([]WriteOp, 0, len(txn.writes))
	for _, op := range txn.writes {
		ops = append(ops, op)
	}
	sort.Slice(ops, func(i, j int) bool {
		return bytes.Compare(ops[i].Key, ops[j].Key) < 0
	})
	return ops
}

func (txn *Txn) SetKey(namespace, key string, value []byte) error {
	return txn.Set([]byte(comboKey(namespace, key)), value)
}

func (txn *Txn) GetKey(namespace, key string, value proto.Message) ([]byte, error) {
	return txn.Get([]byte(comboKey(namespace, key)))
}

func (txn *Txn) Set(key, value []byte) error {
	val, err := SECRET_DB.Seal(value)
	if err != nil {
		return err
	}
	if err := txn.in.Set(key, val, pebble.Sync); err != nil {
		return err
	}
	// Only notify after the write succeeded, so observers never see a state
	// that the underlying batch does not contain.
	txn.recordWrite(key, value, false)
	return nil
}

func (txn *Txn) Get(key []byte) ([]byte, error) {
	v, closer, err := txn.in.Get(key)
	if err != nil {
		return nil, err
	}
	// Pebble Batch.Get 返回的 Closer 必须关闭，否则会固定/泄漏内部资源与内存。
	if closer != nil {
		defer closer.Close()
	}

	return SECRET_DB.Unseal(v)
}

// SetInternal writes a value through the same sealer and batch as Set, but
// does not record it in Writes(). It is used for trie persistence keys, which
// must be atomic with the block but must not affect the consensus state root.
func (txn *Txn) SetInternal(key, value []byte) error {
	val, err := SECRET_DB.Seal(value)
	if err != nil {
		return err
	}
	return txn.in.Set(key, val, pebble.Sync)
}

// GetInternal reads and unseals an internal value. A missing key returns
// (nil, nil).
func (txn *Txn) GetInternal(key []byte) ([]byte, error) {
	v, closer, err := txn.in.Get(key)
	if err != nil {
		if errors.Is(err, pebble.ErrNotFound) {
			return nil, nil
		}
		return nil, err
	}
	if closer != nil {
		defer closer.Close()
	}
	return SECRET_DB.Unseal(v)
}

// DeleteInternal deletes an internal value without recording it in Writes().
func (txn *Txn) DeleteInternal(key []byte) error {
	return txn.in.Delete(key, pebble.Sync)
}

func (txn *Txn) ListByPrefix(prefix []byte) ([][]byte, [][]byte, error) {
	iter, err := txn.in.NewIter(&pebble.IterOptions{
		LowerBound: prefix,
		UpperBound: keyUpperBound(prefix),
	})

	if err != nil {
		return nil, nil, err
	}
	defer iter.Close()

	var keys [][]byte
	var list [][]byte
	for iter.First(); iter.Valid(); iter.Next() {
		// iter.Key() 指向内部缓冲区，需深拷贝后再保存
		keyCopy := copyIterKey(iter.Key())

		// 解密数据（深拷贝 value，避免 iter.Next() 覆盖内部缓冲区）
		v := iter.Value()
		valueCopy := make([]byte, len(v))
		copy(valueCopy, v)
		decrypted, err := SECRET_DB.Unseal(valueCopy)
		if err != nil {
			return nil, nil, err
		}

		list = append(list, decrypted)
		keys = append(keys, keyCopy)
	}

	return keys, list, nil
}

// ListByPrefixLimit 带 offset/limit 的 prefix 扫描，返回 key 和 value 列表。
// offset 为跳过的条目数，limit 为最大返回数（0 表示无限制）。
func (txn *Txn) ListByPrefixLimit(prefix []byte, offset, limit uint64) ([][]byte, [][]byte, error) {
	iter, err := txn.in.NewIter(&pebble.IterOptions{
		LowerBound: prefix,
		UpperBound: keyUpperBound(prefix),
	})
	if err != nil {
		return nil, nil, err
	}
	defer iter.Close()

	var keys [][]byte
	var list [][]byte
	var skipped uint64
	for iter.First(); iter.Valid(); iter.Next() {
		if offset > 0 {
			if skipped < offset {
				skipped++
				continue
			}
		}
		if limit > 0 && uint64(len(keys)) >= limit {
			break
		}
		// iter.Key() 指向内部缓冲区，需深拷贝后再保存
		keyCopy := copyIterKey(iter.Key())

		// 解密数据（深拷贝 value，避免 iter.Next() 覆盖内部缓冲区）
		v := iter.Value()
		valueCopy := make([]byte, len(v))
		copy(valueCopy, v)
		decrypted, err := SECRET_DB.Unseal(valueCopy)
		if err != nil {
			return nil, nil, err
		}
		list = append(list, decrypted)
		keys = append(keys, keyCopy)
	}
	return keys, list, nil
}

func (txn *Txn) Delete(key []byte) error {
	if err := txn.in.Delete(key, pebble.Sync); err != nil {
		return err
	}
	txn.recordWrite(key, nil, true)
	return nil
}

func (txn *Txn) DeletekeysByPrefix(prefix []byte) error {
	iter, err := txn.in.NewIter(&pebble.IterOptions{
		LowerBound: prefix,
		UpperBound: keyUpperBound(prefix),
	})
	if err != nil {
		return err
	}
	defer iter.Close()

	for iter.First(); iter.Valid(); iter.Next() {
		if err := txn.Delete(iter.Key()); err != nil {
			return err
		}
	}

	return nil
}

func TxnGetJson[T any](txn *Txn, key []byte) (*T, error) {
	v, err := txn.Get(key)
	if err != nil {
		if errors.Is(err, pebble.ErrNotFound) {
			return nil, nil
		}
		return nil, err
	}

	if len(v) == 0 {
		return new(T), nil
	}

	val := new(T)
	err = json.Unmarshal(v, val)

	return val, err
}

func TxnSetJson[T any](txn *Txn, key []byte, val *T) error {
	bt, err := json.Marshal(val)
	if err != nil {
		return err
	}

	// fmt.Println("set", key, string(bt))
	return txn.Set(key, bt)
}

func TxnGetProtoMessageList[T any](txn *Txn, key []byte) (list []*T, err error) {
	iter, err := txn.in.NewIter(&pebble.IterOptions{
		LowerBound: key,
		UpperBound: keyUpperBound(key),
	})
	if err != nil {
		return nil, err
	}
	defer iter.Close()

	for iter.First(); iter.Valid(); iter.Next() {
		v := iter.Value()
		value, err := SECRET_DB.Unseal(v)
		if err != nil {
			return nil, err
		}

		val := new(T)
		err = protoio.Unmarshal(value, val)
		if err == nil {
			list = append(list, val)
		}
	}

	return
}

func TxnGetProtoMessage[T any](txn *Txn, key []byte) (*T, error) {
	v, err := txn.Get(key)
	if err != nil {
		if errors.Is(err, pebble.ErrNotFound) {
			return nil, nil
		}
		return nil, err
	}

	if len(v) == 0 {
		return nil, nil
	}

	val := new(T)
	err = protoio.Unmarshal(v, val)
	return val, err
}

func TxnSetProtoMessage[T protoio.VTMarshaler](txn *Txn, key []byte, value T) error {
	buf := new(bytes.Buffer)
	err := protoio.WriteMessage(value, buf)
	if err != nil {
		return err
	}
	return txn.Set(key, buf.Bytes())
}

func TxnSetCodec[T any](txn store.StoreTx, namespace, key string, val T) error {
	bt, err := store.ScaleEncode(val)
	if err != nil {
		return err
	}

	return txn.Set([]byte(comboKey(namespace, key)), bt)
}

func TxnGetCodec[T any](txn store.StoreTx, namespace, key string) (*T, error) {
	bt, err := txn.Get([]byte(comboKey(namespace, key)))
	if err != nil {
		if errors.Is(err, pebble.ErrNotFound) {
			return nil, nil
		}
		return nil, err
	}

	val := new(T)
	err = store.ScaleDecode(val, bt)
	return val, err
}

func (txn *Txn) NewIter(opts *pebble.IterOptions) (*pebble.Iterator, error) {
	return txn.in.NewIter(opts)
}

func (txn *Txn) Rollback() error {
	return txn.in.Close()
}

func (txn *Txn) Commit() error {
	err := txn.in.Commit(pebble.Sync)
	// Pebble Batch.Commit 不会释放 batch 资源；提交后必须 Close（归还池/释放内存）。
	// 调用方普遍 defer txn.Rollback()，Pebble 的 Batch.Close 重复调用是安全的。
	_ = txn.in.Close()
	return err
}

func (txn *Txn) Count() uint32 {
	return txn.in.Count()
}
