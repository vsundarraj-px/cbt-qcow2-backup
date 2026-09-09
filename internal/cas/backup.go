package cas

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"os"
	"time"

	"github.com/kubernetes-csi/external-snapshot-metadata/pkg/api"
	"github.com/kubernetes-csi/external-snapshot-metadata/pkg/iterator"
	snapclient "github.com/kubernetes-csi/external-snapshotter/client/v8/clientset/versioned"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/purestorage/cbt-qcow2-backup/internal/k8s"
	"github.com/purestorage/cbt-qcow2-backup/internal/progress"
)

const bloomObject = "index/bloom.bin"

// Config drives one CAS backup. It mirrors the qcow2 backup.Config but is
// self-contained: the CAS path resolves its own snapshot, detects CBT, and uses
// its own manifest, so the tested qcow2 path is untouched (option B).
type Config struct {
	DevicePath  string
	ScratchDir  string
	Namespace   string
	Snapshot    string
	SourcePVC   string
	BackupSetID string
	ForceFull   bool

	SAName      string
	SANamespace string
	CSIDriver   string

	ChunkSize  int64
	PackSize   int64
	MaxResults int32
	Bloom      bool
	RequireCBT bool
	// SyntheticFullEvery: after this many increments since the last full, write
	// this backup's recipe as a merged (resolved) synthetic full instead of a
	// delta, re-anchoring the chain so restore reads a short chain. 0 = never.
	SyntheticFullEvery int

	Clients iterator.Clients
	Snaps   snapclient.Interface
	Store   Blobstore
	Log     *slog.Logger
}

// Result is the JSON printed on stdout for a CAS backup.
type Result struct {
	Result              string  `json:"result"`
	Format              string  `json:"format"`
	Kind                string  `json:"kind"`
	Index               int     `json:"index"`
	RecipeKey           string  `json:"recipeKey"`
	SnapshotName        string  `json:"snapshotName"`
	SnapshotHandle      string  `json:"snapshotHandle"`
	BaseSnapshotHandle  string  `json:"baseSnapshotHandle,omitempty"`
	VolumeCapacityBytes int64   `json:"volumeCapacityBytes"`
	ChunkSizeBytes      int64   `json:"chunkSizeBytes"`
	BlockMetadataType   string  `json:"blockMetadataType"`
	ChunkCount          int64   `json:"chunkCount"`
	DataChunkCount      int64   `json:"dataChunkCount"`
	ZeroChunkCount      int64   `json:"zeroChunkCount"`
	HoleChunkCount      int64   `json:"holeChunkCount"`
	NewChunkCount       int64   `json:"newChunkCount"`
	LogicalBytes        int64   `json:"logicalBytes"`
	StoredBytes         int64   `json:"storedBytes"`
	PacksWritten        int     `json:"packsWritten"`
	DurationSeconds     float64 `json:"durationSeconds"`
}

// Backup performs one CAS backup. Like the qcow2 Run, the device must already be
// a block device provisioned from the snapshot; this function does not create the
// snapshot or the temp PVC.
func Backup(ctx context.Context, cfg Config) (*Result, error) {
	start := time.Now()
	log := cfg.Log
	if err := os.MkdirAll(cfg.ScratchDir, 0o700); err != nil {
		return nil, fmt.Errorf("cas: create scratch %s: %w", cfg.ScratchDir, err)
	}

	// ---- resolve snapshot + CBT availability ----------------------------
	ref, err := k8s.ResolveSnapshot(ctx, cfg.Snaps, cfg.Namespace, cfg.Snapshot)
	if err != nil {
		return nil, err
	}
	driver := cfg.CSIDriver
	if driver == "" {
		driver = ref.Driver
	}
	cbtOK, err := cbtAvailable(ctx, cfg.Clients, driver)
	if err != nil {
		return nil, err
	}
	if !cbtOK {
		if cfg.RequireCBT {
			return nil, fmt.Errorf("cas: no SnapshotMetadataService for %q and --require-cbt is set", driver)
		}
		log.Warn("no SnapshotMetadataService for driver; CAS will full-scan the device", "driver", driver)
	}
	log.Info("cas: resolved snapshot", "snapshot", ref.Name, "handle", ref.Handle, "driver", driver, "cbt", cbtOK)

	// ---- open device ----------------------------------------------------
	src, err := os.OpenFile(cfg.DevicePath, os.O_RDONLY, 0)
	if err != nil {
		return nil, fmt.Errorf("cas: open device %s: %w", cfg.DevicePath, err)
	}
	defer src.Close()
	devSize, err := deviceSize(src)
	if err != nil {
		return nil, err
	}

	// ---- decide full vs incremental -------------------------------------
	m, err := LoadManifest(ctx, cfg.Store, cfg.BackupSetID)
	switch {
	case err == ErrNoManifest:
		m = nil
	case err != nil:
		return nil, err
	}

	kind := KindFull
	chunkSize := cfg.ChunkSize
	var parentIndex *int
	var baseHandle string

	switch {
	case m != nil && cfg.ForceFull:
		return nil, fmt.Errorf("cas: backup set %s exists; --full needs a new backup set id", cfg.BackupSetID)
	case m == nil:
		if chunkSize <= 0 {
			return nil, fmt.Errorf("cas: --dedup-chunk-size must be > 0")
		}
	default:
		if !cbtOK {
			return nil, fmt.Errorf("cas: set %s exists but the driver has no SnapshotMetadataService; "+
				"an incremental needs CBT. Start a new backup set for a full", cfg.BackupSetID)
		}
		chunkSize = m.ChunkSizeBytes
		if m.VolumeCapacityBytes != devSize {
			return nil, fmt.Errorf("cas: set capacity %d but device is %d; a resized volume needs a new set",
				m.VolumeCapacityBytes, devSize)
		}
		head := m.Head()
		ok, err := cfg.Store.Exists(ctx, cfg.Store.Key(cfg.BackupSetID, head.RecipeKey))
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, fmt.Errorf("cas: head recipe %s missing from the store; start a new set", head.RecipeKey)
		}
		if head.SnapshotHandle == ref.Handle {
			return nil, fmt.Errorf("cas: snapshot %s is already the chain head", ref.Name)
		}
		kind = KindIncremental
		baseHandle = head.SnapshotHandle
		parentIndex = IntPtr(head.Index)
	}
	if m == nil {
		m = NewManifest(cfg.BackupSetID, cfg.Namespace, cfg.SourcePVC, driver, devSize, chunkSize, cfg.PackSize)
	}
	index := m.NextIndex()

	// ---- load index + bloom, build the recipe ---------------------------
	ix, err := LoadIndex(ctx, cfg.Store, cfg.BackupSetID)
	if err != nil {
		return nil, err
	}
	var bloom *Bloom
	if cfg.Bloom {
		bloom = NewBloom(int64(ix.Len())+ChunkCountFor(devSize, chunkSize), 0.01)
		// seed from the known index so a "maybe present" can short-circuit lookups
		ix.each(func(h [32]byte) { bloom.Add(h) })
	}

	grid := NewGrid(chunkSize, devSize)
	rec := NewRecipe(chunkSize, devSize, kind == KindIncremental)

	c := &chunker{
		ctx: ctx, grid: grid, src: src, store: cfg.Store, setID: cfg.BackupSetID,
		ix: ix, bloom: bloom, rec: rec, scratch: cfg.ScratchDir, packSize: cfg.PackSize,
		buf: make([]byte, chunkSize), seen: make(map[[32]byte]struct{}),
		rep: progress.New(log, "cas-backup", devSize), log: log,
	}

	log.Info("cas: planned backup", "kind", kind, "index", index, "chunks", grid.ChunkCount, "chunkSize", chunkSize)

	// ---- copy data ------------------------------------------------------
	mdTypeName := "FULL_SCAN"
	if cbtOK {
		em := &casEmitter{c: c, grid: grid, srcSize: devSize}
		args := iterator.Args{
			Clients:      cfg.Clients,
			Emitter:      em,
			Namespace:    cfg.Namespace,
			SnapshotName: cfg.Snapshot,
			CSIDriver:    driver,
			SANamespace:  cfg.SANamespace,
			SAName:       cfg.SAName,
			MaxResults:   cfg.MaxResults,
		}
		if kind == KindIncremental {
			args.PrevSnapshotID = baseHandle
		}
		if err := iterator.GetSnapshotMetadata(ctx, args); err != nil {
			c.abort()
			return nil, fmt.Errorf("cas: cbt stream: %w", err)
		}
		mdTypeName = blockMetadataTypeName(em.mdType)
	} else {
		for i := int64(0); i < grid.ChunkCount; i++ {
			if err := c.processChunk(i); err != nil {
				c.abort()
				return nil, fmt.Errorf("cas: full scan: %w", err)
			}
		}
	}

	// ---- finalize the open pack, persist index + bloom ------------------
	if err := c.finalizeOpenPack(); err != nil {
		return nil, err
	}
	c.rep.Done(devSize, func() []any {
		return []any{"data", c.dataChunks, "zero", c.zeroChunks, "new", c.newChunks,
			"storedBytes", c.storedBytes, "packs", c.packsWritten}
	})
	if err := ix.Save(ctx, cfg.Store, cfg.BackupSetID); err != nil {
		return nil, err
	}
	if bloom != nil {
		var bb bytes.Buffer
		if err := bloom.Encode(&bb); err != nil {
			return nil, err
		}
		if err := cfg.Store.PutBytes(ctx, cfg.Store.Key(cfg.BackupSetID, bloomObject), bb.Bytes()); err != nil {
			return nil, err
		}
	}

	// ---- synthetic full (specs/003-cas-sparse-recipe §B) ----------------
	// After N increments since the last full, resolve the chain into one full
	// recipe (metadata only -- packs/index already hold every chunk) and write
	// THAT, re-anchoring the chain so a later restore reads a short chain.
	finalRec := rec
	if kind == KindIncremental && cfg.SyntheticFullEvery > 0 {
		lastFull := lastFullIndex(m)
		if index-lastFull >= cfg.SyntheticFullEvery {
			merged, err := synthesizeFull(ctx, cfg.Store, cfg.BackupSetID, m, lastFull, rec, chunkSize, devSize)
			if err != nil {
				return nil, fmt.Errorf("cas: synthesize full at index %d: %w", index, err)
			}
			finalRec = merged
			kind = KindFull
			log.Info("cas: synthetic full", "index", index, "mergedFrom", fmt.Sprintf("%d..%d", lastFull, index-1),
				"everyN", cfg.SyntheticFullEvery, "dataChunks", merged.DataChunkCount())
		}
	}
	rec = finalRec

	// ---- write the recipe ----------------------------------------------
	var rb bytes.Buffer
	if err := rec.Encode(&rb); err != nil {
		return nil, err
	}
	recipeSum := sha256.Sum256(rb.Bytes())
	recipeKey := fmt.Sprintf("recipes/%05d.recipe", index)
	if err := cfg.Store.PutBytes(ctx, cfg.Store.Key(cfg.BackupSetID, recipeKey), rb.Bytes()); err != nil {
		return nil, err
	}

	// ---- commit the manifest (last, so it only ever points at complete data)
	data, zero, hole := rec.Counts()
	entry := Entry{
		Index:               index,
		Kind:                kind,
		ParentIndex:         parentIndex,
		RecipeKey:           recipeKey,
		RecipeSHA256:        hex.EncodeToString(recipeSum[:]),
		SnapshotNamespace:   cfg.Namespace,
		SnapshotName:        ref.Name,
		SnapshotHandle:      ref.Handle,
		BaseSnapshotHandle:  baseHandle,
		VolumeCapacityBytes: devSize,
		BlockMetadataType:   mdTypeName,
		ChunkCount:          grid.ChunkCount,
		DataChunkCount:      data,
		ZeroChunkCount:      zero,
		HoleChunkCount:      hole,
		NewChunkCount:       c.newChunks,
		LogicalBytes:        c.logicalBytes,
		StoredBytes:         c.storedBytes,
		CreatedAt:           time.Now().UTC(),
	}
	if err := m.Append(entry); err != nil {
		return nil, err
	}
	if err := m.Save(ctx, cfg.Store); err != nil {
		return nil, err
	}

	log.Info("cas: backup complete", "kind", kind, "index", index,
		"data", data, "zero", zero, "hole", hole, "new", c.newChunks,
		"storedBytes", c.storedBytes, "packs", c.packsWritten)

	return &Result{
		Result: "ok", Format: ManifestFormat, Kind: kind, Index: index,
		RecipeKey: recipeKey, SnapshotName: ref.Name, SnapshotHandle: ref.Handle,
		BaseSnapshotHandle: baseHandle, VolumeCapacityBytes: devSize, ChunkSizeBytes: chunkSize,
		BlockMetadataType: mdTypeName, ChunkCount: grid.ChunkCount,
		DataChunkCount: data, ZeroChunkCount: zero, HoleChunkCount: hole,
		NewChunkCount: c.newChunks, LogicalBytes: c.logicalBytes, StoredBytes: c.storedBytes,
		PacksWritten: c.packsWritten, DurationSeconds: time.Since(start).Seconds(),
	}, nil
}

// lastFullIndex returns the index of the newest full entry (0 if only the base).
func lastFullIndex(m *Manifest) int {
	for i := len(m.Entries) - 1; i >= 0; i-- {
		if m.Entries[i].Kind == KindFull {
			return m.Entries[i].Index
		}
	}
	return 0
}

// synthesizeFull composes the chain [lastFull..head] plus this backup's delta
// into a single resolved full recipe (topmost non-HOLE per position wins). It is
// metadata only -- every referenced chunk already lives in the set's packs/index.
func synthesizeFull(ctx context.Context, store Blobstore, setID string, m *Manifest, lastFull int, delta *Recipe, chunkSize, capacity int64) (*Recipe, error) {
	chain := make([]*Recipe, 0, m.Head().Index-lastFull+2)
	for i := lastFull; i <= m.Head().Index; i++ {
		e := m.Entries[i]
		b, err := store.GetBytes(ctx, store.Key(setID, e.RecipeKey))
		if err != nil {
			return nil, fmt.Errorf("cas: read recipe %s: %w", e.RecipeKey, err)
		}
		r, err := DecodeRecipe(bytes.NewReader(b))
		if err != nil {
			return nil, err
		}
		chain = append(chain, r)
	}
	chain = append(chain, delta) // newest layer = this backup's delta

	full := NewRecipe(chunkSize, capacity, false)
	seen := make(map[int64]struct{})
	positions := make([]int64, 0)
	for _, r := range chain {
		for _, i := range r.Touched() {
			if _, ok := seen[i]; !ok {
				seen[i] = struct{}{}
				positions = append(positions, i)
			}
		}
	}
	for _, i := range positions {
		for k := len(chain) - 1; k >= 0; k-- {
			t, h := chain[k].At(i)
			if t == ChunkHole {
				continue
			}
			if t == ChunkData {
				full.SetData(i, h)
			} else {
				full.SetZero(i)
			}
			break
		}
	}
	return full, nil
}

// chunker turns touched grid chunks into deduped, packed chunks + recipe entries.
// v1 is single-threaded (correctness first); a pipeline is a later optimization.
type chunker struct {
	ctx      context.Context
	grid     Grid
	src      io.ReaderAt
	store    Blobstore
	setID    string
	ix       *Index
	bloom    *Bloom
	rec      *Recipe
	scratch  string
	packSize int64
	buf      []byte
	seen     map[[32]byte]struct{} // hashes stored or confirmed this run
	pw       *PackWriter
	rep      *progress.Reporter
	log      *slog.Logger

	dataChunks   int64
	zeroChunks   int64
	newChunks    int64
	storedBytes  int64
	logicalBytes int64
	packsWritten int
}

// processChunk reads chunk i in full, classifies it, and (for new data) stores it.
func (c *chunker) processChunk(i int64) error {
	if err := c.ctx.Err(); err != nil {
		return err
	}
	off, length := c.grid.Range(i)
	b := c.buf[:length]
	if _, err := c.src.ReadAt(b, off); err != nil {
		return fmt.Errorf("read chunk %d at %d: %w", i, off, err)
	}
	c.logicalBytes += length

	if isZero(b) {
		// A changed region that reads as zeros is ZERO -- overrides parent, never
		// skipped (principle I / §5.1).
		c.rec.SetZero(i)
		c.zeroChunks++
		c.report(off + length)
		return nil
	}
	h := sha256.Sum256(b)
	c.rec.SetData(i, h)
	c.dataChunks++
	if err := c.store1(h, b); err != nil {
		return err
	}
	c.report(off + length)
	return nil
}

// report emits time-throttled progress. pos is the current volume offset, so the
// percentage advances through the volume for both the CBT and full-scan paths.
func (c *chunker) report(pos int64) {
	c.rep.Tick(pos, func() []any {
		return []any{
			"data", c.dataChunks, "zero", c.zeroChunks, "new", c.newChunks,
			"storedBytes", c.storedBytes, "packs", c.packsWritten,
		}
	})
}

// store1 stores a data chunk unless it is already known (dedup).
func (c *chunker) store1(h [32]byte, b []byte) error {
	if _, ok := c.seen[h]; ok {
		return nil
	}
	// Bloom "maybe present" -> consult the index; "definitely new" -> skip the lookup.
	if c.bloom == nil || c.bloom.Test(h) {
		if _, ok := c.ix.Get(h); ok {
			c.seen[h] = struct{}{}
			return nil
		}
	}
	if c.pw == nil {
		pw, err := NewPackWriter(c.scratch)
		if err != nil {
			return err
		}
		c.pw = pw
	}
	e, err := c.pw.Add(h, b)
	if err != nil {
		return err
	}
	c.seen[h] = struct{}{}
	if c.bloom != nil {
		c.bloom.Add(h)
	}
	c.newChunks++
	c.storedBytes += e.Len
	if c.pw.Size() >= c.packSize {
		return c.finalizeOpenPack()
	}
	return nil
}

// finalizeOpenPack seals the current pack (if any), uploads it, and records its
// chunks in the index.
func (c *chunker) finalizeOpenPack() error {
	if c.pw == nil {
		return nil
	}
	packID, entries, localPath, err := c.pw.Finish()
	if err != nil {
		return err
	}
	key := c.store.Key(c.setID, PackObjectName(packID))
	if _, _, err := c.store.PutFile(c.ctx, key, localPath); err != nil {
		_ = os.Remove(localPath)
		return fmt.Errorf("cas: upload pack %s: %w", packID, err)
	}
	_ = os.Remove(localPath)
	for _, e := range entries {
		c.ix.Put(e.Hash, Location{PackID: packID, Offset: e.Offset, Len: e.Len, RawLen: e.RawLen})
	}
	c.packsWritten++
	c.pw = nil
	if c.log != nil {
		c.log.Info("cas: pack written", "pack", packID[:12], "chunks", len(entries), "totalPacks", c.packsWritten)
	}
	return nil
}

func (c *chunker) abort() {
	if c.pw != nil {
		c.pw.Abort()
		c.pw = nil
	}
}

// casEmitter implements iterator.IteratorEmitter for the CAS path. Its tuple
// validation mirrors internal/emitter (constitution III); it is duplicated here
// deliberately so the tested qcow2 emitter stays frozen. Every tuple is validated
// before any chunk is read.
type casEmitter struct {
	c       *chunker
	grid    Grid
	srcSize int64

	capacity  int64
	mdType    api.BlockMetadataType
	seenAny   bool
	cursor    int64 // byte cursor: extents must be strictly increasing
	nextChunk int64 // first grid chunk not yet processed
}

func (e *casEmitter) SnapshotMetadataIteratorRecord(recordNumber int, md iterator.IteratorMetadata) error {
	if !e.seenAny {
		if md.VolumeCapacityBytes <= 0 {
			return fmt.Errorf("cas: driver reported volume capacity %d", md.VolumeCapacityBytes)
		}
		if md.BlockMetadataType != api.BlockMetadataType_FIXED_LENGTH &&
			md.BlockMetadataType != api.BlockMetadataType_VARIABLE_LENGTH {
			return fmt.Errorf("cas: unusable block metadata type %v", md.BlockMetadataType)
		}
		if e.srcSize > 0 && e.srcSize != md.VolumeCapacityBytes {
			return fmt.Errorf("cas: device is %d bytes but the driver reports %d", e.srcSize, md.VolumeCapacityBytes)
		}
		e.capacity = md.VolumeCapacityBytes
		e.mdType = md.BlockMetadataType
		e.seenAny = true
	} else {
		if md.VolumeCapacityBytes != e.capacity {
			return fmt.Errorf("cas: volume capacity changed mid-stream: %d then %d", e.capacity, md.VolumeCapacityBytes)
		}
		if md.BlockMetadataType != e.mdType {
			return fmt.Errorf("cas: block metadata type changed mid-stream")
		}
	}

	for i, bm := range md.BlockMetadata {
		if bm == nil {
			return fmt.Errorf("cas: record %d entry %d is nil", recordNumber, i)
		}
		if bm.SizeBytes <= 0 {
			return fmt.Errorf("cas: record %d entry %d has size %d", recordNumber, i, bm.SizeBytes)
		}
		if bm.ByteOffset < 0 {
			return fmt.Errorf("cas: record %d entry %d has offset %d", recordNumber, i, bm.ByteOffset)
		}
		end := bm.ByteOffset + bm.SizeBytes
		if end < 0 || end > e.capacity {
			return fmt.Errorf("cas: record %d entry %d spans [%d,%d) past capacity %d",
				recordNumber, i, bm.ByteOffset, end, e.capacity)
		}
		if bm.ByteOffset < e.cursor {
			return fmt.Errorf("cas: record %d entry %d offset %d regresses before cursor %d",
				recordNumber, i, bm.ByteOffset, e.cursor)
		}

		first, last := e.grid.TouchedByExtent(bm.ByteOffset, bm.SizeBytes)
		if first < e.nextChunk {
			first = e.nextChunk
		}
		for ci := first; ci <= last; ci++ {
			if err := e.c.processChunk(ci); err != nil {
				return err
			}
		}
		if last+1 > e.nextChunk {
			e.nextChunk = last + 1
		}
		e.cursor = end
	}
	return nil
}

func (e *casEmitter) SnapshotMetadataIteratorDone(numberRecords int) error { return nil }

// ---- small helpers (kept local so the qcow2 packages stay untouched) ------

func cbtAvailable(ctx context.Context, c iterator.Clients, driver string) (bool, error) {
	_, err := c.SmsCRClient.CbtV1beta1().SnapshotMetadataServices().Get(ctx, driver, metav1.GetOptions{})
	switch {
	case err == nil:
		return true, nil
	case apierrors.IsNotFound(err), meta.IsNoMatchError(err):
		return false, nil
	default:
		return false, fmt.Errorf("cas: check SnapshotMetadataService %q: %w", driver, err)
	}
}

func blockMetadataTypeName(t api.BlockMetadataType) string {
	switch t {
	case api.BlockMetadataType_FIXED_LENGTH:
		return "FIXED_LENGTH"
	case api.BlockMetadataType_VARIABLE_LENGTH:
		return "VARIABLE_LENGTH"
	default:
		return "UNKNOWN"
	}
}

func deviceSize(f *os.File) (int64, error) {
	n, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return 0, fmt.Errorf("cas: size of %s: %w", f.Name(), err)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return 0, fmt.Errorf("cas: rewind %s: %w", f.Name(), err)
	}
	if n <= 0 {
		return 0, fmt.Errorf("cas: %s reports size %d; is it a block device?", f.Name(), n)
	}
	return n, nil
}
