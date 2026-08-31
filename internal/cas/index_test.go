package cas

import (
	"bytes"
	"context"
	"encoding/hex"
	"testing"

	"github.com/purestorage/cbt-qcow2-backup/internal/objstore"
)

func packIDHex(b byte) string {
	x := h(b) // 32-byte value from recipe_test helper
	return hex.EncodeToString(x[:])
}

func TestIndexEncodeDecode(t *testing.T) {
	ix := NewIndex()
	ix.Put(h(1), Location{PackID: packIDHex(9), Offset: 0, Len: 100, RawLen: 4096})
	ix.Put(h(2), Location{PackID: packIDHex(9), Offset: 100, Len: 200, RawLen: 8192})

	var buf bytes.Buffer
	if err := ix.Encode(&buf); err != nil {
		t.Fatal(err)
	}
	got, err := DecodeIndex(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if got.Len() != 2 {
		t.Fatalf("len = %d, want 2", got.Len())
	}
	for _, hh := range [][32]byte{h(1), h(2)} {
		w, _ := ix.Get(hh)
		g, ok := got.Get(hh)
		if !ok || g != w {
			t.Fatalf("location for %x: got %+v (%v) want %+v", hh, g, ok, w)
		}
	}
}

func TestIndexTrailerDetectsCorruption(t *testing.T) {
	ix := NewIndex()
	ix.Put(h(1), Location{PackID: packIDHex(9), Offset: 0, Len: 10, RawLen: 10})
	var buf bytes.Buffer
	if err := ix.Encode(&buf); err != nil {
		t.Fatal(err)
	}
	b := buf.Bytes()
	b[len(b)/2] ^= 0xFF
	if _, err := DecodeIndex(bytes.NewReader(b)); err == nil {
		t.Fatal("corrupt index must be rejected")
	}
}

func TestLoadIndexMissingIsEmpty(t *testing.T) {
	store, err := objstore.NewFS(objstore.FSConfig{Root: t.TempDir(), Prefix: "cbt"})
	if err != nil {
		t.Fatal(err)
	}
	ix, err := LoadIndex(context.Background(), store, "set-1")
	if err != nil {
		t.Fatalf("missing index should load empty, got %v", err)
	}
	if ix.Len() != 0 {
		t.Fatalf("expected empty index, got len %d", ix.Len())
	}
}

func TestIndexSaveLoadRoundTrip(t *testing.T) {
	store, err := objstore.NewFS(objstore.FSConfig{Root: t.TempDir(), Prefix: "cbt"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	ix := NewIndex()
	ix.Put(h(3), Location{PackID: packIDHex(4), Offset: 5, Len: 6, RawLen: 7})
	if err := ix.Save(ctx, store, "set-1"); err != nil {
		t.Fatal(err)
	}
	got, err := LoadIndex(ctx, store, "set-1")
	if err != nil {
		t.Fatal(err)
	}
	if loc, ok := got.Get(h(3)); !ok || loc.PackID != packIDHex(4) || loc.Offset != 5 {
		t.Fatalf("round-trip location wrong: %+v ok=%v", loc, ok)
	}
}

func TestRebuildIndexFromFooters(t *testing.T) {
	orig := NewIndex()
	pid := packIDHex(1)
	entries := []PackEntry{
		{Hash: h(10), Offset: 0, Len: 50, RawLen: 4096},
		{Hash: h(11), Offset: 50, Len: 60, RawLen: 4096},
	}
	for _, e := range entries {
		orig.Put(e.Hash, Location{PackID: pid, Offset: e.Offset, Len: e.Len, RawLen: e.RawLen})
	}
	rebuilt := RebuildIndex(map[string][]PackEntry{pid: entries})
	if rebuilt.Len() != orig.Len() {
		t.Fatalf("rebuilt len %d != orig %d", rebuilt.Len(), orig.Len())
	}
	for _, e := range entries {
		w, _ := orig.Get(e.Hash)
		g, ok := rebuilt.Get(e.Hash)
		if !ok || g != w {
			t.Fatalf("rebuild mismatch for %x", e.Hash)
		}
	}
}
