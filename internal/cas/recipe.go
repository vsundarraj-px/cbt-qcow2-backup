// Package cas implements the content-addressed dedup backup format
// (specs/002-cas-dedup). It is entirely separate from the qcow2 path: the tested
// qcow2 packages are untouched and remain the default format.
//
// This file is the recipe -- the per-backup map of chunk-hash-per-logical-position
// that encodes the full/incremental chain via HOLE inheritance.
//
// SPARSE MODEL (specs/003-cas-sparse-recipe): a recipe stores ONLY the positions
// it actually set. An absent position is HOLE in an incremental (inherit the
// parent) or ZERO in a full (source reads zero). This makes an increment's recipe
// scale with the *change*, not the volume, and lets restore iterate the touched
// *footprint* instead of the whole device -- which also removes the "write 1.5 TB
// of zeros" penalty for a sparse volume. On disk it is a list of extents (runs of
// one type); DecodeRecipe still reads the older dense v1 layout.
package cas

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io"
	"sort"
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
	// valid in an incremental recipe. HOLE is never stored -- it is the absence
	// of a mark.
	ChunkHole ChunkType = 2
)

const (
	recipeMagic     = "CBTRCPE1"
	recipeVersionV1 = 1 // legacy dense typemap (still decoded)
	recipeVersion   = 2 // sparse extents (written)
	hashAlgoSHA256  = 1
	hashLen         = 32

	recipeFlagIncremental = 1 << 0
)

// mark is a stored (non-HOLE) position: ChunkData (with hash) or ChunkZero.
type mark struct {
	t ChunkType
	h [32]byte
}

// Recipe is one backup's chunk map. Build it with NewRecipe + the Set* methods,
// then Encode; or reconstruct one with DecodeRecipe. Only set (non-HOLE)
// positions are held; everything else defaults per Incremental.
type Recipe struct {
	Incremental bool
	ChunkSize   int64
	Capacity    int64
	ChunkCount  int64

	marks map[int64]mark // sparse; absent ⇒ HOLE (incr) / ZERO (full)
}

// ChunkCountFor is the number of grid chunks covering capacity.
func ChunkCountFor(capacity, chunkSize int64) int64 {
	if chunkSize <= 0 {
		return 0
	}
	return (capacity + chunkSize - 1) / chunkSize
}

// NewRecipe builds an empty recipe. Untouched positions are ChunkZero for a full
// (unallocated source reads zero) and ChunkHole for an incremental (inherit the
// parent) -- both represented by the *absence* of a mark. The caller records only
// the positions it touches with Set*.
func NewRecipe(chunkSize, capacity int64, incremental bool) *Recipe {
	return &Recipe{
		Incremental: incremental,
		ChunkSize:   chunkSize,
		Capacity:    capacity,
		ChunkCount:  ChunkCountFor(capacity, chunkSize),
		marks:       make(map[int64]mark),
	}
}

// SetData marks position i as data with the given chunk hash.
func (r *Recipe) SetData(i int64, h [32]byte) { r.marks[i] = mark{t: ChunkData, h: h} }

// SetZero marks position i as an explicit zero. It is always recorded (so the
// scanned/allocated footprint includes it and restore writes zeros there, even
// onto a dirty target). Only *never-scanned* positions stay absent: unallocated
// space in a full, or unchanged space in an incremental.
func (r *Recipe) SetZero(i int64) { r.marks[i] = mark{t: ChunkZero} }

// SetHole marks position i as unchanged (inherit the parent) -- i.e. absent.
func (r *Recipe) SetHole(i int64) { delete(r.marks, i) }

// At returns the type and (for ChunkData) the hash at position i.
func (r *Recipe) At(i int64) (ChunkType, [32]byte) {
	if m, ok := r.marks[i]; ok {
		return m.t, m.h
	}
	if r.Incremental {
		return ChunkHole, [32]byte{}
	}
	return ChunkZero, [32]byte{}
}

// Touched returns this recipe's set (non-HOLE) positions, ascending. It is the
// recipe's contribution to the restore footprint.
func (r *Recipe) Touched() []int64 {
	out := make([]int64, 0, len(r.marks))
	for i := range r.marks {
		out = append(out, i)
	}
	sort.Slice(out, func(a, b int) bool { return out[a] < out[b] })
	return out
}

// DataChunkCount is the number of ChunkData positions.
func (r *Recipe) DataChunkCount() int64 {
	var n int64
	for _, m := range r.marks {
		if m.t == ChunkData {
			n++
		}
	}
	return n
}

// Counts returns (data, zero, hole) tallies over the whole grid.
func (r *Recipe) Counts() (data, zero, hole int64) {
	for _, m := range r.marks {
		if m.t == ChunkData {
			data++
		} else {
			zero++
		}
	}
	rest := r.ChunkCount - data - zero
	if r.Incremental {
		hole = rest // absent ⇒ HOLE
	} else {
		zero += rest // absent ⇒ ZERO in a full
	}
	return
}

// Encode serializes the recipe as sparse extents (v2) with a SHA-256 trailer.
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

	// Coalesce set positions into extents (runs of one type over consecutive
	// positions). DATA extents carry one hash per position; ZERO extents none.
	keys := r.Touched()
	type extent struct {
		start, count int64
		t            ChunkType
	}
	extents := make([]extent, 0)
	for idx := 0; idx < len(keys); idx++ {
		i := keys[idx]
		t := r.marks[i].t
		e := extent{start: i, count: 1, t: t}
		for idx+1 < len(keys) && keys[idx+1] == keys[idx]+1 && r.marks[keys[idx+1]].t == t {
			e.count++
			idx++
		}
		extents = append(extents, e)
	}

	writeU64(&buf, uint64(len(extents)))
	for _, e := range extents {
		writeU64(&buf, uint64(e.start))
		writeU64(&buf, uint64(e.count))
		buf.WriteByte(byte(e.t))
		if e.t == ChunkData {
			for j := int64(0); j < e.count; j++ {
				h := r.marks[e.start+j].h
				buf.Write(h[:])
			}
		}
	}

	sum := sha256.Sum256(buf.Bytes())
	buf.Write(sum[:])
	if _, err := w.Write(buf.Bytes()); err != nil {
		return fmt.Errorf("cas: write recipe: %w", err)
	}
	return nil
}

// DecodeRecipe parses and verifies a recipe (sparse v2 or legacy dense v1). The
// trailer hash must match, so a corrupt recipe fails here rather than yielding a
// wrong restore.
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
		marks:       make(map[int64]mark),
	}

	switch version {
	case recipeVersion: // v2 sparse extents
		if err := decodeExtents(rec, body[p:]); err != nil {
			return nil, err
		}
	case recipeVersionV1: // legacy dense typemap
		if err := decodeDense(rec, body[p:]); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("cas: unsupported recipe version %d", version)
	}
	return rec, nil
}

func decodeExtents(rec *Recipe, b []byte) error {
	if len(b) < 8 {
		return fmt.Errorf("cas: recipe truncated (extent count)")
	}
	p := 0
	n := binary.LittleEndian.Uint64(b[p:])
	p += 8
	var prevEnd int64 = -1
	for e := uint64(0); e < n; e++ {
		if p+17 > len(b) {
			return fmt.Errorf("cas: recipe truncated in extent %d", e)
		}
		start := int64(binary.LittleEndian.Uint64(b[p:]))
		p += 8
		count := int64(binary.LittleEndian.Uint64(b[p:]))
		p += 8
		t := ChunkType(b[p])
		p++
		if t == ChunkHole || t > ChunkHole {
			return fmt.Errorf("cas: extent %d has non-storable type %d", e, t)
		}
		if start <= prevEnd || count <= 0 || start+count > rec.ChunkCount {
			return fmt.Errorf("cas: extent %d out of range/order (start=%d count=%d)", e, start, count)
		}
		if t == ChunkData {
			if p+int(count)*hashLen > len(b) {
				return fmt.Errorf("cas: recipe truncated in extent %d hashes", e)
			}
			for j := int64(0); j < count; j++ {
				var h [32]byte
				copy(h[:], b[p:p+hashLen])
				p += hashLen
				rec.marks[start+j] = mark{t: ChunkData, h: h}
			}
		} else {
			for j := int64(0); j < count; j++ {
				rec.marks[start+j] = mark{t: ChunkZero}
			}
		}
		prevEnd = start + count - 1
	}
	if p != len(b) {
		return fmt.Errorf("cas: recipe has %d trailing bytes after extents", len(b)-p)
	}
	return nil
}

func decodeDense(rec *Recipe, b []byte) error {
	tmLen := int((rec.ChunkCount + 3) / 4)
	if tmLen > len(b) {
		return fmt.Errorf("cas: recipe truncated in typemap")
	}
	tm := b[:tmLen]
	p := tmLen
	types := make([]ChunkType, rec.ChunkCount)
	var dataCount int64
	for i := int64(0); i < rec.ChunkCount; i++ {
		t := ChunkType((tm[i/4] >> uint((i%4)*2)) & 0x3)
		if t > ChunkHole {
			return fmt.Errorf("cas: invalid chunk type %d at %d", t, i)
		}
		if !rec.Incremental && t == ChunkHole {
			return fmt.Errorf("cas: full recipe has a HOLE at %d", i)
		}
		types[i] = t
		if t == ChunkData {
			dataCount++
		}
	}
	if p+int(dataCount)*hashLen != len(b) {
		return fmt.Errorf("cas: hashtable size mismatch (have %d, want %d)", len(b)-p, int(dataCount)*hashLen)
	}
	for i := int64(0); i < rec.ChunkCount; i++ {
		switch types[i] {
		case ChunkData:
			var h [32]byte
			copy(h[:], b[p:p+hashLen])
			p += hashLen
			rec.marks[i] = mark{t: ChunkData, h: h}
		case ChunkZero:
			rec.marks[i] = mark{t: ChunkZero}
		}
	}
	return nil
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
