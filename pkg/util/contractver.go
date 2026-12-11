// Contract version pinning: pins the content hash of the native contract code
// (tee-chain/runtime/module/**) to a NativeVersion, so that "contract code
// changed but NativeVersion not bumped" becomes a build/test failure instead of
// a runtime state-divergence accident.
//
// Why: the side chain dispatches a contract call to the native Go fast path when
// the call's runtime version == module.NativeVersion, and to the pinned WASM of
// that version otherwise. If a node is rebuilt with changed contract code but
// the same NativeVersion, it executes blocks with code that differs from what
// the version claims — diverging from peers (different AppHash) and sticking new
// nodes that replay the history at some block. Pinning the contract-code content
// hash to the version turns that silent accident into a loud build error.
//
// The pin is a small JSON file committed next to the contract code
// (module/contract_version_pin.json). It records the NativeVersion and the
// content hash of the contract sources. A test and the pre-build check in
// hack/build.sh recompute the hash and compare:
//
//   - contract code changed but neither NativeVersion nor the pin updated
//     -> mismatch -> FAIL (the dangerous case).
//   - NativeVersion bumped AND pin regenerated -> match -> PASS.
//
// The hash covers every non-test .go file under the module dir (including
// call.go and the generated *_gen.go), keyed by paths relative to the module dir
// so the same sources hash identically regardless of absolute location. The pin
// file itself is JSON and therefore outside the hashed scope.
//
// The same fingerprint is uploaded on-chain by ext/runtimeupgrade at upgrade
// time (CodeHash field of the gov.RuntimeUpgrade tx, stored in runtime_meta_<v>,
// with a post-commit readback verification), so the committed pin, the build
// gate and the on-chain record all reference one value per NativeVersion.
package util

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// PinFileName is the committed pin file name; it lives in the module dir.
const PinFileName = "contract_version_pin.json"

// Pin is the committed contract-version pin.
type Pin struct {
	NativeVersion    uint32 `json:"nativeVersion"`
	ContractCodeHash string `json:"contractCodeHash"`
}

// ComputeHash returns a stable content hash over every non-test .go file under
// moduleDir. Files are keyed by their slash-separated path relative to moduleDir
// (sorted), so identical sources hash identically no matter where the tree lives.
// Any add / remove / rename / content change alters the hash.
func ComputeHash(moduleDir string) (string, error) {
	var rels []string
	err := filepath.WalkDir(moduleDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		rel, rerr := filepath.Rel(moduleDir, path)
		if rerr != nil {
			return rerr
		}
		rels = append(rels, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		return "", fmt.Errorf("contractver: walk %s: %w", moduleDir, err)
	}
	if len(rels) == 0 {
		return "", fmt.Errorf("contractver: no non-test .go files under %s", moduleDir)
	}
	sort.Strings(rels)

	h := sha256.New()
	for _, rel := range rels {
		content, rerr := os.ReadFile(filepath.Join(moduleDir, filepath.FromSlash(rel)))
		if rerr != nil {
			return "", fmt.Errorf("contractver: read %s: %w", rel, rerr)
		}
		// Domain-separate path and content so neither can be forged by shifting
		// bytes across the boundary.
		h.Write([]byte(rel))
		h.Write([]byte{0})
		h.Write(content)
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// LoadPin reads the pin file at pinPath.
func LoadPin(pinPath string) (*Pin, error) {
	b, err := os.ReadFile(pinPath)
	if err != nil {
		return nil, fmt.Errorf("contractver: read pin %s: %w", pinPath, err)
	}
	var p Pin
	if err := json.Unmarshal(b, &p); err != nil {
		return nil, fmt.Errorf("contractver: parse pin %s: %w", pinPath, err)
	}
	return &p, nil
}

// SavePin writes the pin file at pinPath as indented JSON with a trailing newline.
func SavePin(pinPath string, p *Pin) error {
	b, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	return os.WriteFile(pinPath, b, 0o644)
}

// Check verifies that the contract code under moduleDir and currentVersion match
// the pin at pinPath. currentVersion is the caller's NativeVersion (the test
// passes the package constant; the tool passes module.NativeVersion). Returns
// nil on match, or an error with concrete remediation steps on mismatch.
func Check(pinPath, moduleDir string, currentVersion uint32) error {
	pin, err := LoadPin(pinPath)
	if err != nil {
		return err
	}

	if pin.NativeVersion != currentVersion {
		return fmt.Errorf(
			"NativeVersion is %d but the pin records %d.\n"+
				"  - If you intentionally bumped NativeVersion, regenerate the pin:\n"+
				"        go run ./tools/pin-contract-version\n"+
				"  - Otherwise revert the NativeVersion change in tee-chain/runtime/module/call.go.",
			currentVersion, pin.NativeVersion)
	}

	got, err := ComputeHash(moduleDir)
	if err != nil {
		return err
	}
	if got != pin.ContractCodeHash {
		return fmt.Errorf(
			"contract code changed but the version pin was NOT updated.\n"+
				"  current contract-code hash : %s\n"+
				"  pinned hash (NativeVersion %d): %s\n"+
				"Deploying this tree would run contract code that differs from what NativeVersion %d\n"+
				"claims — peers would diverge (AppHash mismatch) and new nodes replaying history would\n"+
				"stick at some block.\n"+
				"  - If the contract change is intentional: bump NativeVersion in\n"+
				"      tee-chain/runtime/module/call.go\n"+
				"    then run\n"+
				"      go run ./tools/pin-contract-version\n"+
				"    and commit the regenerated contract_version_pin.json.\n"+
				"  - If unintentional: revert the changes under tee-chain/runtime/module/.",
			got, pin.NativeVersion, pin.ContractCodeHash, pin.NativeVersion)
	}
	return nil
}
