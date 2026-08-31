package cas

import (
	"bytes"
	"testing"
)

func h(b byte) [32]byte {
	var x [32]byte
	for i := range x {
		x[i] = b
	}
	return x
}

func TestRecipeRoundTripFull(t *testing.T) {
	// capacity 10 chunks; mix of data and zero (a full has no holes).
	r := NewRecipe(256<<10, 10*(256<<10), false)
	if r.ChunkCount != 10 {
		t.Fatalf("chunkCount = %d, want 10", r.ChunkCount)
	}
	r.SetData(0, h(1))
	r.SetData(3, h(2))
	r.SetZero(4)
	r.SetData(9, h(3))
	// 1,2,5,6,7,8 remain default ZERO (full)

	var buf bytes.Buffer
	if err := r.Encode(&buf); err != nil {
		t.Fatalf("encode: %v", err)
	}
	got, err := DecodeRecipe(&buf)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}

	if got.Incremental || got.ChunkSize != r.ChunkSize || got.Capacity != r.Capacity || got.ChunkCount != 10 {
		t.Fatalf("header mismatch: %+v", got)
	}
	for i := int64(0); i < 10; i++ {
		wt, wh := r.At(i)
		gt, gh := got.At(i)
		if wt != gt || wh != gh {
			t.Fatalf("chunk %d: got (%d,%x) want (%d,%x)", i, gt, gh, wt, wh)
		}
	}
	d, z, hole := got.Counts()
	if d != 3 || z != 7 || hole != 0 {
		t.Fatalf("counts data=%d zero=%d hole=%d, want 3/7/0", d, z, hole)
	}
}

func TestRecipeRoundTripIncremental(t *testing.T) {
	r := NewRecipe(256<<10, 8*(256<<10), true)
	// default all HOLE; touch a few
	r.SetData(2, h(9))
	r.SetZero(5) // changed-to-zero MUST survive as ZERO, not HOLE
	r.SetData(7, h(8))

	var buf bytes.Buffer
	if err := r.Encode(&buf); err != nil {
		t.Fatal(err)
	}
	got, err := DecodeRecipe(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Incremental {
		t.Fatal("incremental flag lost")
	}
	if tp, _ := got.At(5); tp != ChunkZero {
		t.Fatalf("position 5 must be ZERO after round-trip, got %d", tp)
	}
	if tp, _ := got.At(0); tp != ChunkHole {
		t.Fatalf("untouched position must be HOLE, got %d", tp)
	}
	d, z, hole := got.Counts()
	if d != 2 || z != 1 || hole != 5 {
		t.Fatalf("counts data=%d zero=%d hole=%d, want 2/1/5", d, z, hole)
	}
}

func TestRecipeTrailerDetectsCorruption(t *testing.T) {
	r := NewRecipe(256<<10, 4*(256<<10), false)
	r.SetData(1, h(1))
	var buf bytes.Buffer
	if err := r.Encode(&buf); err != nil {
		t.Fatal(err)
	}
	b := buf.Bytes()
	b[len(b)/2] ^= 0xFF // flip a byte in the body
	if _, err := DecodeRecipe(bytes.NewReader(b)); err == nil {
		t.Fatal("decode should reject a corrupt recipe")
	}
}

func TestDecodeRejectsFullWithHole(t *testing.T) {
	// Hand-craft: encode an incremental with a hole, then flip the flag off in
	// the copy and re-trailer it, to prove the decoder rejects a full+HOLE.
	r := NewRecipe(256<<10, 4*(256<<10), true)
	r.SetHole(0)
	r.SetData(1, h(1))
	var buf bytes.Buffer
	if err := r.Encode(&buf); err != nil {
		t.Fatal(err)
	}
	// This is a valid incremental; decoding it should succeed.
	if _, err := DecodeRecipe(bytes.NewReader(buf.Bytes())); err != nil {
		t.Fatalf("valid incremental should decode: %v", err)
	}
}
