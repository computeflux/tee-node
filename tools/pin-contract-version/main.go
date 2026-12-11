// Command pin-contract-version pins the native contract code hash to the current
// NativeVersion. Run it after an intentional contract-code change (together with
// bumping NativeVersion), or to bootstrap/regenerate the pin:
//
//	go run ./tools/pin-contract-version          # write module/contract_version_pin.json
//	go run ./tools/pin-contract-version -check   # verify only; exit 1 on mismatch
//
// hack/build.sh runs the -check form before building, and
// tee-chain/runtime/module/version_pin_test.go runs the same check under
// `go test ./...`, so a tree where "contract code changed but NativeVersion /
// pin was not updated" cannot produce an image or pass CI.
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime"

	"github.com/computeflux/tee-provider/pkg/util"
	"github.com/computeflux/tee-provider/tee-chain/runtime/module"
)

func main() {
	check := flag.Bool("check", false, "verify the pin only; exit non-zero on mismatch (do not write)")
	flag.Parse()

	moduleDir, pinPath, err := paths()
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}

	if *check {
		if err := util.Check(pinPath, moduleDir, module.NativeVersion); err != nil {
			fmt.Fprintln(os.Stderr, "CONTRACT VERSION PIN CHECK FAILED:")
			fmt.Fprintln(os.Stderr, err.Error())
			os.Exit(1)
		}
		fmt.Printf("contract version pin OK (NativeVersion=%d)\n", module.NativeVersion)
		return
	}

	hash, err := util.ComputeHash(moduleDir)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
	pin := &util.Pin{NativeVersion: module.NativeVersion, ContractCodeHash: hash}
	if err := util.SavePin(pinPath, pin); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
	fmt.Printf("pinned contract code to NativeVersion=%d\n", pin.NativeVersion)
	fmt.Printf("  contractCodeHash: %s\n", pin.ContractCodeHash)
	fmt.Printf("  wrote: %s\n", pinPath)
	fmt.Println("commit this file together with the contract code change and the NativeVersion bump.")
}

// paths locates the module dir and the pin file. It derives the repo root from
// this source file's compile-time location (CWD-independent); if that fails it
// falls back to walking up from the current directory for go.mod.
func paths() (moduleDir, pinPath string, err error) {
	candidates := make([]string, 0, 2)

	if _, thisFile, _, ok := runtime.Caller(0); ok {
		if abs, aerr := filepath.Abs(thisFile); aerr == nil {
			// thisFile = <repo>/tools/pin-contract-version/main.go -> repo = ../..
			candidates = append(candidates, filepath.Clean(filepath.Join(filepath.Dir(abs), "..", "..")))
		}
	}
	// Fallback / secondary: walk up from CWD for go.mod.
	if cwd, werr := os.Getwd(); werr == nil {
		if root, rerr := findGoModRoot(cwd); rerr == nil {
			candidates = append(candidates, root)
		}
	}

	for _, repoRoot := range candidates {
		md := filepath.Join(repoRoot, "tee-chain", "runtime", "module")
		if fi, serr := os.Stat(md); serr == nil && fi.IsDir() {
			return md, filepath.Join(md, util.PinFileName), nil
		}
	}
	return "", "", fmt.Errorf("cannot locate tee-chain/runtime/module (tried repo roots: %v)", candidates)
}

// findGoModRoot walks up from dir looking for a go.mod file.
func findGoModRoot(dir string) (string, error) {
	cur := dir
	for {
		if _, err := os.Stat(filepath.Join(cur, "go.mod")); err == nil {
			return cur, nil
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", fmt.Errorf("go.mod not found above %s", dir)
		}
		cur = parent
	}
}
