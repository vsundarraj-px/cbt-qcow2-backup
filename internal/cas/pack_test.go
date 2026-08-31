package cas

import (
	"bytes"
	"context"
	"crypto/sha256"
	"os"
	"testing"

	"github.com/purestorage/cbt-qcow2-backup/internal/objstore"
)

func TestPackWriteFooterAndRangedRead(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()

	chunks := [][]byte{
		bytes.Repeat([]byte{1}, 4096),
		append([]byte("hello world"), bytes.Repeat([]byte{7}, 1000)...),
		bytes.Repeat([]byte{0xAB}, 300000), // > default; still one chunk blob
	}
	hashes := make([][32]byte, len(chunks))
	for i, c := range chunks {
		hashes[i] = sha256.Sum256(c)
	}

	pw, err := NewPackWriter(dir)
	if err != nil {
		t.Fatal(err)
	}
	entries := make([]PackEntry, len(chunks))
	for i, c := range chunks {
		e, err := pw.Add(hashes[i], c)
		if err != nil {
			t.Fatal(err)
		}
		entries[i] = e
	}
	if pw.Count() != 3 {
		t.Fatalf("count = %d, want 3", pw.Count())
	}
	packID, gotEntries, localPath, err := pw.Finish()
	if err != nil {
		t.Fatal(err)
	}
	if len(packID) != 64 {
		t.Fatalf("pack id should be a 64-hex sha256, got %q", packID)
	}
	if len(gotEntries) != 3 {
		t.Fatalf("entries = %d, want 3", len(gotEntries))
	}

	// Footer parsed from the raw file must match the entries we recorded.
	raw, err := os.ReadFile(localPath)
	if err != nil {
		t.Fatal(err)
	}
	footer, err := DecodeFooter(raw)
	if err != nil {
		t.Fatalf("decode footer: %v", err)
	}
	for i := range entries {
		if footer[i] != entries[i] {
			t.Fatalf("footer[%d]=%+v != entry %+v", i, footer[i], entries[i])
		}
	}

	// Upload the pack and read each chunk back via a ranged read.
	store, err := objstore.NewFS(objstore.FSConfig{Root: t.TempDir(), Prefix: "cbt"})
	if err != nil {
		t.Fatal(err)
	}
	key := store.Key("set-1", PackObjectName(packID))
	if _, _, err := store.PutFile(ctx, key, localPath); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(localPath)

	for i, c := range chunks {
		got, err := ReadChunk(ctx, store, key, entries[i])
		if err != nil {
			t.Fatalf("read chunk %d: %v", i, err)
		}
		if !bytes.Equal(got, c) {
			t.Fatalf("chunk %d round-trip mismatch", i)
		}
	}
}

func TestPackIDIsContentAddressed(t *testing.T) {
	dir := t.TempDir()
	build := func() string {
		pw, err := NewPackWriter(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, b := range [][]byte{[]byte("aaaa"), []byte("bbbb")} {
			if _, err := pw.Add(sha256.Sum256(b), b); err != nil {
				t.Fatal(err)
			}
		}
		id, _, path, err := pw.Finish()
		if err != nil {
			t.Fatal(err)
		}
		_ = os.Remove(path)
		return id
	}
	if build() != build() {
		t.Fatal("identical packs must produce identical (content-addressed) ids")
	}
}

func TestDecodeFooterRejectsGarbage(t *testing.T) {
	if _, err := DecodeFooter([]byte("not a pack")); err == nil {
		t.Fatal("expected error on non-pack bytes")
	}
}
