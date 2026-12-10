package statetrie

// Node header prefixes and masks from Substrate's sp-trie/trie_constants.rs.
//
//	LEAF_PREFIX_MASK                 = 0b01 << 6 = 0x40
//	BRANCH_WITHOUT_MASK              = 0b10 << 6 = 0x80
//	BRANCH_WITH_MASK                 = 0b11 << 6 = 0xC0
//	EMPTY_TRIE                       = 0x00
//	ALT_HASHING_LEAF_PREFIX_MASK     = 0b1 << 5  = 0x20
//	ALT_HASHING_BRANCH_WITH_MASK     = 0b01 << 4 = 0x10
const (
	emptyTrieNode = 0x00

	leafPrefixMask                = 0x40
	branchWithoutValueMask        = 0x80
	branchWithValueMask           = 0xC0
	altHashingLeafPrefixMask      = 0x20
	altHashingBranchWithValueMask = 0x10
)

// hashLength is the length of a blake2b-256 node/value hash. Child nodes whose
// encoding is shorter than this are inlined into the parent; otherwise they are
// referenced by hash (encoded as compact(32) || hash).
const hashLength = 32

// DefaultMaxInlineValue mirrors Substrate's LayoutV1
// (TRIE_VALUE_NODE_THRESHOLD): values with len >= this threshold are replaced
// by their 32-byte hash in the trie node and stored out-of-line. Set to 0 for
// LayoutV0 (always inline).
const DefaultMaxInlineValue = 32

// appendSizeAndPrefix appends Substrate's variable-length "size and prefix"
// header. It is an exact port of node_header.rs::size_and_prefix_iterator.
func appendSizeAndPrefix(dst []byte, size int, prefix byte, prefixMask uint) []byte {
	maxValue := int(byte(255) >> prefixMask)
	l1 := maxValue - 1
	if size < l1 {
		l1 = size
	}

	var rem int
	if size == l1 {
		dst = append(dst, prefix+byte(l1))
	} else {
		dst = append(dst, prefix+byte(maxValue))
		rem = size - l1
	}

	for rem > 0 {
		if rem < 256 {
			dst = append(dst, byte(rem-1))
			rem = 0
		} else {
			rem -= 255
			dst = append(dst, 255)
		}
	}
	return dst
}
