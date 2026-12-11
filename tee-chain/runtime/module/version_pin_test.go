package module

import (
	"testing"

	"github.com/computeflux/tee-provider/pkg/util"
)

// TestContractVersionPin guards against "contract code changed but NativeVersion
// was not bumped". It fails when the non-test .go sources under this directory
// no longer match the hash pinned for the current NativeVersion — the exact
// situation that makes a node run code different from what its version claims,
// diverging from peers and sticking new nodes that replay history.
//
// hack/build.sh runs the same check (via `pin-contract-version -check`) before
// building an image, so this also covers `go test ./...` / CI.
//
// After an intentional contract change + NativeVersion bump, regenerate the pin:
//
//	go run ./tools/pin-contract-version
func TestContractVersionPin(t *testing.T) {
	// `go test` runs with the working directory set to this package's source
	// directory, so "." is the module dir and the pin file sits beside it.
	const moduleDir = "."
	if err := util.Check(util.PinFileName, moduleDir, NativeVersion); err != nil {
		t.Fatalf("contract version pin check failed:\n\n%s\n\nAfter an intentional contract change + NativeVersion bump, regenerate:\n    go run ./tools/pin-contract-version", err.Error())
	}
}
