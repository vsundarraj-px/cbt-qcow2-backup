package emitter

import (
	"bytes"
	"context"
	"testing"
)

// recWriter records the exact write sequence so a test can both check the
// WRITE_ZEROES-vs-WRITE decision and reconstruct the resulting image.
type recWriter struct {
	size    int64
	image   []byte // reconstructed target, starts all zero like a fresh qcow2
	zeroOps int
	dataOps int
	flushes int
}

func newRecWriter(size int64) *recWriter {
	return &recWriter{size: size, image: make([]byte, size)}
}

func (w *recWriter) Pwrite(p []byte, offset int64) error {
	copy(w.image[offset:offset+int64(len(p))], p)
	w.dataOps++
	return nil
}

func (w *recWriter) WriteZeroes(offset, length int64) error {
	for i := offset; i < offset+length; i++ {
		w.image[i] = 0
	}
	w.zeroOps++
	return nil
}

func (w *recWriter) Flush() error {
	w.flushes++
	return nil
}

func TestFullScanReconstructsDeviceAndZeroesAreExplicit(t *testing.T) {
	// A device with leading data, an all-zero middle region spanning several
	// chunks, and a trailing partial chunk. Chunk size is deliberately tiny so
	// the scan crosses many boundaries.
	const chunk = 8
	src := make([]byte, 44)
	for i := range src {
		src[i] = byte(i + 1) // non-zero everywhere...
	}
	for i := 8; i < 28; i++ {
		src[i] = 0 // ...except a zeroed middle spanning chunks 1..3
	}

	dst := newRecWriter(int64(len(src)))
	em := New(bytes.NewReader(src), int64(len(src)), dst, chunk)

	if err := em.FullScan(context.Background()); err != nil {
		t.Fatalf("FullScan: %v", err)
	}

	// The reconstructed image must equal the source byte-for-byte. This is the
	// property that matters: a full scan is a faithful copy of the device.
	if !bytes.Equal(dst.image, src) {
		t.Fatalf("reconstructed image != source\n got %v\nwant %v", dst.image, src)
	}

	// The zeroed region must have been written as explicit zeroes, never
	// skipped (DESIGN.md §5.2). With an all-zero region present there must be at
	// least one WriteZeroes call.
	if dst.zeroOps == 0 {
		t.Fatal("expected at least one WriteZeroes for the zeroed region; zeros must not be skipped")
	}
	if dst.flushes != 1 {
		t.Fatalf("expected exactly one Flush, got %d", dst.flushes)
	}

	// Accounting: every byte is either written as data or as zero, and the
	// cursor and capacity reflect the whole device.
	s := em.Stats()
	if s.BytesWritten+s.ZeroBytes != int64(len(src)) {
		t.Fatalf("bytesWritten(%d)+zeroBytes(%d) != device size %d",
			s.BytesWritten, s.ZeroBytes, len(src))
	}
	if s.BytesFromCBT != int64(len(src)) {
		t.Fatalf("BytesFromCBT = %d, want %d (whole device scanned)", s.BytesFromCBT, len(src))
	}
	if em.Cursor() != int64(len(src)) {
		t.Fatalf("cursor = %d, want %d", em.Cursor(), len(src))
	}
	if em.VolumeCapacityBytes() != int64(len(src)) {
		t.Fatalf("capacity = %d, want %d", em.VolumeCapacityBytes(), len(src))
	}
}

func TestFullScanRejectsUnknownSize(t *testing.T) {
	dst := newRecWriter(0)
	em := New(bytes.NewReader(nil), 0, dst, 8)
	if err := em.FullScan(context.Background()); err == nil {
		t.Fatal("FullScan with size 0 should error")
	}
}

func TestFullScanHonoursContextCancellation(t *testing.T) {
	src := make([]byte, 1024)
	for i := range src {
		src[i] = 1
	}
	dst := newRecWriter(int64(len(src)))
	em := New(bytes.NewReader(src), int64(len(src)), dst, 8)

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // already cancelled before the first chunk

	if err := em.FullScan(ctx); err == nil {
		t.Fatal("FullScan should return the context error when cancelled")
	}
}
