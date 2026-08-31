package cas

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"testing"
)

// hashN gives a deterministic distinct hash for index n (no rand → stable tests).
func hashN(n int) [32]byte {
	var k [8]byte
	binary.LittleEndian.PutUint64(k[:], uint64(n))
	return sha256.Sum256(k[:])
}

func TestBloomNoFalseNegatives(t *testing.T) {
	b := NewBloom(1000, 0.01)
	for i := 0; i < 1000; i++ {
		b.Add(hashN(i))
	}
	for i := 0; i < 1000; i++ {
		if !b.Test(hashN(i)) {
			t.Fatalf("false negative for added item %d — must never happen", i)
		}
	}
}

func TestBloomFalsePositiveRateReasonable(t *testing.T) {
	const n = 2000
	b := NewBloom(n, 0.01)
	for i := 0; i < n; i++ {
		b.Add(hashN(i))
	}
	// Probe items that were NOT added.
	fp := 0
	const probes = 20000
	for i := n; i < n+probes; i++ {
		if b.Test(hashN(i)) {
			fp++
		}
	}
	rate := float64(fp) / float64(probes)
	if rate > 0.03 { // target 1%, allow slack
		t.Fatalf("false-positive rate %.4f too high (target ~0.01)", rate)
	}
}

func TestBloomEncodeDecode(t *testing.T) {
	b := NewBloom(500, 0.01)
	for i := 0; i < 500; i++ {
		b.Add(hashN(i))
	}
	var buf bytes.Buffer
	if err := b.Encode(&buf); err != nil {
		t.Fatal(err)
	}
	got, err := DecodeBloom(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if got.m != b.m || got.k != b.k {
		t.Fatalf("params changed: got m=%d k=%d want m=%d k=%d", got.m, got.k, b.m, b.k)
	}
	for i := 0; i < 500; i++ {
		if !got.Test(hashN(i)) {
			t.Fatalf("membership lost across encode/decode for %d", i)
		}
	}
}

func TestBloomZeroItemsNoPanic(t *testing.T) {
	b := NewBloom(0, 0.01)
	b.Add(hashN(1))
	if !b.Test(hashN(1)) {
		t.Fatal("degenerate bloom should still work")
	}
}
