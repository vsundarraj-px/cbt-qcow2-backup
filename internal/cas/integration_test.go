package cas

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/purestorage/cbt-qcow2-backup/internal/objstore"
)

// backupDevice runs the real CAS data path (chunker -> pack -> index -> recipe ->
// manifest) over a device file, without the k8s/iterator front matter that
// cas.Backup adds (that thin wrapper is covered by the on-cluster acceptance
// tests). For a full, every chunk is processed; for an incremental, only the
// chunks selected by touched() are processed (the rest stay HOLE), simulating a
// CBT delta.
func backupDevice(t *testing.T, ctx context.Context, store Blobstore, setID string, prev *Manifest,
	devPath string, chunkSize, packSize int64, incremental bool, touched func(i int64) bool,
	snapName, snapHandle, baseHandle string) *Manifest {
	t.Helper()

	src, err := os.Open(devPath)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	size, err := deviceSize(src)
	if err != nil {
		t.Fatal(err)
	}

	grid := NewGrid(chunkSize, size)
	ix, err := LoadIndex(ctx, store, setID)
	if err != nil {
		t.Fatal(err)
	}
	rec := NewRecipe(chunkSize, size, incremental)
	c := &chunker{
		ctx: ctx, grid: grid, src: src, store: store, setID: setID,
		ix: ix, rec: rec, scratch: t.TempDir(), packSize: packSize,
		buf: make([]byte, chunkSize), seen: make(map[[32]byte]struct{}),
	}
	for i := int64(0); i < grid.ChunkCount; i++ {
		if !incremental || touched(i) {
			if err := c.processChunk(i); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := c.finalizeOpenPack(); err != nil {
		t.Fatal(err)
	}
	if err := ix.Save(ctx, store, setID); err != nil {
		t.Fatal(err)
	}

	var rb bytes.Buffer
	if err := rec.Encode(&rb); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(rb.Bytes())

	m := prev
	if m == nil {
		m = NewManifest(setID, "ns", "pvc", "driver", size, chunkSize, packSize)
	}
	index := m.NextIndex()
	recipeKey := fmt.Sprintf("recipes/%05d.recipe", index)
	if err := store.PutBytes(ctx, store.Key(setID, recipeKey), rb.Bytes()); err != nil {
		t.Fatal(err)
	}
	data, zero, hole := rec.Counts()
	kind := KindFull
	var parent *int
	if incremental {
		kind = KindIncremental
		parent = IntPtr(index - 1)
	}
	if err := m.Append(Entry{
		Index: index, Kind: kind, ParentIndex: parent,
		RecipeKey: recipeKey, RecipeSHA256: hex.EncodeToString(sum[:]),
		SnapshotName: snapName, SnapshotHandle: snapHandle, BaseSnapshotHandle: baseHandle,
		VolumeCapacityBytes: size, BlockMetadataType: "FIXED_LENGTH",
		ChunkCount: grid.ChunkCount, DataChunkCount: data, ZeroChunkCount: zero, HoleChunkCount: hole,
		NewChunkCount: c.newChunks, LogicalBytes: c.logicalBytes, StoredBytes: c.storedBytes,
		CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := m.Save(ctx, store); err != nil {
		t.Fatal(err)
	}
	return m
}

func writeDevice(t *testing.T, path string, b []byte) {
	t.Helper()
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// restoreTo runs cas.Restore onto a fresh target pre-filled with 0xFF garbage
// (to prove the restore actually overwrites) and returns the resulting bytes.
func restoreTo(t *testing.T, ctx context.Context, store Blobstore, setID string, index int, capacity int64) []byte {
	t.Helper()
	out := filepath.Join(t.TempDir(), "restored.img")
	writeDevice(t, out, bytes.Repeat([]byte{0xFF}, int(capacity)))
	if _, err := Restore(ctx, RestoreConfig{
		DevicePath: out, BackupSetID: setID, Index: index, ZeroTarget: true, Verify: true,
		Store: store, Log: slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn})),
	}); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func newStore(t *testing.T) Blobstore {
	t.Helper()
	s, err := objstore.NewFS(objstore.FSConfig{Root: t.TempDir(), Prefix: "cbt"})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestFullBackupRestoreRoundTripAndDedup(t *testing.T) {
	ctx := context.Background()
	store := newStore(t)
	const cs = 4096
	// 5 chunks: data, zero, data, data, and a duplicate of chunk 0 (dedup).
	dev := bytes.Join([][]byte{
		bytes.Repeat([]byte{1}, cs),
		bytes.Repeat([]byte{0}, cs),
		bytes.Repeat([]byte{2}, cs),
		bytes.Repeat([]byte{3}, cs),
		bytes.Repeat([]byte{1}, cs), // identical to chunk 0
	}, nil)
	devPath := filepath.Join(t.TempDir(), "v0.img")
	writeDevice(t, devPath, dev)

	m := backupDevice(t, ctx, store, "set-1", nil, devPath, cs, 128<<20, false, nil, "snap-0", "h0", "")

	e := m.Entries[0]
	if e.DataChunkCount != 4 || e.ZeroChunkCount != 1 {
		t.Fatalf("data=%d zero=%d, want 4/1", e.DataChunkCount, e.ZeroChunkCount)
	}
	if e.NewChunkCount != 3 {
		t.Fatalf("newChunkCount = %d, want 3 (chunk 4 dedups against chunk 0)", e.NewChunkCount)
	}

	got := restoreTo(t, ctx, store, "set-1", -1, int64(len(dev)))
	if !bytes.Equal(got, dev) {
		t.Fatal("full restore is not byte-identical to the source")
	}
}

func TestIncrementalZeroedRegionOverridesParent(t *testing.T) {
	ctx := context.Background()
	store := newStore(t)
	const cs = 4096
	mk := func(c2 byte) []byte {
		return bytes.Join([][]byte{
			bytes.Repeat([]byte{1}, cs),
			bytes.Repeat([]byte{7}, cs),
			bytes.Repeat([]byte{c2}, cs), // chunk 2 varies
			bytes.Repeat([]byte{3}, cs),
		}, nil)
	}
	v0 := mk(9) // chunk 2 = data (9s)
	v1 := mk(0) // chunk 2 = ZEROED; everything else unchanged
	capacity := int64(len(v0))

	// Full backup of v0.
	v0Path := filepath.Join(t.TempDir(), "v0.img")
	writeDevice(t, v0Path, v0)
	m := backupDevice(t, ctx, store, "set-1", nil, v0Path, cs, 128<<20, false, nil, "snap-0", "h0", "")

	// Incremental: only chunk 2 changed (now zero). CBT would report just that.
	v1Path := filepath.Join(t.TempDir(), "v1.img")
	writeDevice(t, v1Path, v1)
	m = backupDevice(t, ctx, store, "set-1", m, v1Path, cs, 128<<20, true,
		func(i int64) bool { return i == 2 }, "snap-1", "h1", "h0")

	if m.Entries[1].ZeroChunkCount != 1 || m.Entries[1].HoleChunkCount != 3 {
		t.Fatalf("incremental zero=%d hole=%d, want 1/3", m.Entries[1].ZeroChunkCount, m.Entries[1].HoleChunkCount)
	}

	// Restore the incremental. Chunk 2 must be ZEROS (override), not the parent's
	// 9s -- the §5.1 correctness guarantee. Other chunks inherit v0 via HOLE.
	got := restoreTo(t, ctx, store, "set-1", 1, capacity)
	if !bytes.Equal(got, v1) {
		t.Fatal("incremental restore mismatch: zeroed region did not override parent, or HOLE inheritance is wrong")
	}
	// And restoring the base still yields v0.
	if got0 := restoreTo(t, ctx, store, "set-1", 0, capacity); !bytes.Equal(got0, v0) {
		t.Fatal("restoring the base index no longer yields v0")
	}
}

// TestSyntheticFullMergesChain proves synthesizeFull composes [full..head]+delta
// into one resolved full: HOLE inherits the ancestor, DATA/ZERO from the delta win.
func TestSyntheticFullMergesChain(t *testing.T) {
	ctx := context.Background()
	store := newStore(t)
	const cs = 4096
	dev0 := bytes.Join([][]byte{
		bytes.Repeat([]byte{1}, cs),
		bytes.Repeat([]byte{2}, cs),
		bytes.Repeat([]byte{3}, cs),
		bytes.Repeat([]byte{4}, cs),
	}, nil)
	devPath := filepath.Join(t.TempDir(), "v0.img")
	writeDevice(t, devPath, dev0)
	m := backupDevice(t, ctx, store, "s", nil, devPath, cs, 128<<20, false, nil, "snap0", "h0", "")

	// Incremental delta (not yet committed): overwrite p1 -> h(9), free p2.
	delta := NewRecipe(cs, int64(len(dev0)), true)
	delta.SetData(1, h(9))
	delta.SetZero(2)

	merged, err := synthesizeFull(ctx, store, "s", m, 0, delta, cs, int64(len(dev0)))
	if err != nil {
		t.Fatal(err)
	}
	if merged.Incremental {
		t.Fatal("merged recipe must be a full")
	}
	if tp, _ := merged.At(0); tp != ChunkData { // inherited from base
		t.Fatalf("p0 = %v, want DATA (inherited)", tp)
	}
	if tp, hh := merged.At(1); tp != ChunkData || hh != h(9) { // delta overwrite
		t.Fatalf("p1 = %v,%x, want DATA h(9)", tp, hh)
	}
	if tp, _ := merged.At(2); tp != ChunkZero { // delta free
		t.Fatalf("p2 = %v, want ZERO", tp)
	}
	if tp, _ := merged.At(3); tp != ChunkData { // inherited from base
		t.Fatalf("p3 = %v, want DATA (inherited)", tp)
	}
	if _, _, hole := merged.Counts(); hole != 0 {
		t.Fatalf("merged full has %d holes, want 0", hole)
	}
}

// TestChainToReanchorsAtSyntheticFull checks ChainTo stops at the nearest full.
func TestChainToReanchorsAtSyntheticFull(t *testing.T) {
	m := &Manifest{Entries: []Entry{
		{Index: 0, Kind: KindFull},
		{Index: 1, Kind: KindIncremental},
		{Index: 2, Kind: KindFull}, // synthetic re-anchor
		{Index: 3, Kind: KindIncremental},
	}}
	cases := []struct {
		to, wantFirst, wantLen int
	}{
		{to: 3, wantFirst: 2, wantLen: 2},
		{to: 2, wantFirst: 2, wantLen: 1},
		{to: 1, wantFirst: 0, wantLen: 2},
		{to: 0, wantFirst: 0, wantLen: 1},
	}
	for _, c := range cases {
		chain, err := m.ChainTo(c.to)
		if err != nil {
			t.Fatalf("ChainTo(%d): %v", c.to, err)
		}
		if len(chain) != c.wantLen || chain[0].Index != c.wantFirst {
			t.Fatalf("ChainTo(%d) = first %d len %d, want first %d len %d",
				c.to, chain[0].Index, len(chain), c.wantFirst, c.wantLen)
		}
	}
}
