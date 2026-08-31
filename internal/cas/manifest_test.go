package cas

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/purestorage/cbt-qcow2-backup/internal/objstore"
)

const testCap = 10 * (256 << 10) // 10 chunks at 256 KiB

func fullEntry() Entry {
	return Entry{
		Index: 0, Kind: KindFull, RecipeKey: "recipes/00000.recipe",
		RecipeSHA256:        strings.Repeat("a", 64),
		SnapshotName:        "snap-0",
		SnapshotHandle:      "h0",
		VolumeCapacityBytes: testCap,
		BlockMetadataType:   "FIXED_LENGTH",
		ChunkCount:          10, DataChunkCount: 6, ZeroChunkCount: 4, NewChunkCount: 6,
	}
}

func incrEntry() Entry {
	return Entry{
		Index: 1, Kind: KindIncremental, ParentIndex: IntPtr(0),
		RecipeKey:           "recipes/00001.recipe",
		RecipeSHA256:        strings.Repeat("b", 64),
		SnapshotName:        "snap-1",
		SnapshotHandle:      "h1",
		BaseSnapshotHandle:  "h0",
		VolumeCapacityBytes: testCap,
		BlockMetadataType:   "FIXED_LENGTH",
		ChunkCount:          10, DataChunkCount: 2, HoleChunkCount: 8, NewChunkCount: 1,
	}
}

func newTestManifest() *Manifest {
	return NewManifest("set-1", "ns", "pvc", "driver", testCap, 256<<10, 256<<20)
}

func TestManifestAppendAndValidate(t *testing.T) {
	m := newTestManifest()
	if err := m.Append(fullEntry()); err != nil {
		t.Fatalf("append full: %v", err)
	}
	if err := m.Append(incrEntry()); err != nil {
		t.Fatalf("append incr: %v", err)
	}
	if m.Head().Index != 1 || m.NextIndex() != 2 {
		t.Fatal("head/nextindex wrong")
	}
}

func TestManifestRejectsFullWithHoles(t *testing.T) {
	m := newTestManifest()
	e := fullEntry()
	e.HoleChunkCount = 3
	if err := m.Append(e); err == nil {
		t.Fatal("full with holes must be rejected")
	}
}

func TestManifestRejectsBrokenChain(t *testing.T) {
	m := newTestManifest()
	if err := m.Append(fullEntry()); err != nil {
		t.Fatal(err)
	}
	e := incrEntry()
	e.BaseSnapshotHandle = "wrong"
	if err := m.Append(e); err == nil {
		t.Fatal("incremental with wrong base handle must be rejected")
	}
}

func TestManifestJSONRoundTrip(t *testing.T) {
	m := newTestManifest()
	_ = m.Append(fullEntry())
	_ = m.Append(incrEntry())
	b, err := m.MarshalIndent()
	if err != nil {
		t.Fatal(err)
	}
	got, err := UnmarshalManifest(b)
	if err != nil {
		t.Fatal(err)
	}
	if got.BackupSetID != "set-1" || len(got.Entries) != 2 || got.ChunkSizeBytes != 256<<10 {
		t.Fatalf("round-trip mismatch: %+v", got)
	}
}

func TestManifestLoadMissing(t *testing.T) {
	store, err := objstore.NewFS(objstore.FSConfig{Root: t.TempDir(), Prefix: "cbt"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := LoadManifest(context.Background(), store, "nope"); !errors.Is(err, ErrNoManifest) {
		t.Fatalf("want ErrNoManifest, got %v", err)
	}
}

func TestManifestSaveLoad(t *testing.T) {
	store, err := objstore.NewFS(objstore.FSConfig{Root: t.TempDir(), Prefix: "cbt"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	m := newTestManifest()
	_ = m.Append(fullEntry())
	if err := m.Save(ctx, store); err != nil {
		t.Fatal(err)
	}
	got, err := LoadManifest(ctx, store, "set-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Entries) != 1 || got.Entries[0].SnapshotHandle != "h0" {
		t.Fatalf("save/load mismatch: %+v", got)
	}
}
