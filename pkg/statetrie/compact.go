package statetrie

// encodeCompact appends the SCALE "compact" encoding of v to dst.
//
// This is the same encoding used by parity-scale-codec and by Substrate's
// trie node codec for value and child-reference lengths. Keeping a local copy
// avoids a dependency from pkg/statetrie on the chain runtime packages.
func encodeCompact(dst []byte, v uint64) []byte {
	switch {
	case v < 1<<6: // single byte mode: 00xxxxxx
		return append(dst, byte(v)<<2)
	case v < 1<<14: // two byte mode: 01xxxxxx xxxxxxxx
		return append(dst, byte(v)<<2|0x01, byte(v>>6))
	case v < 1<<30: // four byte mode: 10xxxxxx + 3 bytes
		return append(dst, byte(v)<<2|0x02, byte(v>>6), byte(v>>14), byte(v>>22))
	default: // big integer mode: 11xxxxxx + little-endian bytes
		var le [8]byte
		for i := 0; i < 8; i++ {
			le[i] = byte(v >> (8 * i))
		}
		n := 8
		for n > 4 && le[n-1] == 0 {
			n--
		}
		dst = append(dst, byte(n-4)<<2|0x03)
		return append(dst, le[:n]...)
	}
}
