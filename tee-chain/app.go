package teechain

import (
	"errors"
	"fmt"

	"github.com/cockroachdb/pebble"
	dbstore "github.com/computeflux/tee-provider/pkg/storage"
)

type AppState struct {
	Size           int64
	Height         int64
	RuntimeVersion uint32
	// StateRoot is the blake2b-256 root of the consensus state trie after the
	// last committed block. It is always enforced as the ABCI AppHash.
	StateRoot []byte `json:"state_root,omitempty"`
}

// stateKey is the app-state DB key, defined in pkg/storage so the block
// transaction layer can reference it.
var stateKey = dbstore.AppStateKey

// Hash 是 ABCI AppHash：共识状态 Trie 的 blake2b-256 根，必须恰好 32 字节。
// 全新链（创世起每个块都走 FinalizeBlock 的 Trie 集成）永远有根；无根属于
// 集成 bug，直接 fail-fast，不保留旧链的 8 字节 varint(Size) 历史哈希兼容路径。
func (s AppState) Hash() []byte {
	if len(s.StateRoot) != 32 {
		panic(fmt.Sprintf("app state has no 32-byte state root (len=%d): state trie integration broken", len(s.StateRoot)))
	}
	return s.StateRoot
}

func loadAppState() (AppState, error) {
	state, err := dbstore.DBGetJson[AppState](dbstore.SECRET_DB, "", stateKey)
	if err != nil && !errors.Is(err, pebble.ErrNotFound) {
		return AppState{}, err
	}

	if state == nil {
		state = &AppState{}
	}

	return *state, nil
}

// saveAppState is used by genesis init paths that run outside the block
// transaction; Commit() persists AppState through the block batch instead.
func saveAppState(state *AppState) error {
	return dbstore.DBSetJson(dbstore.SECRET_DB, "", stateKey, state)
}
