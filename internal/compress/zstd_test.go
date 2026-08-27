package compress

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
)

// makeFile writes b to a fresh file in dir and returns its path.
func makeFile(t *testing.T, dir, name string, b []byte) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestRoundTripIsByteExact(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()

	// A mix of highly compressible zeros and incompressible-ish data, like a
	// sparse qcow2's allocated clusters interleaved with zero regions.
	orig := make([]byte, 1<<20)
	for i := 0; i < len(orig); i += 512 {
		if (i/512)%3 == 0 {
			for j := i; j < i+512 && j < len(orig); j++ {
				orig[j] = byte(j*2654435761 + 1) // pseudo-random, no rand import
			}
		}
		// else leave the 512 bytes zero
	}
	src := makeFile(t, dir, "image.qcow2", orig)

	zst := filepath.Join(dir, "image.qcow2.zst")
	csize, err := Compress(ctx, src, zst)
	if err != nil {
		t.Fatalf("Compress: %v", err)
	}
	if csize <= 0 {
		t.Fatalf("compressed size = %d", csize)
	}
	if csize >= int64(len(orig)) {
		t.Fatalf("compression did not shrink zero-heavy data: %d >= %d", csize, len(orig))
	}

	out := filepath.Join(dir, "restored.qcow2")
	if err := Decompress(ctx, zst, out); err != nil {
		t.Fatalf("Decompress: %v", err)
	}
	got, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, orig) {
		t.Fatal("round-trip is not byte-exact")
	}
}

func TestDecompressRejectsCorruptStream(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()

	src := makeFile(t, dir, "image.qcow2", bytes.Repeat([]byte("payload"), 4096))
	zst := filepath.Join(dir, "image.qcow2.zst")
	if _, err := Compress(ctx, src, zst); err != nil {
		t.Fatal(err)
	}

	// Flip bytes in the middle of the compressed stream.
	b, err := os.ReadFile(zst)
	if err != nil {
		t.Fatal(err)
	}
	for i := len(b) / 2; i < len(b)/2+8 && i < len(b); i++ {
		b[i] ^= 0xFF
	}
	if err := os.WriteFile(zst, b, 0o600); err != nil {
		t.Fatal(err)
	}

	out := filepath.Join(dir, "restored.qcow2")
	if err := Decompress(ctx, zst, out); err == nil {
		t.Fatal("Decompress should fail on a corrupt stream")
	}
	if _, statErr := os.Stat(out); !os.IsNotExist(statErr) {
		t.Fatalf("partial output should have been removed, stat err = %v", statErr)
	}
}

func TestCompressHonoursContextCancellation(t *testing.T) {
	dir := t.TempDir()
	src := makeFile(t, dir, "image.qcow2", bytes.Repeat([]byte{1}, 4<<20))

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	zst := filepath.Join(dir, "image.qcow2.zst")
	if _, err := Compress(ctx, src, zst); err == nil {
		t.Fatal("Compress should return the context error when cancelled")
	}
	if _, statErr := os.Stat(zst); !os.IsNotExist(statErr) {
		t.Fatalf("partial output should have been removed, stat err = %v", statErr)
	}
}
