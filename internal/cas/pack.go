package cas

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"

	"github.com/klauspost/compress/zstd"
)

// A pack aggregates many compressed chunks into one large object so the object/
// inode count and per-request overhead stay low (research R3). Layout:
//
//	[ chunk blob ][ chunk blob ] ... [ footer ][ footerLen u32 ][ magic "CBTPACK1" ]
//
// Each chunk blob is one zstd-compressed chunk (per-chunk, so ranged reads can
// decompress a single chunk). The footer lists every chunk's location, making
// the pack self-describing so the index is rebuildable.
const (
	packMagic     = "CBTPACK1"
	packEntrySize = 32 + 8 + 4 + 4 // hash + offset(u64) + len(u32) + rawLen(u32)
	packTrailer   = 4 + 8          // footerLen(u32) + magic(8)
)

// zstd singletons; EncodeAll/DecodeAll are safe for concurrent use.
var (
	zstdEnc, _ = zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedDefault))
	zstdDec, _ = zstd.NewReader(nil)
)

// PackEntry locates one chunk within a pack.
type PackEntry struct {
	Hash   [32]byte
	Offset int64 // byte offset of the compressed blob within the pack
	Len    int64 // compressed length
	RawLen int64 // uncompressed length
}

// PackWriter builds one pack in a scratch temp file. Add compresses and appends
// chunks; Finish writes the footer, seals the file, and returns the content-
// addressed pack id. The caller uploads the temp file and removes it.
type PackWriter struct {
	tmp     *os.File
	bw      *bufio.Writer
	hasher  hash.Hash
	w       io.Writer // MultiWriter(bw, hasher)
	offset  int64
	entries []PackEntry
	done    bool
}

// NewPackWriter creates a pack builder backed by a temp file in dir.
func NewPackWriter(dir string) (*PackWriter, error) {
	f, err := os.CreateTemp(dir, "pack-*.tmp")
	if err != nil {
		return nil, fmt.Errorf("cas: create pack temp in %s: %w", dir, err)
	}
	bw := bufio.NewWriterSize(f, 1<<20)
	h := sha256.New()
	return &PackWriter{tmp: f, bw: bw, hasher: h, w: io.MultiWriter(bw, h)}, nil
}

// Add compresses chunk and appends it, returning its location entry.
func (pw *PackWriter) Add(hashSum [32]byte, chunk []byte) (PackEntry, error) {
	comp := zstdEnc.EncodeAll(chunk, nil)
	e := PackEntry{Hash: hashSum, Offset: pw.offset, Len: int64(len(comp)), RawLen: int64(len(chunk))}
	if _, err := pw.w.Write(comp); err != nil {
		return PackEntry{}, fmt.Errorf("cas: write chunk blob: %w", err)
	}
	pw.offset += int64(len(comp))
	pw.entries = append(pw.entries, e)
	return e, nil
}

// Count and Size report progress so the caller can decide when to finalize.
func (pw *PackWriter) Count() int  { return len(pw.entries) }
func (pw *PackWriter) Size() int64 { return pw.offset }

// Finish writes the footer/trailer, fsyncs, and returns the pack id (SHA-256 of
// the whole file, hex), the entries, and the local temp path to upload.
func (pw *PackWriter) Finish() (packID string, entries []PackEntry, localPath string, err error) {
	if pw.done {
		return "", nil, "", fmt.Errorf("cas: pack writer already finished")
	}
	footer := encodeFooter(pw.entries)
	if _, err := pw.w.Write(footer); err != nil {
		return "", nil, "", fmt.Errorf("cas: write footer: %w", err)
	}
	var tail [packTrailer]byte
	binary.LittleEndian.PutUint32(tail[0:4], uint32(len(footer)))
	copy(tail[4:12], packMagic)
	if _, err := pw.w.Write(tail[:]); err != nil {
		return "", nil, "", fmt.Errorf("cas: write trailer: %w", err)
	}
	if err := pw.bw.Flush(); err != nil {
		return "", nil, "", fmt.Errorf("cas: flush pack: %w", err)
	}
	if err := pw.tmp.Sync(); err != nil {
		return "", nil, "", fmt.Errorf("cas: fsync pack: %w", err)
	}
	name := pw.tmp.Name()
	if err := pw.tmp.Close(); err != nil {
		return "", nil, "", fmt.Errorf("cas: close pack: %w", err)
	}
	pw.done = true
	return hex.EncodeToString(pw.hasher.Sum(nil)), pw.entries, name, nil
}

// Abort discards a partially built pack.
func (pw *PackWriter) Abort() {
	if pw.tmp != nil && !pw.done {
		name := pw.tmp.Name()
		_ = pw.tmp.Close()
		_ = os.Remove(name)
	}
}

// PackObjectName is the object name of a pack within a backup set.
func PackObjectName(packID string) string { return filepath.ToSlash("packs/" + packID + ".pack") }

func encodeFooter(entries []PackEntry) []byte {
	b := make([]byte, len(entries)*packEntrySize)
	for i, e := range entries {
		off := i * packEntrySize
		copy(b[off:off+32], e.Hash[:])
		binary.LittleEndian.PutUint64(b[off+32:off+40], uint64(e.Offset))
		binary.LittleEndian.PutUint32(b[off+40:off+44], uint32(e.Len))
		binary.LittleEndian.PutUint32(b[off+44:off+48], uint32(e.RawLen))
	}
	return b
}

// DecodeFooter parses the footer from a whole pack's bytes. Used to rebuild the
// index (research R5) and to verify a pack.
func DecodeFooter(pack []byte) ([]PackEntry, error) {
	if len(pack) < packTrailer {
		return nil, fmt.Errorf("cas: pack too short")
	}
	tail := pack[len(pack)-packTrailer:]
	if string(tail[4:12]) != packMagic {
		return nil, fmt.Errorf("cas: bad pack magic")
	}
	footerLen := int(binary.LittleEndian.Uint32(tail[0:4]))
	start := len(pack) - packTrailer - footerLen
	if start < 0 || footerLen%packEntrySize != 0 {
		return nil, fmt.Errorf("cas: bad pack footer length %d", footerLen)
	}
	footer := pack[start : start+footerLen]
	n := footerLen / packEntrySize
	entries := make([]PackEntry, n)
	for i := 0; i < n; i++ {
		off := i * packEntrySize
		copy(entries[i].Hash[:], footer[off:off+32])
		entries[i].Offset = int64(binary.LittleEndian.Uint64(footer[off+32 : off+40]))
		entries[i].Len = int64(binary.LittleEndian.Uint32(footer[off+40 : off+44]))
		entries[i].RawLen = int64(binary.LittleEndian.Uint32(footer[off+44 : off+48]))
	}
	return entries, nil
}

// ReadChunk pulls one chunk out of a pack via a ranged read and decompresses it,
// verifying the uncompressed length.
func ReadChunk(ctx context.Context, store Blobstore, packKey string, e PackEntry) ([]byte, error) {
	comp, err := store.GetRange(ctx, packKey, e.Offset, e.Len)
	if err != nil {
		return nil, err
	}
	raw, err := zstdDec.DecodeAll(comp, make([]byte, 0, e.RawLen))
	if err != nil {
		return nil, fmt.Errorf("cas: decompress chunk from %s: %w", packKey, err)
	}
	if int64(len(raw)) != e.RawLen {
		return nil, fmt.Errorf("cas: chunk from %s decompressed to %d bytes, want %d", packKey, len(raw), e.RawLen)
	}
	return raw, nil
}
