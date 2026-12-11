// Command runtimeupgrade 提交 gov.RuntimeUpgrade 升级交易：把 (版本, 代码指纹,
// wasm, desc) 写入链上 runtime_meta_<v>。
//
// 代码指纹契约（与 pkg/util/contractver.go 钉扎同一套指纹）：
//   - 上传前门禁：工作区 --module-dir 下的合约源码必须与
//     contract_version_pin.json（NativeVersion + sha256 源码指纹）一致，
//     否则拒绝提交——杜绝“代码改了但版本/钉扎没更新”的产物上链。
//   - 链上登记：sha256 源码指纹写入升级交易的 CodeHash 字段，每个版本因此
//     永久绑定产生它的源码树；所传 wasm 字节的 sha256 追加到 desc 备查。
//   - 成功后回读：交易落块后重新查 gov.runtime_meta(version) 比对 CodeHash，
//     不一致则非零退出（交易已上链，需立即排查）。
//
// 同一指纹在三处强制：hack/build.sh / go test（pin 门禁）、本工具（上传门禁 +
// 链上登记 + 回读）——“升级成功”那一刻，链上指纹才是真指纹。
package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/tls"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"go/ast"
	"go/parser"
	"go/token"

	"github.com/ethereum/go-ethereum/common"
	ethcrypto "github.com/ethereum/go-ethereum/crypto"

	"github.com/computeflux/tee-provider/pkg/model"
	"github.com/computeflux/tee-provider/pkg/util"

	"golang.org/x/crypto/pbkdf2"
)

const (
	callerType             = uint32(2)
	contractName           = "gov"
	methodName             = "runtime_upgrade"
	runtimeUpgradeSelector = 0xa4771d9e
	pollingTimeout         = 60 * time.Second
)

func httpClient() *http.Client {
	return &http.Client{Transport: &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
	}}
}

func main() {
	wasmPath := flag.String("wasm", os.Getenv("WASM_PATH"), "path to runtime.wasm")
	desc := flag.String("desc", os.Getenv("UPGRADE_DESC"), "upgrade description")
	versionSrc := flag.String("version-src", envOr("NATIVE_VERSION_SRC", "tee-chain/runtime/module/call.go"), "path containing const NativeVersion")
	moduleDir := flag.String("module-dir", "", "contract source dir whose fingerprint is uploaded (default: directory of --version-src)")
	gqlURL := flag.String("gql", envOr("TEE_NODE_GQL", "https://xiaobai.asyou.me:30118"), "GraphQL base URL")
	mnemonic := flag.String("mnemonic", os.Getenv("SUDO_MNEMONIC"), "BIP39 mnemonic")
	wait := flag.Bool("wait", true, "poll tx_detail until committed")
	flag.Parse()

	if *mnemonic == "" {
		die("--mnemonic or SUDO_MNEMONIC required")
	}

	priv, addr, err := deriveBIP44(*mnemonic)
	if err != nil {
		die("derive key: %v", err)
	}
	caller := "0x" + hex.EncodeToString(ethcrypto.CompressPubkey(&priv.PublicKey))
	fmt.Printf("pubkey:   %s\n", caller)
	fmt.Printf("address:  %s\n", addr.Hex())
	pubkey := addr.Hex()

	if *wasmPath == "" {
		die("--wasm or WASM_PATH required")
	}
	wasm, err := os.ReadFile(*wasmPath)
	if err != nil {
		die("read wasm: %v", err)
	}
	fmt.Printf("wasm:     %s (%d bytes)\n", *wasmPath, len(wasm))

	gql := strings.TrimRight(*gqlURL, "/") + "/gql"

	ver, err := readNativeVersion(*versionSrc)
	if err != nil {
		die("read NativeVersion: %v", err)
	}
	fmt.Printf("native:   %d (from %s)\n", ver, *versionSrc)

	// ── 代码指纹：上传前门禁 + 随 wasm 上链登记 ─────────────
	modDir := *moduleDir
	if modDir == "" {
		modDir = filepath.Dir(*versionSrc)
	}
	pinPath := filepath.Join(modDir, util.PinFileName)
	if err := util.Check(pinPath, modDir, ver); err != nil {
		die("contract version pin check failed — refusing to upload:\n%v", err)
	}
	fingerprintHex, err := util.ComputeHash(modDir)
	if err != nil {
		die("compute contract fingerprint: %v", err)
	}
	fingerprint, err := hex.DecodeString(fingerprintHex)
	if err != nil {
		die("decode fingerprint hex: %v", err)
	}
	fmt.Printf("module:   %s\n", modDir)
	fmt.Printf("codeFingerprint (sha256 of module sources): %s\n", fingerprintHex)

	wasmSum := sha256.Sum256(wasm)
	wasmHashHex := hex.EncodeToString(wasmSum[:])
	fmt.Printf("wasm sha256: %s\n", wasmHashHex)

	// desc 追加所传 wasm 字节的指纹备查（CodeHash 字段已承载源码指纹）。
	fullDesc := *desc
	if fullDesc != "" {
		fullDesc += " | "
	}
	fullDesc += "wasmSha256=" + wasmHashHex

	sel := uint32Selector(runtimeUpgradeSelector)
	fmt.Printf("selector: 0x%02x%02x%02x%02x\n", sel[0], sel[1], sel[2], sel[3])

	payload := scaleEncodePendingRuntimeUpgrade(ver, fingerprint, wasm, fullDesc, 0)
	fmt.Printf("payload:  %d bytes\n", len(payload))
	payloadHex := "0x" + hex.EncodeToString(payload)

	nonce, err := gqlContractNonce(gql, pubkey, int(callerType))
	if err != nil {
		die("contractNonce: %v", err)
	}
	fmt.Printf("nonce:    %d\n", nonce)

	c := &model.ContractCall{
		Name:   []byte(contractName),
		Method: sel[:],
		Args:   [][]byte{payload},
		Nonce:  nonce,
	}

	call := &model.SysCall{
		Payload: &model.SysCall_Contract{
			Contract: c,
		},
	}

	rawSigBytes, _ := call.BytesForSig()
	sig, err := signEVMPersonal(rawSigBytes, priv)
	if err != nil {
		die("sign: %v", err)
	}

	err = model.SideSysCallVerify(addr.Bytes(), callerType, call, sig)
	if err != nil {
		die("SubmitContractCall: contract verify: " + err.Error())
	}
	fmt.Printf("sig:      0x%s (%d bytes)\n", hex.EncodeToString(sig), len(sig))

	txHash, err := gqlContractCall(gql, pubkey, int(callerType), int(nonce),
		contractName, methodName, []string{payloadHex}, hex.EncodeToString(sig))
	if err != nil {
		die("contractCall: %v", err)
	}
	fmt.Printf("tx hash:  %s\n", txHash)

	if *wait {
		fmt.Println("polling tx_detail ...")
		if err := waitTxStatus(gql, txHash, pollingTimeout); err != nil {
			die("tx_detail: %v", err)
		}
		verifyFingerprintOrWarn(gql, pubkey, int(callerType), ver, fingerprint)
	} else {
		fmt.Println("NOTE: --no-wait，跳过链上指纹回读校验")
	}
}

// ── 指纹回读校验 ─────────────────────────────────────────

// runtimeMetaSelector 是 gov runtime_meta 查询的 selector
// （见 tee-chain/runtime/module/gov/gov_gen.go ExecQuery 的 case）。
// 直接传 hex 而非方法名，避开 MethodToSelector 的 mutates 标志歧义。
const runtimeMetaSelector = "6f29bda3"

// FingerprintMismatchError 表示升级交易已落块，但链上 runtime_meta 的
// CodeHash 与本次上传的指纹不一致——必须立即排查。
type FingerprintMismatchError struct {
	Version uint32
	Got     string
	Want    string
}

func (e *FingerprintMismatchError) Error() string {
	return fmt.Sprintf("runtime_meta v%d codeHash = %s, want %s", e.Version, e.Got, e.Want)
}

// verifyFingerprintOrWarn 在交易落块后回读 gov.runtime_meta(ver) 比对 CodeHash。
// 一致：打印确认；不一致：非零退出（交易已在链上，需立即排查）；
// 无法完成校验（查询失败/超时，重试后仍失败）：仅告警——交易本身已提交。
func verifyFingerprintOrWarn(gql, caller string, callerType int, ver uint32, want []byte) {
	err := verifyOnChainFingerprint(gql, caller, callerType, ver, want)
	if err == nil {
		return
	}
	var mm *FingerprintMismatchError
	if errors.As(err, &mm) {
		fmt.Fprintf(os.Stderr,
			"\nFINGERPRINT MISMATCH — 升级交易已落块，但链上 codeHash 与上传指纹不一致!\n  %v\n该版本已带着不同的代码记录生效，滚动节点到此 NativeVersion 前必须排查。\n", err)
		os.Exit(1)
	}
	fmt.Fprintf(os.Stderr,
		"\nWARN: 链上指纹回读校验未完成: %v\n交易已提交；可手动 GQL 查询 contractDryRun(contract:\"gov\", method:\"%s\", args:[<uint32 LE hex>]) 核对 runtime_meta v%d 的 CodeHash。\n",
		err, runtimeMetaSelector, ver)
}

// verifyOnChainFingerprint 回读 gov.runtime_meta(ver)，比对 CodeHash 字段。
// 一致返回 nil；不一致返回 *FingerprintMismatchError（不重试）；
// 重试 attempts 次后仍无法完成则返回最后一个错误。
func verifyOnChainFingerprint(gql, caller string, callerType int, ver uint32, want []byte) error {
	var arg [4]byte
	binary.LittleEndian.PutUint32(arg[:], ver)
	argHex := "0x" + hex.EncodeToString(arg[:])

	const attempts = 5
	var lastErr error
	for i := 0; i < attempts; i++ {
		outHex, err := gqlContractDryRun(gql, caller, callerType, contractName, runtimeMetaSelector, []string{argHex})
		if err == nil {
			raw, derr := hex.DecodeString(strings.TrimPrefix(outHex, "0x"))
			switch {
			case derr != nil:
				err = fmt.Errorf("decode runtime_meta result: %w", derr)
			case len(raw) == 0:
				err = fmt.Errorf("runtime_meta v%d: empty result", ver)
			default:
				gotVer, gotHash, perr := decodeRuntimeMetaCodeHash(raw)
				switch {
				case perr != nil:
					err = perr
				case gotVer != ver:
					err = fmt.Errorf("runtime_meta version %d != requested %d", gotVer, ver)
				case !bytes.Equal(gotHash, want):
					return &FingerprintMismatchError{Version: ver, Got: hex.EncodeToString(gotHash), Want: hex.EncodeToString(want)}
				default:
					fmt.Printf("verified: 链上 runtime_meta v%d codeHash == 上传指纹 (%s)\n", ver, hex.EncodeToString(want))
					return nil
				}
			}
		}
		lastErr = err
		if i < attempts-1 {
			time.Sleep(2 * time.Second)
		}
	}
	return lastErr
}

// decodeRuntimeMetaCodeHash 从 PendingRuntimeUpgrade 的 SCALE 编码
// （见 gov/codec_gen.go Encode）中解析出 Version 与 CodeHash，
// 后续字段（wasm/desc/height）不需要解析。
func decodeRuntimeMetaCodeHash(b []byte) (version uint32, codeHash []byte, err error) {
	if len(b) < 4 {
		return 0, nil, fmt.Errorf("runtime_meta: short buffer (%d bytes)", len(b))
	}
	version = binary.LittleEndian.Uint32(b)
	n, sz, cerr := decodeCompact(b[4:])
	if cerr != nil {
		return 0, nil, fmt.Errorf("runtime_meta: codeHash length: %w", cerr)
	}
	off := 4 + sz
	if uint64(len(b)-off) < n {
		return 0, nil, fmt.Errorf("runtime_meta: codeHash truncated (need %d, have %d)", n, len(b)-off)
	}
	return version, b[off : off+int(n)], nil
}

// decodeCompact 解码 SCALE compact 编码（encodeCompact 的逆）。
func decodeCompact(b []byte) (uint64, int, error) {
	if len(b) == 0 {
		return 0, 0, fmt.Errorf("empty compact input")
	}
	switch b[0] & 0x03 {
	case 0:
		return uint64(b[0]) >> 2, 1, nil
	case 1:
		if len(b) < 2 {
			return 0, 0, fmt.Errorf("short 2-byte compact")
		}
		return uint64(b[0])>>2 | uint64(b[1])<<6, 2, nil
	case 2:
		if len(b) < 4 {
			return 0, 0, fmt.Errorf("short 4-byte compact")
		}
		return uint64(b[0])>>2 | uint64(b[1])<<6 | uint64(b[2])<<14 | uint64(b[3])<<22, 4, nil
	default:
		if len(b) < 5 {
			return 0, 0, fmt.Errorf("short 5-byte compact")
		}
		return uint64(binary.LittleEndian.Uint32(b[1:5])), 5, nil
	}
}

// ── BIP44 secp256k1 ───────────────────────────────────────

var curveN = ethcrypto.S256().Params().N

// deriveBIP44 从 BIP39 助记词派生 MetaMask 兼容的 secp256k1 密钥（m/44'/60'/0'/0/0）。
// 使用标准 BIP39 seed 派生（PBKDF2(password=mnemonic, salt="mnemonic"+passphrase)）。
// 注意：不同于 schnorrkel.SeedFromMnemonic（Substrate 用 entropy 做 password）。
func deriveBIP44(mnemonic string) (*ecdsa.PrivateKey, common.Address, error) {
	// 标准 BIP39: seed = PBKDF2(mnemonic, "mnemonic"+passphrase, 2048, 64, SHA512)
	seed := pbkdf2.Key([]byte(strings.TrimSpace(mnemonic)), []byte("mnemonic"), 2048, 64, sha512.New)

	// BIP32 主密钥: HMAC-SHA512("Bitcoin seed", seed)
	mac := hmac.New(sha512.New, []byte("Bitcoin seed"))
	mac.Write(seed[:])
	I := mac.Sum(nil)
	key := I[:32]
	chain := I[32:]

	// BIP44: m/44'/60'/0'/0/0
	for _, idx := range []uint32{0x8000002C, 0x8000003C, 0x80000000, 0, 0} {
		key, chain = deriveChild(key, chain, idx)
	}

	priv, err := ethcrypto.ToECDSA(key)
	if err != nil {
		return nil, common.Address{}, fmt.Errorf("ToECDSA: %w", err)
	}
	return priv, ethcrypto.PubkeyToAddress(priv.PublicKey), nil
}

// deriveChild BIP32 子密钥派生。
// idx >= 0x80000000 = hardened（用私钥计算），否则用公钥。
func deriveChild(key, chain []byte, idx uint32) ([]byte, []byte) {
	mac := hmac.New(sha512.New, chain)
	if idx >= 0x80000000 {
		mac.Write([]byte{0x00})
		mac.Write(key)
	} else {
		// 从私钥恢复压缩公钥（33 字节；BIP32 规定 serP 用压缩格式）
		priv, _ := ethcrypto.ToECDSA(key)
		mac.Write(ethcrypto.CompressPubkey(&priv.PublicKey))
	}
	var idxB [4]byte
	binary.BigEndian.PutUint32(idxB[:], idx)
	mac.Write(idxB[:])
	I := mac.Sum(nil)

	IL := new(big.Int).SetBytes(I[:32])
	newKey := new(big.Int).Add(IL, new(big.Int).SetBytes(key))
	newKey.Mod(newKey, curveN)

	k := newKey.Bytes()
	if len(k) < 32 {
		pad := make([]byte, 32)
		copy(pad[32-len(k):], k)
		k = pad
	}
	return k, I[32:]
}

// signEVMPersonal EIP-191 personal_sign，返回 65 字节 [R||S||V]。
func signEVMPersonal(msg []byte, priv *ecdsa.PrivateKey) ([]byte, error) {
	data := fmt.Sprintf("call_tee_contract:%s", hex.EncodeToString(msg))
	pre := fmt.Sprintf("\x19Ethereum Signed Message:\n%d", len(data))
	hash := ethcrypto.Keccak256Hash(append([]byte(pre), []byte(data)...))
	sig, err := ethcrypto.Sign(hash.Bytes(), priv)
	if err != nil {
		return nil, err
	}
	if sig[64] < 27 {
		sig[64] += 27
	}
	return sig, nil
}

// ── GQL ───────────────────────────────────────────────────

type gqlReq struct {
	Query     string         `json:"query"`
	Variables map[string]any `json:"variables"`
}
type gqlResp struct {
	Data   json.RawMessage
	Errors []struct{ Message string }
}

func gqlPost(url, q string, vars map[string]any, out any) error {
	fmt.Fprintf(os.Stderr, "→ %s\n", url)
	body, _ := json.Marshal(gqlReq{Query: q, Variables: vars})
	resp, err := httpClient().Post(url, "application/json", bytes.NewReader(body))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var gr gqlResp
	if err := json.Unmarshal(raw, &gr); err != nil {
		return fmt.Errorf("decode: %w (raw=%s)", err, raw)
	}
	if len(gr.Errors) > 0 {
		return fmt.Errorf("gql: %v", gr.Errors)
	}
	if out != nil {
		return json.Unmarshal(gr.Data, out)
	}
	return nil
}

func gqlContractNonce(url, caller string, t int) (uint64, error) {
	var out struct{ ContractNonce uint64 }
	if err := gqlPost(url,
		`query($c:String!,$t:Int!){ contractNonce(caller:$c,callerType:$t) }`,
		map[string]any{"c": caller, "t": t}, &out); err != nil {
		return 0, err
	}
	return out.ContractNonce, nil
}

func gqlContractDryRun(url, caller string, callerType int, contract, method string, args []string) (string, error) {
	var out struct{ ContractDryRun string }
	err := gqlPost(url,
		`query($c:String!,$t:Int!,$p:String!,$m:String!,$a:[String!]!){
		  contractDryRun(caller:$c, callerType:$t, contract:$p, mut:false, method:$m, args:$a)
		}`,
		map[string]any{"c": caller, "t": callerType, "p": contract, "m": method, "a": args},
		&out)
	return out.ContractDryRun, err
}

func gqlContractCall(url, caller string, t, n int, contract, method string, args []string, sig string) (string, error) {
	var out struct{ ContractCall string }
	err := gqlPost(url,
		`mutation($c:String!,$t:Int!,$n:Int!,$p:String!,$m:String!,$a:[String!]!,$s:String!){
		  contractCall(caller:$c, callerType:$t, nonce:$n, contract:$p, method:$m, args:$a, signature:$s)
		}`,
		map[string]any{"c": caller, "t": t, "n": n, "p": contract, "m": method, "a": args, "s": sig},
		&out)
	return out.ContractCall, err
}

// waitTxStatus 轮询 tx_detail 直到交易落块并出结果。
// 链上 schema 用 tx_detail（TxDetail.success/code）；「tx not found」表示尚未打包，继续等待。
func waitTxStatus(url, hash string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		var out struct {
			TxDetail *struct {
				Success bool `json:"success"`
				Code    int  `json:"code"`
			} `json:"tx_detail"`
		}
		err := gqlPost(url, `query($h:String!){ tx_detail(hash:$h){ success code } }`, map[string]any{"h": hash}, &out)
		if err != nil {
			// 交易尚未上链 → 继续轮询；其它错误直接返回
			if strings.Contains(err.Error(), "tx not found") {
				time.Sleep(2 * time.Second)
				continue
			}
			return err
		}
		if out.TxDetail == nil {
			time.Sleep(2 * time.Second)
			continue
		}
		if out.TxDetail.Success {
			fmt.Println("ok: committed")
			return nil
		}
		return fmt.Errorf("tx failed: success=false code=%d", out.TxDetail.Code)
	}
	return fmt.Errorf("timeout")
}

// ── AST ───────────────────────────────────────────────────

func uint32Selector(v uint32) [4]byte {
	return [4]byte{byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)}
}

func readNativeVersion(p string) (uint32, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, p, nil, parser.ParseComments)
	if err != nil {
		return 0, err
	}
	for _, d := range f.Decls {
		gd, ok := d.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			continue
		}
		for _, sp := range gd.Specs {
			vs := sp.(*ast.ValueSpec)
			for i, n := range vs.Names {
				if n.Name == "NativeVersion" && i < len(vs.Values) {
					v, err := evalUint32Expr(vs.Values[i])
					if err != nil {
						return 0, fmt.Errorf("NativeVersion: %w", err)
					}
					return v, nil
				}
			}
		}
	}
	return 0, fmt.Errorf("const NativeVersion not found in %s", p)
}

func evalUint32Expr(e ast.Expr) (uint32, error) {
	switch v := e.(type) {
	case *ast.BasicLit:
		n, err := strconv.ParseUint(v.Value, 0, 32)
		return uint32(n), err
	case *ast.CallExpr:
		if v.Fun.(*ast.Ident).Name != "uint32" || len(v.Args) != 1 {
			return 0, fmt.Errorf("unsupported call")
		}
		return evalUint32Expr(v.Args[0])
	}
	return 0, fmt.Errorf("unsupported expr")
}

// ── SCALE / misc ──────────────────────────────────────────

func scaleEncodePendingRuntimeUpgrade(ver uint32, codeHash, wasm []byte, desc string, activation uint64) []byte {
	out := make([]byte, 0, 4+1+len(codeHash)+1+len(wasm)+1+len(desc)+8)
	var buf [8]byte
	binary.LittleEndian.PutUint32(buf[:4], ver)
	out = append(out, buf[:4]...)
	out = append(out, encodeCompact(uint64(len(codeHash)))...)
	out = append(out, codeHash...)
	out = append(out, encodeCompact(uint64(len(wasm)))...)
	out = append(out, wasm...)
	out = append(out, encodeCompact(uint64(len(desc)))...)
	out = append(out, desc...)
	binary.LittleEndian.PutUint64(buf[:8], activation)
	out = append(out, buf[:8]...)
	return out
}

func encodeCompact(v uint64) []byte {
	switch {
	case v <= 0x3F:
		return []byte{byte(v) << 2}
	case v <= 0x3FFF:
		return []byte{byte(v)<<2 | 1, byte(v >> 6)}
	case v <= 0x3FFFFFFF:
		return []byte{byte(v)<<2 | 2, byte(v >> 6), byte(v >> 14), byte(v >> 22)}
	default:
		b := make([]byte, 4)
		binary.LittleEndian.PutUint32(b, uint32(v))
		return append([]byte{3}, b...)
	}
}

func uint64LE(v uint64) []byte {
	b := make([]byte, 8)
	binary.LittleEndian.PutUint64(b, v)
	return b
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func die(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "Error: "+format+"\n", args...)
	os.Exit(1)
}
