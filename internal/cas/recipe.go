// Package cas implements the content-addressed dedup backup format
// (specs/002-cas-dedup). It is entirely separate from the qcow2 path: the tested
// qcow2 packages are untouched and remain the default format.
//
// This file is the recipe -- the per-backup map of chunk-hash-per-logical-position
// that encodes the full/incremental chain via HOLE inheritance. See
// specs/002-cas-dedup/data-model.md §3 for the on-disk layout.
package cas

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io"
)

// ChunkType is the state of one grid position in a recipe.
type ChunkType uint8

const (
	// ChunkData: this position holds real data; its hash is in the recipe.
	ChunkData ChunkType = 0
	// ChunkZero: this position is explicitly zero; it OVERRIDES the parent.
	// A changed-to-zero region is recorded here, never dropped to ChunkHole --
	// this is the principle-I / §5.1 correctness invariant for the CAS path.
	ChunkZero ChunkType = 1
	// ChunkHole: this position is unchanged; it INHERITS from the parent. Only
	// valid in an incremental recipe.
	ChunkHole ChunkType = 2
)

const (
	recipeMagic    = "CBTRCPE1"
	recipeVersion  = 1
	hashAlgoSHA256 = 1
	hashLen        = 32

	recipeFlagIncremental = 1 << 0
)

// Recipe is one backup's chunk map. Build it with NewRecipe + the Set* methods,
// then Encode; or reconstruct one with DecodeRecipe.
type Recipe struct {
	Incremental bool
	ChunkSize   int64
	Capacity    int64
	ChunkCount  int64

	types  []ChunkType
	hashes map[int64][32]byte // populated only for ChunkData positions
}

// ChunkCountFor is the number of grid chunks covering capacity.
func ChunkCountFor(capacity, chunkSize int64) int64 {
	if chunkSize <= 0 {
		return 0
	}
	return (capacity + chunkSize - 1) / chunkSize
}

// NewRecipe builds an empty recipe. Untouched positions default to ChunkZero for
// a full (unallocated source reads zero) and ChunkHole for an incremental
// (inherit the parent). The caller overrides touched positions with Set*.
func NewRecipe(chunkSize, capacity int64, incremental bool) *Recipe {
	n := ChunkCountFor(capacity, chunkSize)
	types := make([]ChunkType, n)
	if incremental {
		for i := range types {
			types[i] = ChunkHole
		}
	} else {
		for i := range types {
			types[i] = ChunkZero
		}
	}
	return &Recipe{
		Incremental: incremental,
		ChunkSize:   chunkSize,
		Capacity:    capacity,
		ChunkCount:  n,
		types:       types,
		hashes:      make(map[int64][32]byte),
	}
}

// SetData marks position i as data with the given chunk hash.
func (r *Recipe) SetData(i int64, h [32]byte) {
	r.types[i] = ChunkData
	r.hashes[i] = h
}

// SetZero marks position i as an explicit zero (overrides the parent).
func (r *Recipe) SetZero(i int64) {
	r.types[i] = ChunkZero
	delete(r.hashes, i)
}

// SetHole marks position i as unchanged (inherits the parent).
func (r *Recipe) SetHole(i int64) {
	r.types[i] = ChunkHole
	delete(r.hashes, i)
}

// At returns the type and (for ChunkData) the hash at position i.
func (r *Recipe) At(i int64) (ChunkType, [32]byte) {
	t := r.types[i]
	if t == ChunkData {
		return t, r.hashes[i]
	}
	return t, [32]byte{}
}

// DataChunkCount is the number of ChunkData positions.
func (r *Recipe) DataChunkCount() int64 {
	var n int64
	for _, t := range r.types {
		if t == ChunkData {
			n++
		}
	}
	return n
}

// Counts returns (data, zero, hole) tallies.
func (r *Recipe) Counts() (data, zero, hole int64) {
	for _, t := range r.types {
		switch t {
		case ChunkData:
			data++
		case ChunkZero:
			zero++
		case ChunkHole:
			hole++
		}
	}
	return
}

// Encode writes the recipe in the binary format from data-model §3, appending a
// SHA-256 trailer over everything before it.
func (r *Recipe) Encode(w io.Writer) error {
	var buf bytes.Buffer

	buf.WriteString(recipeMagic)
	var flags uint32
	if r.Incremental {
		flags |= recipeFlagIncremental
	}
	writeU32(&buf, recipeVersion)
	writeU32(&buf, flags)
	writeU32(&buf, uint32(r.ChunkSize))
	writeU64(&buf, uint64(r.Capacity))
	writeU64(&buf, uint64(r.ChunkCount))
	buf.WriteByte(hashAlgoSHA256)
	buf.WriteByte(hashLen)
	buf.Write(make([]byte, 6)) // reserved

	// typemap: 2 bits per chunk, 4 chunks per byte.
	tm := make([]byte, (r.ChunkCount+3)/4)
	for i := int64(0); i < r.ChunkCount; i++ {
		tm[i/4] |= byte(r.types[i]) << uint((i%4)*2)
	}
	buf.Write(tm)

	// hashtable: 32 bytes per ChunkData position, in ascending index order.
	for i := int64(0); i < r.ChunkCount; i++ {
		if r.types[i] == ChunkData {
			h := r.hashes[i]
			buf.Write(h[:])
		}
	}

	sum := sha256.Sum256(buf.Bytes())
	buf.Write(sum[:])

	if _, err := w.Write(buf.Bytes()); err != nil {
		return fmt.Errorf("cas: write recipe: %w", err)
	}
	return nil
}

// DecodeRecipe parses and verifies a recipe. The trailer hash must match, so a
// corrupt recipe fails here rather than yielding a wrong restore.
func DecodeRecipe(r io.Reader) (*Recipe, error) {
	all, err := io.ReadAll(r)
	if err != nil {
		return nil, fmt.Errorf("cas: read recipe: %w", err)
	}
	if len(all) < 40+hashLen {
		return nil, fmt.Errorf("cas: recipe too short (%d bytes)", len(all))
	}
	body, trailer := all[:len(all)-hashLen], all[len(all)-hashLen:]
	if got := sha256.Sum256(body); !bytes.Equal(got[:], trailer) {
		return nil, fmt.Errorf("cas: recipe trailer hash mismatch (corrupt)")
	}

	if string(body[0:8]) != recipeMagic {
		return nil, fmt.Errorf("cas: bad recipe magic %q", body[0:8])
	}
	p := 8
	version := binary.LittleEndian.Uint32(body[p:])
	p += 4
	if version != recipeVersion {
		return nil, fmt.Errorf("cas: unsupported recipe version %d", version)
	}
	flags := binary.LittleEndian.Uint32(body[p:])
	p += 4
	chunkSize := int64(binary.LittleEndian.Uint32(body[p:]))
	p += 4
	capacity := int64(binary.LittleEndian.Uint64(body[p:]))
	p += 8
	chunkCount := int64(binary.LittleEndian.Uint64(body[p:]))
	p += 8
	algo := body[p]
	p++
	hl := body[p]
	p++
	p += 6 // reserved
	if algo != hashAlgoSHA256 || hl != hashLen {
		return nil, fmt.Errorf("cas: unsupported hash algo=%d len=%d", algo, hl)
	}
	if chunkSize <= 0 || chunkCount < 0 || chunkCount != ChunkCountFor(capacity, chunkSize) {
		return nil, fmt.Errorf("cas: inconsistent recipe header (chunkSize=%d capacity=%d chunkCount=%d)",
			chunkSize, capacity, chunkCount)
	}

	rec := &Recipe{
		Incremental: flags&recipeFlagIncremental != 0,
		ChunkSize:   chunkSize,
		Capacity:    capacity,
		ChunkCount:  chunkCount,
		types:       make([]ChunkType, chunkCount),
		hashes:      make(map[int64][32]byte),
	}

	tmLen := int((chunkCount + 3) / 4)
	if p+tmLen > len(body) {
		return nil, fmt.Errorf("cas: recipe truncated in typemap")
	}
	tm := body[p : p+tmLen]
	p += tmLen
	var dataCount int64
	for i := int64(0); i < chunkCount; i++ {
		t := ChunkType((tm[i/4] >> uint((i%4)*2)) & 0x3)
		if t > ChunkHole {
			return nil, fmt.Errorf("cas: invalid chunk type %d at %d", t, i)
		}
		if !rec.Incremental && t == ChunkHole {
			return nil, fmt.Errorf("cas: full recipe has a HOLE at %d", i)
		}
		rec.types[i] = t
		if t == ChunkData {
			dataCount++
		}
	}

	need := int(dataCount) * hashLen
	if p+need != len(body) {
		return nil, fmt.Errorf("cas: hashtable size mismatch (have %d, want %d)", len(body)-p, need)
	}
	for i := int64(0); i < chunkCount; i++ {
		if rec.types[i] == ChunkData {
			var h [32]byte
			copy(h[:], body[p:p+hashLen])
			p += hashLen
			rec.hashes[i] = h
		}
	}
	return rec, nil
}

func writeU32(b *bytes.Buffer, v uint32) {
	var t [4]byte
	binary.LittleEndian.PutUint32(t[:], v)
	b.Write(t[:])
}

func writeU64(b *bytes.Buffer, v uint64) {
	var t [8]byte
	binary.LittleEndian.PutUint64(t[:], v)
	b.Write(t[:])
}
