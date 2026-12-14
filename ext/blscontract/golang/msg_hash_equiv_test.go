package blscontract

import (
	"encoding/hex"
	"encoding/json"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"
)

// M1 assertion (docs/base-integration-plan.md): the production Go signing path's
// msg-hash rules must match, byte for byte, the canonical Solidity encodings
// recorded in vectors.json (nonce 升级后):
//   - submit:      keccak256(abi.encode(uint256 nonce, bytes data))
//   - batchSubmit: keccak256(abi.encode(uint256 nonce, bytes[] datas))
// These are exactly the rules SignAndSubmit / BatchCall (encodeNonceMessage,
// pkg/chains/evm/extrinsic.go) and BLSSignEIP2537/hashToG1BLS12381
// (pkg/dkg/dss_bls12381.go) implement.

type vectorEntry struct {
	Name            string   `json:"name"`
	Signers         []int    `json:"signers"`
	Nonce           string   `json:"nonce"`
	TargetCalldatas []string `json:"targetCalldatas"`
	MsgHash         string   `json:"msgHash"`
	HmG1            string   `json:"hmG1"`
	AggPubkey       string   `json:"aggPubkey"`
	Signature       string   `json:"signature"`
	NegSig          string   `json:"negSig"`
}

type vectorsFile struct {
	Vectors []vectorEntry `json:"vectors"`
}

func loadCommittedVectors(t *testing.T) []vectorEntry {
	t.Helper()
	path := os.Getenv("BLS_VECTORS_FILE")
	if path == "" {
		path = filepath.Join("..", "vectors", "vectors.json")
	}
	b, err := os.ReadFile(path)
	require.NoError(t, err, "read committed vectors.json")
	var f vectorsFile
	require.NoError(t, json.Unmarshal(b, &f))
	require.NotEmpty(t, f.Vectors)
	return f.Vectors
}

func mustHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(strings.TrimPrefix(s, "0x"))
	require.NoError(t, err)
	return b
}

func TestMsgHashRulesMatchVectors(t *testing.T) {
	vectors := loadCommittedVectors(t)
	bytesArrType, err := abi.NewType("bytes[]", "", nil)
	require.NoError(t, err)

	for _, v := range vectors {
		datas := make([][]byte, len(v.TargetCalldatas))
		for i, d := range v.TargetCalldatas {
			datas[i] = mustHex(t, d)
		}
		want := mustHex(t, v.MsgHash)

		nonce, ok := new(big.Int).SetString(v.Nonce, 10)
		require.True(t, ok, "%s: valid nonce %q", v.Name, v.Nonce)

		if len(datas) == 1 {
			// submit rule: abi.encode(uint256 nonce, bytes data)
			// (SignAndSubmit signs call.EVM.Data; hashToG1BLS12381 maps keccak256(msg)).
			packed, err := abi.Arguments{{Type: uint256Type}, {Type: bytesType}}.Pack(nonce, datas[0])
			require.NoError(t, err, v.Name)
			require.Equal(t, want, crypto.Keccak256(packed),
				"%s: submit msgHash rule must equal keccak256(abi.encode(nonce, data))", v.Name)
			continue
		}

		// batchSubmit rule: abi.encode(uint256 nonce, bytes[] datas)
		// — exactly what encodeNonceMessage builds (BatchCall / SignAndSubmit).
		packed, err := abi.Arguments{{Type: uint256Type}, {Type: bytesArrType}}.Pack(nonce, datas)
		require.NoError(t, err, v.Name)
		require.Equal(t, want, crypto.Keccak256(packed),
			"%s: batchSubmit msgHash rule must equal vectors msgHash", v.Name)

		// generators self-consistency: packDynamicBytesArray == go-ethereum abi Pack
		// (与 nonce 无关的编码自检)
		oldPacked, err := abi.Arguments{{Type: bytesArrType}}.Pack(datas)
		require.NoError(t, err, v.Name)
		require.Equal(t, packDynamicBytesArray(datas), oldPacked,
			"%s: generator encoding must equal abi.Arguments(bytes[]).Pack", v.Name)
	}
}
