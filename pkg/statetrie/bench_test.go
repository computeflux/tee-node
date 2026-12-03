package statetrie

import (
	"encoding/binary"
	"fmt"
	"testing"
)

func benchmarkPairs(n int) []Pair {
	pairs := make([]Pair, 0, n)
	for i := 0; i < n; i++ {
		key := make([]byte, 40)
		copy(key, "gateway_credits_")
		binary.BigEndian.PutUint64(key[16:], uint64(i))
		// Mix of small and large values, similar to contract storage.
		vlen := 8 + (i % 56)
		val := make([]byte, vlen)
		for j := range val {
			val[j] = byte(i + j)
		}
		pairs = append(pairs, Pair{Key: key, Value: val})
	}
	return pairs
}

func BenchmarkBuild10k(b *testing.B) {
	pairs := benchmarkPairs(10_000)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		tr := BuildFromPairs(pairs, DefaultMaxInlineValue)
		if tr.Len() != len(pairs) {
			b.Fatal("bad len")
		}
	}
}

func BenchmarkRoot10k(b *testing.B) {
	tr := BuildFromPairs(benchmarkPairs(10_000), DefaultMaxInlineValue)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = tr.Root()
	}
}

func BenchmarkApply100DeltasAndRoot(b *testing.B) {
	pairs := benchmarkPairs(10_000)
	tr := BuildFromPairs(pairs, DefaultMaxInlineValue)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for j := 0; j < 100; j++ {
			k := pairs[(i*100+j)%len(pairs)].Key
			tr.Put(k, []byte(fmt.Sprintf("v%d", i+j)))
		}
		_ = tr.Root()
	}
}

// BenchmarkPutRoot10k measures one change plus root on a 10k-key trie. With the
// incremental hash cache this is O(depth), not O(state size).
func BenchmarkPutRoot10k(b *testing.B) {
	pairs := benchmarkPairs(10_000)
	tr := BuildFromPairs(pairs, DefaultMaxInlineValue)
	_ = tr.Root()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		tr.Put(pairs[i%len(pairs)].Key, []byte{byte(i), byte(i >> 8)})
		_ = tr.Root()
	}
}

func BenchmarkGet10k(b *testing.B) {
	pairs := benchmarkPairs(10_000)
	tr := BuildFromPairs(pairs, DefaultMaxInlineValue)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		p := pairs[i%len(pairs)]
		if _, ok := tr.Get(p.Key); !ok {
			b.Fatal("missing")
		}
	}
}
