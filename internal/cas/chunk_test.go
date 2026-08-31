package cas

import (
	"bytes"
	"crypto/sha256"
	"testing"
)

func TestGridRangeAndIndex(t *testing.T) {
	// capacity 10 bytes, chunk 4 → chunks [0,4),[4,8),[8,10) (last is short)
	g := NewGrid(4, 10)
	if g.ChunkCount != 3 {
		t.Fatalf("chunkCount = %d, want 3", g.ChunkCount)
	}
	cases := []struct {
		i            int64
		wantOff, len int64
	}{{0, 0, 4}, {1, 4, 4}, {2, 8, 2}}
	for _, c := range cases {
		off, l := g.Range(c.i)
		if off != c.wantOff || l != c.len {
			t.Fatalf("Range(%d) = (%d,%d), want (%d,%d)", c.i, off, l, c.wantOff, c.len)
		}
	}
	if g.IndexOf(0) != 0 || g.IndexOf(3) != 0 || g.IndexOf(4) != 1 || g.IndexOf(9) != 2 {
		t.Fatal("IndexOf wrong")
	}
}

func TestTouchedByExtent(t *testing.T) {
	g := NewGrid(256<<10, 40*(256<<10))
	// sub-chunk write of 8 KiB at offset 100 KiB → touches only chunk 0
	if f, l := g.TouchedByExtent(100<<10, 8<<10); f != 0 || l != 0 {
		t.Fatalf("sub-chunk extent touched [%d,%d], want [0,0]", f, l)
	}
	// 8 MiB extent at offset 0 → touches chunks 0..31
	if f, l := g.TouchedByExtent(0, 8<<20); f != 0 || l != 31 {
		t.Fatalf("8MiB extent touched [%d,%d], want [0,31]", f, l)
	}
	// extent crossing a boundary: [256K-10, 256K+10) → chunks 0 and 1
	if f, l := g.TouchedByExtent((256<<10)-10, 20); f != 0 || l != 1 {
		t.Fatalf("boundary extent touched [%d,%d], want [0,1]", f, l)
	}
	// clamp at the last chunk
	if f, l := g.TouchedByExtent((39*(256<<10))+10, 256<<10); f != 39 || l != 39 {
		t.Fatalf("tail extent touched [%d,%d], want [39,39]", f, l)
	}
}

func TestClassify(t *testing.T) {
	// device: chunk 0 non-zero, chunk 1 all zero, chunk 2 (short) non-zero
	chunk := 4
	dev := make([]byte, 10)
	copy(dev[0:4], []byte{1, 2, 3, 4})
	// dev[4:8] left zero
	copy(dev[8:10], []byte{9, 9})
	g := NewGrid(int64(chunk), int64(len(dev)))
	buf := make([]byte, chunk)

	tp, hsh, err := g.Classify(bytes.NewReader(dev), 0, buf)
	if err != nil {
		t.Fatal(err)
	}
	if tp != ChunkData {
		t.Fatalf("chunk 0 type = %d, want DATA", tp)
	}
	if want := sha256.Sum256(dev[0:4]); hsh != want {
		t.Fatalf("chunk 0 hash mismatch")
	}

	tp, _, err = g.Classify(bytes.NewReader(dev), 1, buf)
	if err != nil {
		t.Fatal(err)
	}
	if tp != ChunkZero {
		t.Fatalf("chunk 1 (all zero) type = %d, want ZERO -- must never be skipped", tp)
	}

	tp, hsh, err = g.Classify(bytes.NewReader(dev), 2, buf)
	if err != nil {
		t.Fatal(err)
	}
	if tp != ChunkData {
		t.Fatalf("short chunk 2 type = %d, want DATA", tp)
	}
	if want := sha256.Sum256(dev[8:10]); hsh != want {
		t.Fatalf("short chunk 2 hash should cover only its 2 real bytes")
	}
}
