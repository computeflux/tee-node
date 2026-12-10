package statetrie

import "bytes"

// keyToNibbles converts a byte key into its base-16 nibble representation
// (two nibbles per byte, high nibble first).
func keyToNibbles(key []byte) []byte {
	out := make([]byte, 0, len(key)*2)
	for _, b := range key {
		out = append(out, b>>4, b&0x0f)
	}
	return out
}

// nibblesToKey is the inverse of keyToNibbles. It panics if nibbles has an odd
// length, which would indicate a malformed trie key.
func nibblesToKey(nibbles []byte) []byte {
	if len(nibbles)%2 != 0 {
		panic("statetrie: odd nibble length")
	}
	out := make([]byte, len(nibbles)/2)
	for i := range out {
		out[i] = nibbles[2*i]<<4 | nibbles[2*i+1]
	}
	return out
}

// commonPrefix returns the number of equal leading nibbles of a and b.
func commonPrefix(a, b []byte) int {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	for i := 0; i < n; i++ {
		if a[i] != b[i] {
			return i
		}
	}
	return n
}

// hasNibblePrefix reports whether prefix is a prefix of nibbles.
func hasNibblePrefix(nibbles, prefix []byte) bool {
	return len(nibbles) >= len(prefix) && bytes.Equal(nibbles[:len(prefix)], prefix)
}

// packPartial packs a nibble slice into the byte representation used by the
// Substrate node codec. If the nibble count is odd, the first nibble is placed
// in the low nibble of the first byte (a left-padded zero nibble is implied),
// matching NibbleSlice::right_iter / TrieStream::fuse_nibbles_node.
func packPartial(nibbles []byte) []byte {
	out := make([]byte, 0, (len(nibbles)+1)/2)
	i := 0
	if len(nibbles)%2 == 1 {
		out = append(out, nibbles[0])
		i = 1
	}
	for ; i < len(nibbles); i += 2 {
		out = append(out, nibbles[i]<<4|nibbles[i+1])
	}
	return out
}
