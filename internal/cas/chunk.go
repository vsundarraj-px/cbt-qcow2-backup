package cas

import (
	"crypto/sha256"
	"fmt"
	"io"
)

// Grid is the fixed dedup-chunk grid over a logical volume, anchored at offset 0.
// Chunk i covers [i*ChunkSize, min((i+1)*ChunkSize, Capacity)). The grid is
// independent of CBT extent boundaries (research R2) and immutable per backup set.
type Grid struct {
	ChunkSize  int64
	Capacity   int64
	ChunkCount int64
}

// NewGrid builds the grid for a volume.
func NewGrid(chunkSize, capacity int64) Grid {
	return Grid{
		ChunkSize:  chunkSize,
		Capacity:   capacity,
		ChunkCount: ChunkCountFor(capacity, chunkSize),
	}
}

// IndexOf returns the chunk index containing a byte offset.
func (g Grid) IndexOf(offset int64) int64 { return offset / g.ChunkSize }

// Range returns the [offset, length) of chunk i. The last chunk may be short.
func (g Grid) Range(i int64) (offset, length int64) {
	offset = i * g.ChunkSize
	length = g.ChunkSize
	if offset+length > g.Capacity {
		length = g.Capacity - offset
	}
	return offset, length
}

// TouchedByExtent returns the inclusive range of chunk indices [first, last] that
// a byte extent [off, off+len) overlaps. A sub-chunk extent touches one chunk;
// this is where small-write amplification comes from (research R2).
func (g Grid) TouchedByExtent(off, length int64) (first, last int64) {
	if length <= 0 {
		return 0, -1 // empty
	}
	first = off / g.ChunkSize
	last = (off + length - 1) / g.ChunkSize
	if last >= g.ChunkCount {
		last = g.ChunkCount - 1
	}
	return first, last
}

// Classify reads chunk i in full from src and returns its type -- ChunkZero if it
// reads as all zeros, else ChunkData with its SHA-256. buf must be at least
// ChunkSize bytes; the actual (possibly short) chunk length is used.
//
// A chunk is never returned as ChunkHole here: HOLE means "not touched this
// backup" and is decided by the caller, not by reading content. A changed region
// that reads as zeros is ChunkZero, never skipped (principle I / §5.1).
func (g Grid) Classify(src io.ReaderAt, i int64, buf []byte) (ChunkType, [32]byte, error) {
	off, length := g.Range(i)
	if int64(len(buf)) < length {
		return 0, [32]byte{}, fmt.Errorf("cas: classify buffer %d < chunk length %d", len(buf), length)
	}
	b := buf[:length]
	// ReadAt errors on a short read, so a partial read can't be mistaken for data.
	if _, err := src.ReadAt(b, off); err != nil {
		return 0, [32]byte{}, fmt.Errorf("cas: read chunk %d at %d (%d bytes): %w", i, off, length, err)
	}
	if isZero(b) {
		return ChunkZero, [32]byte{}, nil
	}
	return ChunkData, sha256.Sum256(b), nil
}

func isZero(b []byte) bool {
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return true
}
