package proxy_reenc

// Provider key 客户端门限加密跨语言兼容性测试。
//
// 验证 dapp 的 TS 实现（apps/dapp/src/shared/lib/providerKey.ts，ElGamal over
// edwards25519 + Embed）产出的密文，能被本包的门限解密路径正确解出明文：
//
//	TS encryptSecret(dkgPub, plaintext) → (encCmt, encScrt)
//	Go: reencrypt(每份额) → RecoverCommit → DecryptSecret → plaintext
//
// 运行方式（需要 node + dapp 仓库在相邻目录）：
//
//	go test ./pkg/proxy-reenc/ -run TestProviderKeyTSEncryptDecrypt -v
//
// 可用 PROVIDERKEY_TS_SCRIPT 环境变量指定 TS 脚本路径。node 或脚本缺失时自动 skip。

import (
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.dedis.ch/kyber/v4"
	"go.dedis.ch/kyber/v4/share"
	"go.dedis.ch/kyber/v4/suites"
)

type tsCipher struct {
	EncCmt  string   `json:"encCmt"`
	EncScrt []string `json:"encScrt"`
}

// locateTSScript 返回 dapp 侧加密脚本路径；找不到则 skip。
func locateTSScript(t *testing.T) string {
	if p := os.Getenv("PROVIDERKEY_TS_SCRIPT"); p != "" {
		if _, err := os.Stat(p); err == nil {
			return p
		}
		t.Fatalf("PROVIDERKEY_TS_SCRIPT=%s not found", p)
	}
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Skip("cannot locate test file")
	}
	// thisFile = <apps>/tee-node/pkg/proxy-reenc/<this file>
	appsDir := filepath.Dir(filepath.Dir(filepath.Dir(filepath.Dir(thisFile))))
	script := filepath.Join(appsDir, "dapp", "hack", "providerkey-encrypt.ts")
	if _, err := os.Stat(script); err != nil {
		t.Skipf("TS encrypt script not found: %s (set PROVIDERKEY_TS_SCRIPT)", script)
	}
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not available")
	}
	return script
}

// tsEncrypt 调用 dapp TS 脚本加密，返回 kyber 点。
func tsEncrypt(t *testing.T, script string, suite suites.Suite, dkgPub kyber.Point, plaintext []byte) (kyber.Point, []kyber.Point) {
	dkgPubHex := hex.EncodeToString(mustMarshal(t, dkgPub))
	ptHex := hex.EncodeToString(plaintext)

	cmd := exec.Command("node", script, dkgPubHex, ptHex)
	out, err := cmd.Output()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			t.Fatalf("TS encrypt failed: %v\nstderr: %s", err, ee.Stderr)
		}
		t.Fatalf("TS encrypt: %v", err)
	}

	var c tsCipher
	if err := json.Unmarshal(out, &c); err != nil {
		t.Fatalf("parse TS output: %v (raw=%s)", err, out)
	}

	encCmt := suite.Point()
	require.NoError(t, encCmt.UnmarshalBinary(mustHex(t, c.EncCmt)), "unmarshal encCmt")

	encScrt := make([]kyber.Point, 0, len(c.EncScrt))
	for _, s := range c.EncScrt {
		p := suite.Point()
		require.NoError(t, p.UnmarshalBinary(mustHex(t, s)), "unmarshal encScrt")
		encScrt = append(encScrt, p)
	}
	return encCmt, encScrt
}

func mustMarshal(t *testing.T, p kyber.Point) []byte {
	b, err := p.MarshalBinary()
	require.NoError(t, err)
	return b
}

func mustHex(t *testing.T, s string) []byte {
	s = strings.TrimPrefix(s, "0x")
	b, err := hex.DecodeString(s)
	require.NoError(t, err)
	return b
}

// TestProviderKeyTSEncryptDecrypt 覆盖多种明文长度（含跨 29 字节分段边界）。
func TestProviderKeyTSEncryptDecrypt(t *testing.T) {
	script := locateTSScript(t)

	suite, priPoly, pubPoly, dkgCommit, clientPriv, clientPub, _ := setupReencTest(t)
	const n, th = 5, 3

	plaintexts := [][]byte{
		[]byte("k"),                                       // 1 字节
		[]byte(strings.Repeat("a", 29)),                   // 恰好一段
		[]byte(strings.Repeat("b", 30)),                   // 一段 + 1
		[]byte("sk-ant-test-0123456789abcdef-longer-key"), // 多段
		[]byte(strings.Repeat("c", 100)),                  // 4 段
	}

	for _, plaintext := range plaintexts {
		t.Run("len_"+itoa(len(plaintext)), func(t *testing.T) {
			encCmt, encScrt := tsEncrypt(t, script, suite, dkgCommit, plaintext)

			// 门限重加密 + 恢复 xncCmt
			var pubShares []*share.PubShare
			for idx := 0; idx < n; idx++ {
				dkgSki := priPoly.Eval(uint32(idx)).V
				dkgCmt := pubPoly.Eval(uint32(idx)).V
				xncSki, chlgi, proofi, err := reencrypt(suite, dkgSki, clientPub, encCmt)
				require.NoErrorf(t, err, "reencrypt share %d", idx)
				require.NoErrorf(t, verify(suite, clientPub, encCmt, xncSki, chlgi, proofi, dkgCmt), "verify share %d", idx)
				pubShares = append(pubShares, &share.PubShare{I: uint32(idx), V: xncSki})
			}
			xncCmt, err := share.RecoverCommit(suite, pubShares, uint32(th), uint32(n))
			require.NoError(t, err, "recover commit")

			scrt, err := DecryptSecret(suite, encScrt, dkgCommit, xncCmt, clientPriv)
			require.NoError(t, err, "decrypt secret")
			require.Equal(t, plaintext, scrt, "plaintext mismatch (len=%d)", len(plaintext))
		})
	}
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var b []byte
	for i > 0 {
		b = append([]byte{byte('0' + i%10)}, b...)
		i /= 10
	}
	return string(b)
}
