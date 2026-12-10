package statetrie

// Node decoder: the strict inverse of encodeNode. It is required for loading
// persisted nodes and for verifying sp-trie style proofs.

import (
	"errors"
	"fmt"

	"golang.org/x/crypto/blake2b"
)

var (
	// ErrNodeNotFound is returned by a NodeStore when a node hash is unknown.
	ErrNodeNotFound = errors.New("statetrie: node not found")
	// ErrInvalidNode is returned for malformed, non-canonical or truncated
	// node encodings.
	ErrInvalidNode = errors.New("statetrie: invalid node encoding")
)

// nodeLoader resolves a child node referenced by hash. It is nil when the
// encoder is expected to inline every child (tests/debugging).
type nodeLoader func(Hash) ([]byte, error)

const (
	kindEmpty uint8 = iota
	kindLeaf
	kindBranch
	kindBranchWithValue
	kindHashedLeaf
	kindHashedBranchWithValue
)

// classifyHeader maps a node header byte to its kind.
//
// Header layout (sp-trie node_header):
//
//	0b01xxxxxx  leaf
//	0b10xxxxxx  branch without value
//	0b11xxxxxx  branch with value
//	0b001xxxxx  hashed-value leaf
//	0b0001xxxx  hashed-value branch with value
//	0x00        empty
func classifyHeader(b byte) (uint8, error) {
	switch {
	case b == emptyTrieNode:
		return kindEmpty, nil
	case b&0xC0 == leafPrefixMask:
		return kindLeaf, nil
	case b&0xC0 == branchWithValueMask:
		return kindBranchWithValue, nil
	case b&0xC0 == branchWithoutValueMask:
		return kindBranch, nil
	case b&0xE0 == altHashingLeafPrefixMask:
		return kindHashedLeaf, nil
	case b&0xF0 == altHashingBranchWithValueMask:
		return kindHashedBranchWithValue, nil
	default:
		return 0, fmt.Errorf("%w: unknown header %#x", ErrInvalidNode, b)
	}
}

// decodeNode decodes one node encoding. An encoding of 0x00 is the canonical
// empty trie node and decodes to (nil, nil).
//
// When a child is referenced by hash, load must resolve it; a nil loader
// rejects hashed children. The loaded encoding's blake2b is checked against the
// reference.
func decodeNode(enc []byte, load nodeLoader) (*node, error) {
	if len(enc) == 0 {
		return nil, fmt.Errorf("%w: empty encoding", ErrInvalidNode)
	}
	if len(enc) == 1 && enc[0] == emptyTrieNode {
		return nil, nil
	}

	kind, err := classifyHeader(enc[0])
	if err != nil {
		return nil, err
	}

	var prefixMask uint
	switch kind {
	case kindLeaf, kindBranch, kindBranchWithValue:
		prefixMask = 2
	case kindHashedLeaf:
		prefixMask = 3
	case kindHashedBranchWithValue:
		prefixMask = 4
	default:
		return nil, fmt.Errorf("%w: unhandled header kind %d", ErrInvalidNode, kind)
	}

	maxValue := int(byte(255) >> prefixMask)
	pos := 1
	partialNibbles, err := decodeSize(int(enc[0])&maxValue, maxValue, enc, &pos)
	if err != nil {
		return nil, err
	}
	packedLen := (partialNibbles + 1) / 2
	if packedLen > len(enc)-pos {
		return nil, fmt.Errorf("%w: truncated partial key", ErrInvalidNode)
	}
	partial, err := unpackPartial(enc[pos:pos+packedLen], partialNibbles)
	if err != nil {
		return nil, err
	}
	pos += packedLen

	n := &node{partial: partial}

	switch kind {
	case kindLeaf, kindHashedLeaf:
		n.isLeaf = true
		n.hasValue = true
		n.val, err = decodeValue(enc, &pos, kind == kindHashedLeaf)
		if err != nil {
			return nil, err
		}
	case kindBranch, kindBranchWithValue, kindHashedBranchWithValue:
		if pos+2 > len(enc) {
			return nil, fmt.Errorf("%w: truncated bitmap", ErrInvalidNode)
		}
		bitmap := uint16(enc[pos]) | uint16(enc[pos+1])<<8
		pos += 2

		if kind != kindBranch {
			n.hasValue = true
			n.val, err = decodeValue(enc, &pos, kind == kindHashedBranchWithValue)
			if err != nil {
				return nil, err
			}
		}

		for i := 0; i < 16; i++ {
			if bitmap&(uint16(1)<<uint(i)) == 0 {
				continue
			}
			child, err := decodeChild(enc, &pos, load)
			if err != nil {
				return nil, err
			}
			n.children[i] = child
		}
	}

	if pos != len(enc) {
		return nil, fmt.Errorf("%w: %d trailing bytes", ErrInvalidNode, len(enc)-pos)
	}
	return n, nil
}

// decodeSize decodes the "size and prefix" length header. firstLow is the low
// bits of the header byte (after masking out the node-type prefix).
func decodeSize(firstLow, maxValue int, enc []byte, pos *int) (int, error) {
	if firstLow < maxValue {
		return firstLow, nil
	}
	// Continuation form: size = (maxValue-1) + rem, where rem is encoded in
	// 255-byte chunks terminated by a byte < 255.
	l1 := maxValue - 1
	rem := 0
	for {
		if *pos >= len(enc) {
			return 0, fmt.Errorf("%w: truncated size header", ErrInvalidNode)
		}
		b := enc[*pos]
		*pos++
		if b == 255 {
			rem += 255
			if rem > len(enc)+maxValue {
				return 0, fmt.Errorf("%w: size header too large", ErrInvalidNode)
			}
			continue
		}
		rem += int(b) + 1
		return l1 + rem, nil
	}
}

// unpackPartial reverses packPartial. For an odd nibble count the first byte
// must have a zero high nibble (Substrate's canonical packing).
func unpackPartial(packed []byte, nibbles int) ([]byte, error) {
	if nibbles == 0 {
		return nil, nil
	}
	if len(packed) != (nibbles+1)/2 {
		return nil, fmt.Errorf("%w: partial length mismatch", ErrInvalidNode)
	}
	out := make([]byte, 0, nibbles)
	i := 0
	if nibbles%2 == 1 {
		if packed[0]>>4 != 0 {
			return nil, fmt.Errorf("%w: non-canonical odd partial", ErrInvalidNode)
		}
		out = append(out, packed[0]&0x0f)
		i = 1
	}
	for ; i < len(packed); i++ {
		out = append(out, packed[i]>>4, packed[i]&0x0f)
	}
	return out, nil
}

// decodeValue decodes an inline value (compact length + bytes) or an external
// value hash (exactly 32 bytes).
func decodeValue(enc []byte, pos *int, external bool) (valueRef, error) {
	if external {
		if hashLength > len(enc)-*pos {
			return valueRef{}, fmt.Errorf("%w: truncated value hash", ErrInvalidNode)
		}
		var h Hash
		copy(h[:], enc[*pos:*pos+hashLength])
		*pos += hashLength
		return valueRef{external: true, hash: h}, nil
	}

	n, err := decodeCompact(enc, pos)
	if err != nil {
		return valueRef{}, err
	}
	if n > uint64(len(enc)-*pos) {
		return valueRef{}, fmt.Errorf("%w: truncated value", ErrInvalidNode)
	}
	raw := enc[*pos : *pos+int(n)]
	*pos += int(n)
	return valueRef{inline: cloneBytes(raw)}, nil
}

// decodeChild decodes one branch child reference: compact(len) followed by the
// inline node encoding (len < 32) or the node hash (len == 32).
func decodeChild(enc []byte, pos *int, load nodeLoader) (*node, error) {
	length, err := decodeCompact(enc, pos)
	if err != nil {
		return nil, err
	}
	if length == 0 {
		return nil, fmt.Errorf("%w: empty child reference", ErrInvalidNode)
	}
	if length > uint64(len(enc)-*pos) {
		return nil, fmt.Errorf("%w: truncated child", ErrInvalidNode)
	}
	raw := enc[*pos : *pos+int(length)]
	*pos += int(length)

	if length == hashLength {
		if load == nil {
			return nil, fmt.Errorf("%w: hashed child requires a loader", ErrInvalidNode)
		}
		var h Hash
		copy(h[:], raw)
		childEnc, err := load(h)
		if err != nil {
			return nil, fmt.Errorf("load child %x: %w", h[:8], err)
		}
		if Hash(blake2b.Sum256(childEnc)) != h {
			return nil, fmt.Errorf("%w: child hash mismatch", ErrInvalidNode)
		}
		child, err := decodeNode(childEnc, load)
		if err != nil {
			return nil, err
		}
		if child == nil {
			return nil, fmt.Errorf("%w: empty child node", ErrInvalidNode)
		}
		return child, nil
	}

	if length > hashLength {
		return nil, fmt.Errorf("%w: invalid child reference length %d", ErrInvalidNode, length)
	}
	child, err := decodeNode(raw, load)
	if err != nil {
		return nil, err
	}
	if child == nil {
		return nil, fmt.Errorf("%w: empty inline child node", ErrInvalidNode)
	}
	return child, nil
}

// decodeCompact decodes a SCALE compact integer and rejects non-canonical
// encodings.
func decodeCompact(enc []byte, pos *int) (uint64, error) {
	if *pos >= len(enc) {
		return 0, fmt.Errorf("%w: truncated compact", ErrInvalidNode)
	}
	b := enc[*pos]
	*pos++

	switch b & 0x03 {
	case 0:
		return uint64(b >> 2), nil
	case 1:
		if *pos >= len(enc) {
			return 0, fmt.Errorf("%w: truncated compact (mode 1)", ErrInvalidNode)
		}
		v := uint64(b>>2) | uint64(enc[*pos])<<6
		*pos++
		if v < 1<<6 {
			return 0, fmt.Errorf("%w: non-canonical compact (mode 1)", ErrInvalidNode)
		}
		return v, nil
	case 2:
		if *pos+3 > len(enc) {
			return 0, fmt.Errorf("%w: truncated compact (mode 2)", ErrInvalidNode)
		}
		v := uint64(b>>2) |
			uint64(enc[*pos])<<6 |
			uint64(enc[*pos+1])<<14 |
			uint64(enc[*pos+2])<<22
		*pos += 3
		if v < 1<<14 {
			return 0, fmt.Errorf("%w: non-canonical compact (mode 2)", ErrInvalidNode)
		}
		return v, nil
	default:
		// Mode 3: little-endian value in (b>>2)+4 bytes. SCALE allows up to
		// 67 bytes; our lengths are at most 32, so cap at 8 for uint64.
		n := int(b>>2) + 4
		if n > 8 {
			return 0, fmt.Errorf("%w: compact too large", ErrInvalidNode)
		}
		if *pos+n > len(enc) {
			return 0, fmt.Errorf("%w: truncated compact (mode 3)", ErrInvalidNode)
		}
		var v uint64
		for i := 0; i < n; i++ {
			v |= uint64(enc[*pos+i]) << (8 * uint(i))
		}
		*pos += n
		if v < 1<<30 {
			return 0, fmt.Errorf("%w: non-canonical compact (mode 3)", ErrInvalidNode)
		}
		if enc[*pos-1] == 0 {
			return 0, fmt.Errorf("%w: non-canonical compact (mode 3 padding)", ErrInvalidNode)
		}
		return v, nil
	}
}
