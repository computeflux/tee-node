package teechain

import (
	"crypto/sha256"
	"testing"
)

func TestPendingTxRegistry(t *testing.T) {
	tx := []byte("hello-tx-bytes")
	hash := sha256.Sum256(tx)

	if IsPendingTxHash(hash[:]) {
		t.Fatal("empty registry should not report pending")
	}

	RecordPendingTx(tx)
	if !IsPendingTxHash(hash[:]) {
		t.Fatal("recorded tx should report pending")
	}
	if IsPendingTxHash([]byte("some-other-hash")) {
		t.Fatal("unknown hash should not report pending")
	}

	RemovePendingTxs([][]byte{tx})
	if IsPendingTxHash(hash[:]) {
		t.Fatal("removed tx should not report pending")
	}

	// 幂等：重复移除不 panic、不误删
	RemovePendingTxs(nil)
	RecordPendingTx(tx)
	RemovePendingTxs([][]byte{tx, []byte("another")})
	if IsPendingTxHash(hash[:]) {
		t.Fatal("tx should be removed after RemovePendingTxs")
	}
}
