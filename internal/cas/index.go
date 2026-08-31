package cas

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
)

// Location is where a chunk lives: which pack and the byte range within it.
type Location struct {
	PackID string // 64-hex pack id
	Offset int64
	Len    int64
	RawLen int64
}

// Index maps chunk hash -> Location. It is the physical layer that lets recipes
// reference chunks by hash only (so packs can be reorganized without rewriting
// recipes). It is a rebuildable accelerator (research R5), not a source of truth:
// LoadIndex falls back to an empty index, and RebuildIndex regenerates it from
// pack footers.
type Index struct {
	m map[[32]byte]Location
}

const (
	indexMagic   = "CBTIDX01"
	indexVersion = 1
	indexRecSize = 32 + 32 + 8 + 4 + 4 // hash + packIdRaw + offset + len + rawLen
	indexObject  = "index/chunks.idx"
)

// NewIndex returns an empty index.
func NewIndex() *Index { return &Index{m: make(map[[32]byte]Location)} }

// Get returns a chunk's location if known.
func (ix *Index) Get(h [32]byte) (Location, bool) {
	loc, ok := ix.m[h]
	return loc, ok
}

// Put records a chunk's location (idempotent for identical content).
func (ix *Index) Put(h [32]byte, loc Location) { ix.m[h] = loc }

// Len is the number of known chunks.
func (ix *Index) Len() int { return len(ix.m) }

// each calls fn for every known hash (used to seed a Bloom filter).
func (ix *Index) each(fn func(h [32]byte)) {
	for h := range ix.m {
		fn(h)
	}
}

// Encode serializes the index with a trailer hash.
func (ix *Index) Encode(w io.Writer) error {
	var buf bytes.Buffer
	buf.WriteString(indexMagic)
	var hdr [12]byte
	binary.LittleEndian.PutUint32(hdr[0:4], indexVersion)
	binary.LittleEndian.PutUint64(hdr[4:12], uint64(len(ix.m)))
	buf.Write(hdr[:])

	rec := make([]byte, indexRecSize)
	for h, loc := range ix.m {
		pid, err := hex.DecodeString(loc.PackID)
		if err != nil || len(pid) != 32 {
			return fmt.Errorf("cas: index has malformed packID %q", loc.PackID)
		}
		copy(rec[0:32], h[:])
		copy(rec[32:64], pid)
		binary.LittleEndian.PutUint64(rec[64:72], uint64(loc.Offset))
		binary.LittleEndian.PutUint32(rec[72:76], uint32(loc.Len))
		binary.LittleEndian.PutUint32(rec[76:80], uint32(loc.RawLen))
		buf.Write(rec)
	}
	sum := sha256.Sum256(buf.Bytes())
	buf.Write(sum[:])
	if _, err := w.Write(buf.Bytes()); err != nil {
		return fmt.Errorf("cas: write index: %w", err)
	}
	return nil
}

// DecodeIndex parses and verifies an index.
func DecodeIndex(r io.Reader) (*Index, error) {
	all, err := io.ReadAll(r)
	if err != nil {
		return nil, fmt.Errorf("cas: read index: %w", err)
	}
	if len(all) < 20+32 || string(all[0:8]) != indexMagic {
		return nil, fmt.Errorf("cas: bad index header")
	}
	body, trailer := all[:len(all)-32], all[len(all)-32:]
	if got := sha256.Sum256(body); !bytes.Equal(got[:], trailer) {
		return nil, fmt.Errorf("cas: index trailer hash mismatch (corrupt)")
	}
	version := binary.LittleEndian.Uint32(body[8:12])
	if version != indexVersion {
		return nil, fmt.Errorf("cas: unsupported index version %d", version)
	}
	count := binary.LittleEndian.Uint64(body[12:20])
	recs := body[20:]
	if uint64(len(recs)) != count*indexRecSize {
		return nil, fmt.Errorf("cas: index record length mismatch")
	}
	ix := NewIndex()
	for i := uint64(0); i < count; i++ {
		off := int(i) * indexRecSize
		var h [32]byte
		copy(h[:], recs[off:off+32])
		loc := Location{
			PackID: hex.EncodeToString(recs[off+32 : off+64]),
			Offset: int64(binary.LittleEndian.Uint64(recs[off+64 : off+72])),
			Len:    int64(binary.LittleEndian.Uint32(recs[off+72 : off+76])),
			RawLen: int64(binary.LittleEndian.Uint32(recs[off+76 : off+80])),
		}
		ix.m[h] = loc
	}
	return ix, nil
}

// LoadIndex reads the set's index, or returns an empty index if none exists yet.
func LoadIndex(ctx context.Context, store Blobstore, backupSetID string) (*Index, error) {
	b, err := store.GetBytes(ctx, store.Key(backupSetID, indexObject))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return NewIndex(), nil
		}
		return nil, err
	}
	return DecodeIndex(bytes.NewReader(b))
}

// Save writes the set's index object.
func (ix *Index) Save(ctx context.Context, store Blobstore, backupSetID string) error {
	var buf bytes.Buffer
	if err := ix.Encode(&buf); err != nil {
		return err
	}
	return store.PutBytes(ctx, store.Key(backupSetID, indexObject), buf.Bytes())
}

// RebuildIndex reconstructs an index from pack footers (packID -> entries),
// proving the index is a cache derivable from the self-describing packs.
func RebuildIndex(footersByPack map[string][]PackEntry) *Index {
	ix := NewIndex()
	for packID, entries := range footersByPack {
		for _, e := range entries {
			ix.Put(e.Hash, Location{PackID: packID, Offset: e.Offset, Len: e.Len, RawLen: e.RawLen})
		}
	}
	return ix
}
