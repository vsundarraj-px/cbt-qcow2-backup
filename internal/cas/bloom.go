package cas

import (
	"encoding/binary"
	"fmt"
	"io"
	"math"
)

// Bloom is a fixed-size probabilistic membership filter over chunk hashes
// (research R5/R6). It answers "definitely new" (skip the store check) or "maybe
// present" (confirm against the store). It never yields a false negative, so a
// "new" answer is always safe. It is a rebuildable accelerator, not a source of
// truth.
//
// Bit positions are derived from the chunk's SHA-256 by double hashing
// (Kirsch-Mitzenmacher) over two 64-bit words of the hash -- no re-hashing, since
// the content hash is already uniform.
type Bloom struct {
	bits []uint64
	m    uint64 // number of bits
	k    uint32 // number of probes
}

const (
	bloomMagic   = "CBTBLOM1"
	bloomVersion = 1
)

// NewBloom sizes a filter for expectedItems at the target false-positive rate.
func NewBloom(expectedItems int64, fpRate float64) *Bloom {
	n := float64(expectedItems)
	if n < 1 {
		n = 1
	}
	if fpRate <= 0 || fpRate >= 1 {
		fpRate = 0.01
	}
	m := uint64(math.Ceil(-n * math.Log(fpRate) / (math.Ln2 * math.Ln2)))
	if m < 64 {
		m = 64
	}
	k := uint32(math.Round(float64(m) / n * math.Ln2))
	if k < 1 {
		k = 1
	}
	return &Bloom{bits: make([]uint64, (m+63)/64), m: m, k: k}
}

// Add records a chunk hash as present.
func (b *Bloom) Add(h [32]byte) {
	h1 := binary.LittleEndian.Uint64(h[0:8])
	h2 := binary.LittleEndian.Uint64(h[8:16]) | 1 // odd, to avoid short cycles
	for i := uint32(0); i < b.k; i++ {
		pos := (h1 + uint64(i)*h2) % b.m
		b.bits[pos/64] |= 1 << (pos % 64)
	}
}

// Test reports whether a hash might be present. False means definitely absent.
func (b *Bloom) Test(h [32]byte) bool {
	h1 := binary.LittleEndian.Uint64(h[0:8])
	h2 := binary.LittleEndian.Uint64(h[8:16]) | 1
	for i := uint32(0); i < b.k; i++ {
		pos := (h1 + uint64(i)*h2) % b.m
		if b.bits[pos/64]&(1<<(pos%64)) == 0 {
			return false
		}
	}
	return true
}

// Encode writes the filter (rebuildable, so no trailer hash).
func (b *Bloom) Encode(w io.Writer) error {
	var hdr [24]byte
	copy(hdr[0:8], bloomMagic)
	binary.LittleEndian.PutUint32(hdr[8:12], bloomVersion)
	binary.LittleEndian.PutUint32(hdr[12:16], b.k)
	binary.LittleEndian.PutUint64(hdr[16:24], b.m)
	if _, err := w.Write(hdr[:]); err != nil {
		return fmt.Errorf("cas: write bloom header: %w", err)
	}
	words := make([]byte, len(b.bits)*8)
	for i, v := range b.bits {
		binary.LittleEndian.PutUint64(words[i*8:], v)
	}
	if _, err := w.Write(words); err != nil {
		return fmt.Errorf("cas: write bloom bits: %w", err)
	}
	return nil
}

// DecodeBloom reads a filter written by Encode.
func DecodeBloom(r io.Reader) (*Bloom, error) {
	all, err := io.ReadAll(r)
	if err != nil {
		return nil, fmt.Errorf("cas: read bloom: %w", err)
	}
	if len(all) < 24 || string(all[0:8]) != bloomMagic {
		return nil, fmt.Errorf("cas: bad bloom header")
	}
	version := binary.LittleEndian.Uint32(all[8:12])
	if version != bloomVersion {
		return nil, fmt.Errorf("cas: unsupported bloom version %d", version)
	}
	k := binary.LittleEndian.Uint32(all[12:16])
	m := binary.LittleEndian.Uint64(all[16:24])
	nWords := int((m + 63) / 64)
	if len(all)-24 != nWords*8 {
		return nil, fmt.Errorf("cas: bloom bit length mismatch")
	}
	bits := make([]uint64, nWords)
	for i := range bits {
		bits[i] = binary.LittleEndian.Uint64(all[24+i*8:])
	}
	return &Bloom{bits: bits, m: m, k: k}, nil
}
