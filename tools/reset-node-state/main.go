// Command reset-node-state selectively wipes consensus state from a tee-node
// application DB (token_chain_data/wetee, Pebble) while preserving all
// node-local data — most importantly the DKG key shares ("DKG_" namespace),
// plus the random share pool, web3auth caches and partial-sign bookkeeping.
//
// Rationale: every consensus key lives under the single "_contract_" scope
// prefix (see tee-chain/state_root.go); replaying blocks from genesis
// rebuilds that scope deterministically, so AppHash converges with the
// network. The trie node store ("_trie_v1_") and the serialized AppState
// ("_appstate") are rebuilt alongside it and must go together — a stale
// _appstate would make startup trie verification fail against the empty
// consensus scope. Everything else is node-local and must never affect the
// state root, so it is kept.
//
// With -copy-from, the consensus scope is instead transplanted from another
// node's DB (state transplant rescue): wipe the destination's consensus
// scope, then copy the source's _contract_*/_trie_v1_*/_appstate keys
// verbatim. Values are opaque blobs sealed with the TEE product key, which
// is identical across nodes of the same image, so they transplant as-is.
// This avoids replaying history — required when historical WASM versions
// have gaps that make genesis replay impossible. The destination's
// node-local keys (DKG shares etc.) are untouched.
//
// Nodes must be stopped before running this: Pebble's lock file makes a
// concurrent open fail, which is the built-in safety net.
//
// Usage:
//
//	go build -o hack/build/reset-node-state ./tools/reset-node-state
//	# wipe consensus state (keep node-local data):
//	./hack/build/reset-node-state -db /srv/token_node0/token_chain_data/wetee [-dry-run]
//	# transplant consensus state from a healthy node:
//	./hack/build/reset-node-state -db <dst>/wetee -copy-from <src>/wetee
package main

import (
	"bytes"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/cockroachdb/pebble"
)

// Wipe targets must stay in sync with pkg/storage:
//
//	ConsensusStatePrefix = "_contract_"  (db.go)
//	TrieInternalPrefix   = "_trie_v1_"   (db_txn.go)
//	AppStateKey          = "_appstate"   (db_txn.go)
var (
	consensusPrefix = []byte("_contract_")
	triePrefix      = []byte("_trie_v1_")
	appStateKey     = []byte("_appstate")
)

// WipeResult reports what a wipe pass found and removed.
type WipeResult struct {
	TotalKeys       int
	ConsensusKeys   int
	TrieKeys        int
	AppStateKeys    int
	Deleted         int
	KeptNamespaces  map[string]int
	ConsensusSample []string
	TrieSample      []string
}

func main() {
	dbPath := flag.String("db", "", "path of the wetee pebble DB directory (required)")
	copyFrom := flag.String("copy-from", "", "transplant the consensus scope from this pebble DB dir into -db (state transplant; both nodes stopped)")
	dryRun := flag.Bool("dry-run", false, "report what would be changed without changing it")
	flag.Parse()

	if *dbPath == "" {
		fmt.Fprintln(os.Stderr, "usage: reset-node-state -db <wetee dir> [-copy-from <src wetee dir>] [-dry-run]")
		os.Exit(2)
	}
	if err := requirePebbleDir(*dbPath); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if *copyFrom != "" {
		if err := requirePebbleDir(*copyFrom); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}

	db, err := pebble.Open(*dbPath, &pebble.Options{})
	if err != nil {
		fmt.Fprintf(os.Stderr, "open db (is the node stopped?): %v\n", err)
		os.Exit(1)
	}
	defer db.Close()

	var src *pebble.DB
	if *copyFrom != "" {
		src, err = pebble.Open(*copyFrom, &pebble.Options{})
		if err != nil {
			fmt.Fprintf(os.Stderr, "open source db (is the source node stopped?): %v\n", err)
			os.Exit(1)
		}
		defer src.Close()
	}

	mode := "LIVE"
	if *dryRun {
		mode = "DRY-RUN"
	}
	fmt.Printf("db: %s\n", *dbPath)
	if src != nil {
		fmt.Printf("copy-from: %s\n", *copyFrom)
	}
	fmt.Printf("mode: %s\n\n", mode)

	res, err := wipe(db, *dryRun)
	if err != nil {
		fmt.Fprintf(os.Stderr, "wipe failed: %v\n", err)
		os.Exit(1)
	}

	fmt.Printf("scan: %d keys total\n", res.TotalKeys)
	fmt.Printf("  delete _contract_  %8d keys\n", res.ConsensusKeys)
	for _, s := range res.ConsensusSample {
		fmt.Printf("      e.g. %s\n", s)
	}
	fmt.Printf("  delete _trie_v1_   %8d keys\n", res.TrieKeys)
	for _, s := range res.TrieSample {
		fmt.Printf("      e.g. %s\n", s)
	}
	fmt.Printf("  delete _appstate   %8d key(s)\n", res.AppStateKeys)

	kept := 0
	for _, n := range res.KeptNamespaces {
		kept += n
	}
	fmt.Printf("  keep (node-local)  %8d keys\n", kept)
	printNamespaces(res.KeptNamespaces)

	if src != nil {
		copied, cerr := copyConsensusScopes(src, db, *dryRun)
		if cerr != nil {
			fmt.Fprintf(os.Stderr, "copy failed: %v\n", cerr)
			os.Exit(1)
		}
		fmt.Printf("\ncopy from source: _contract_=%d _trie_v1_=%d _appstate=%d (total %d)\n",
			copied.Consensus, copied.Trie, copied.AppState, copied.Total)
		if !*dryRun {
			if err := verifyCopied(src, db); err != nil {
				fmt.Fprintf(os.Stderr, "verify failed: %v\n", err)
				os.Exit(1)
			}
			fmt.Println("verify: destination consensus scope matches source ✓")
		}
	}

	if *dryRun {
		fmt.Println("\n[dry-run] nothing changed")
		return
	}
	if res.Deleted > 0 || src != nil {
		fmt.Printf("\nwiped %d keys", res.Deleted)
		if src != nil {
			fmt.Print(" and transplanted consensus state from source")
		}
		fmt.Println("; node-local data preserved")
	}
	if res.KeptNamespaces["DKG"] > 0 {
		fmt.Printf("DKG namespace: %d key(s) preserved ✓\n", res.KeptNamespaces["DKG"])
	} else if src == nil {
		fmt.Println("WARNING: no DKG namespace key found — this node has no DKG state to preserve")
	}
}

// requirePebbleDir refuses paths that are not an existing pebble DB directory
// (pebble.Open would silently create a fresh DB at a bad path).
func requirePebbleDir(path string) error {
	if fi, err := os.Stat(path); err != nil || !fi.IsDir() {
		return fmt.Errorf("db dir not found: %s (refusing to create a new DB)", path)
	}
	if _, err := os.Stat(filepath.Join(path, "CURRENT")); err != nil {
		return fmt.Errorf("%s does not look like a pebble DB (no CURRENT file)", path)
	}
	return nil
}

// wipe scans the DB, reports the consensus-scope keys, and (unless dryRun)
// deletes them in a single batch. Node-local keys are never touched.
func wipe(db *pebble.DB, dryRun bool) (*WipeResult, error) {
	res := &WipeResult{}
	batch := db.NewBatch()
	defer batch.Close()

	it, err := db.NewIter(&pebble.IterOptions{})
	if err != nil {
		return nil, fmt.Errorf("new iterator: %w", err)
	}
	for ok := it.First(); ok; ok = it.Next() {
		res.TotalKeys++
		k := it.Key() // valid until Next
		switch {
		case bytes.HasPrefix(k, consensusPrefix):
			res.ConsensusKeys++
			if len(res.ConsensusSample) < 3 {
				res.ConsensusSample = append(res.ConsensusSample, sampleKey(k))
			}
			if !dryRun {
				if err := batch.Delete(k, nil); err != nil {
					it.Close()
					return nil, fmt.Errorf("delete %q: %w", sampleKey(k), err)
				}
				res.Deleted++
			}
		case bytes.HasPrefix(k, triePrefix):
			res.TrieKeys++
			if len(res.TrieSample) < 3 {
				res.TrieSample = append(res.TrieSample, sampleKey(k))
			}
			if !dryRun {
				if err := batch.Delete(k, nil); err != nil {
					it.Close()
					return nil, fmt.Errorf("delete %q: %w", sampleKey(k), err)
				}
				res.Deleted++
			}
		case bytes.Equal(k, appStateKey):
			res.AppStateKeys++
			if !dryRun {
				if err := batch.Delete(k, nil); err != nil {
					it.Close()
					return nil, fmt.Errorf("delete %q: %w", sampleKey(k), err)
				}
				res.Deleted++
			}
		}
	}
	scanErr := it.Error()
	it.Close()
	if scanErr != nil {
		return nil, fmt.Errorf("iterate: %w", scanErr)
	}

	if !dryRun {
		if err := batch.Commit(nil); err != nil {
			return nil, fmt.Errorf("commit batch: %w", err)
		}
	}

	// Report kept node-local namespaces (re-scanned after commit so the LIVE
	// numbers reflect what actually remains on disk).
	kept, err := countKeptNamespaces(db)
	if err != nil {
		return nil, err
	}
	res.KeptNamespaces = kept
	return res, nil
}

type copyCounts struct {
	Consensus int
	Trie      int
	AppState  int
	Total     int
}

// copyConsensusScopes copies the consensus scope (_contract_*, _trie_v1_*,
// _appstate) from src into dst. The caller wipes dst's scope first. Values
// are opaque sealed blobs; the product key is identical across nodes of the
// same image, so they transplant as-is. Node-local keys in dst (DKG shares
// etc.) are untouched, and node-local keys in src are NOT transplanted.
func copyConsensusScopes(src, dst *pebble.DB, dryRun bool) (*copyCounts, error) {
	counts := &copyCounts{}
	batch := dst.NewBatch()
	defer batch.Close()

	it, err := src.NewIter(&pebble.IterOptions{})
	if err != nil {
		return nil, fmt.Errorf("src new iterator: %w", err)
	}
	for ok := it.First(); ok; ok = it.Next() {
		k := it.Key() // valid until Next
		if !isConsensusScopeKey(k) {
			continue // node-local source keys are not transplanted
		}
		counts.Total++
		switch {
		case bytes.HasPrefix(k, consensusPrefix):
			counts.Consensus++
		case bytes.HasPrefix(k, triePrefix):
			counts.Trie++
		default:
			counts.AppState++
		}
		if dryRun {
			continue
		}
		v, closer, err := src.Get(k)
		if err != nil {
			it.Close()
			return nil, fmt.Errorf("src get %q: %w", sampleKey(k), err)
		}
		val := make([]byte, len(v))
		copy(val, v)
		closer.Close()
		if err := batch.Set(k, val, nil); err != nil {
			it.Close()
			return nil, fmt.Errorf("dst set %q: %w", sampleKey(k), err)
		}
	}
	scanErr := it.Error()
	it.Close()
	if scanErr != nil {
		return nil, fmt.Errorf("src iterate: %w", scanErr)
	}

	if !dryRun {
		if err := batch.Commit(nil); err != nil {
			return nil, fmt.Errorf("dst commit: %w", err)
		}
	}
	return counts, nil
}

func isConsensusScopeKey(k []byte) bool {
	return bytes.HasPrefix(k, consensusPrefix) ||
		bytes.HasPrefix(k, triePrefix) ||
		bytes.Equal(k, appStateKey)
}

// verifyCopied checks that dst's consensus scope key count equals src's.
func verifyCopied(src, dst *pebble.DB) error {
	srcN, err := countConsensusKeys(src)
	if err != nil {
		return err
	}
	dstN, err := countConsensusKeys(dst)
	if err != nil {
		return err
	}
	if srcN != dstN {
		return fmt.Errorf("consensus key count mismatch: src=%d dst=%d", srcN, dstN)
	}
	return nil
}

func countConsensusKeys(db *pebble.DB) (int, error) {
	n := 0
	it, err := db.NewIter(&pebble.IterOptions{})
	if err != nil {
		return 0, err
	}
	for ok := it.First(); ok; ok = it.Next() {
		if isConsensusScopeKey(it.Key()) {
			n++
		}
	}
	scanErr := it.Error()
	it.Close()
	if scanErr != nil {
		return 0, scanErr
	}
	return n, nil
}

// countKeptNamespaces counts keys outside the wipe targets, bucketed by
// node-local namespace.
func countKeptNamespaces(db *pebble.DB) (map[string]int, error) {
	counts := make(map[string]int)
	it, err := db.NewIter(&pebble.IterOptions{})
	if err != nil {
		return nil, fmt.Errorf("new iterator (kept scan): %w", err)
	}
	for ok := it.First(); ok; ok = it.Next() {
		k := it.Key()
		if !isConsensusScopeKey(k) {
			counts[namespaceOf(k)]++
		}
	}
	scanErr := it.Error()
	it.Close()
	if scanErr != nil {
		return nil, fmt.Errorf("iterate (kept scan): %w", scanErr)
	}
	return counts, nil
}

// namespaceOf returns the node-local namespace segment of a comboKey
// ("{namespace}_{subKey}", first "_" separates — see pkg/storage.comboKey).
// Keys without "_" belong to the raw-key bucket.
func namespaceOf(key []byte) string {
	if i := bytes.IndexByte(key, '_'); i > 0 {
		return string(key[:i])
	}
	return "(raw)"
}

func sampleKey(k []byte) string {
	s := string(k)
	if len(s) > 60 {
		return s[:60] + "..."
	}
	return s
}

func printNamespaces(m map[string]int) {
	if len(m) == 0 {
		return
	}
	names := make([]string, 0, len(m))
	for ns := range m {
		names = append(names, ns)
	}
	sort.Strings(names)
	parts := make([]string, 0, len(names))
	for _, ns := range names {
		parts = append(parts, fmt.Sprintf("%s=%d", ns, m[ns]))
	}
	fmt.Printf("      namespaces: %s\n", strings.Join(parts, " "))
}
