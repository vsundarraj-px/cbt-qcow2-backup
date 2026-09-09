// Package backup orchestrates one backup run: plan, copy, verify, upload, commit.
package backup

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/kubernetes-csi/external-snapshot-metadata/pkg/api"
	"github.com/kubernetes-csi/external-snapshot-metadata/pkg/iterator"

	"github.com/purestorage/cbt-qcow2-backup/internal/compress"
	"github.com/purestorage/cbt-qcow2-backup/internal/emitter"
	"github.com/purestorage/cbt-qcow2-backup/internal/k8s"
	"github.com/purestorage/cbt-qcow2-backup/internal/manifest"
	"github.com/purestorage/cbt-qcow2-backup/internal/nbd"
	"github.com/purestorage/cbt-qcow2-backup/internal/objstore"
	"github.com/purestorage/cbt-qcow2-backup/internal/progress"
	"github.com/purestorage/cbt-qcow2-backup/internal/qemu"

	snapclient "github.com/kubernetes-csi/external-snapshotter/client/v8/clientset/versioned"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ErrCBTUnsupported maps to exit code 3.
var ErrCBTUnsupported = errors.New("CSI driver does not support changed block tracking")

// ErrChainBroken maps to exit code 4.
var ErrChainBroken = errors.New("backup chain integrity failure")

// blockMetadataFullScan is the manifest blockMetadataType recorded when an entry
// was produced by a full device scan rather than from CBT metadata.
const blockMetadataFullScan = "FULL_SCAN"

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

	ClusterSize   int
	ChunkSize     int64
	MaxResults    int32
	LiteralZeroes bool

	// RequireCBT fails the run if the driver has no SnapshotMetadataService,
	// instead of falling back to a full device scan. Set it when incrementals
	// are mandatory and a silent full-size read would be unacceptable.
	RequireCBT bool

	// Compression is the codec applied to the qcow2 object before upload:
	// "zstd" (default) or "none". It compresses the finished file as an opaque
	// blob, so the qcow2's zero clusters are preserved exactly (see the
	// internal/compress package for why qcow2-native compression is unsafe here).
	Compression string

	// Format selects the backup format: "qcow2" (default) or "cas" (the
	// content-addressed dedup format, specs/002-cas-dedup). The fields below
	// apply only to the cas format.
	Format         string
	DedupChunkSize int64 // cas dedup chunk size, immutable per backup set
	PackSize       int64 // cas target pack object size
	Bloom          bool  // cas: enable the Bloom filter dedup accelerator
	// SyntheticFullEvery: cas synthetic-full cadence -- after this many
	// increments since the last full, write a merged full to re-anchor the
	// chain (0 = never).
	SyntheticFullEvery int

	Clients iterator.Clients
	Snaps   snapclient.Interface
	Store   objstore.Store
	Log     *slog.Logger
}

// Result is the JSON printed on stdout.
type Result struct {
	Result              string  `json:"result"`
	Kind                string  `json:"kind"`
	Index               int     `json:"index"`
	ObjectKey           string  `json:"objectKey"`
	SnapshotName        string  `json:"snapshotName"`
	SnapshotHandle      string  `json:"snapshotHandle"`
	BaseSnapshotHandle  string  `json:"baseSnapshotHandle,omitempty"`
	VolumeCapacityBytes int64   `json:"volumeCapacityBytes"`
	BlockMetadataType   string  `json:"blockMetadataType"`
	ExtentCount         int64   `json:"extentCount"`
	BytesFromCBT        int64   `json:"bytesFromCBT"`
	BytesWritten        int64   `json:"bytesWritten"`
	ZeroBytes           int64   `json:"zeroBytes"`
	ImageSizeBytes      int64   `json:"imageSizeBytes"`
	ObjectSizeBytes     int64   `json:"objectSizeBytes"`
	CompressionType     string  `json:"compressionType,omitempty"`
	SHA256              string  `json:"sha256"`
	DurationSeconds     float64 `json:"durationSeconds"`
}

// Run performs one backup. The device at cfg.DevicePath must already be a block
// device provisioned from cfg.Snapshot -- this function does not create the
// snapshot or the temp PVC; deploy/run-backup.sh does that before scheduling us.
func Run(ctx context.Context, cfg Config) (*Result, error) {
	start := time.Now()
	log := cfg.Log

	if err := os.MkdirAll(cfg.ScratchDir, 0o700); err != nil {
		return nil, fmt.Errorf("create scratch dir %s: %w", cfg.ScratchDir, err)
	}

	// ---- Resolve the snapshot we are backing up -------------------------
	ref, err := k8s.ResolveSnapshot(ctx, cfg.Snaps, cfg.Namespace, cfg.Snapshot)
	if err != nil {
		return nil, err
	}
	driver := cfg.CSIDriver
	if driver == "" {
		driver = ref.Driver
	}
	log.Info("resolved snapshot",
		"snapshot", ref.Name, "handle", ref.Handle, "driver", driver)

	cbtOK, err := cbtAvailable(ctx, cfg.Clients, driver)
	if err != nil {
		return nil, err
	}
	if !cbtOK {
		if cfg.RequireCBT {
			return nil, fmt.Errorf("%w: no SnapshotMetadataService CR named %q and --require-cbt is set",
				ErrCBTUnsupported, driver)
		}
		log.Warn("no SnapshotMetadataService for driver; falling back to a full device scan. "+
			"Every allocated byte will be read, and this run cannot be an incremental",
			"driver", driver)
	}

	// ---- Open the source device ----------------------------------------
	src, err := os.OpenFile(cfg.DevicePath, os.O_RDONLY, 0)
	if err != nil {
		return nil, fmt.Errorf("open source device %s: %w", cfg.DevicePath, err)
	}
	defer src.Close()

	devSize, err := emitter.DeviceSize(src)
	if err != nil {
		return nil, err
	}
	log.Info("source device", "path", cfg.DevicePath, "bytes", devSize)

	// ---- Decide full vs incremental ------------------------------------
	m, err := cfg.Store.GetManifest(ctx, cfg.BackupSetID)
	switch {
	case errors.Is(err, objstore.ErrNoManifest):
		m = nil
	case err != nil:
		return nil, err
	}

	kind := manifest.KindFull
	var baseHandle string
	var parentIndex *int

	switch {
	case m != nil && cfg.ForceFull:
		// Invariant 2 in data-model.md allows exactly one full per backup set,
		// so a forced full is a new set, not a restart of this one.
		return nil, fmt.Errorf("%w: backup set %s already exists; --full needs a new backup set ID",
			ErrChainBroken, cfg.BackupSetID)

	case m == nil:
		clusterSize := cfg.ClusterSize
		if clusterSize <= 0 {
			clusterSize = 65536
		}
		m = manifest.New(cfg.BackupSetID, cfg.Namespace, cfg.SourcePVC, driver, devSize, clusterSize)

	default:
		if !cbtOK {
			// The set exists, so this would have to be an incremental -- but a
			// delta needs a changed-block source. A full backup can only be
			// chain entry 0, which this set already has. Refuse rather than
			// silently re-reading the whole device into a set that expects deltas.
			return nil, fmt.Errorf(
				"%w: backup set %s exists but the driver has no SnapshotMetadataService; "+
					"an incremental needs changed-block tracking. Start a new backup set for a full backup",
				ErrCBTUnsupported, cfg.BackupSetID)
		}
		head := m.Head()
		// A manifest entry must never point at a missing object. If one does,
		// the chain cannot be restored and stacking another delta on it would
		// only compound the damage.
		ok, err := cfg.Store.Exists(ctx, cfg.Store.Key(cfg.BackupSetID, head.ObjectKey))
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, fmt.Errorf("%w: head object %s is missing from the bucket; start a new backup set",
				ErrChainBroken, head.ObjectKey)
		}
		if m.VolumeCapacityBytes != devSize {
			return nil, fmt.Errorf(
				"%w: backup set capacity is %d but the device is %d; a resized volume needs a new backup set",
				ErrChainBroken, m.VolumeCapacityBytes, devSize)
		}
		if head.SnapshotHandle == ref.Handle {
			return nil, fmt.Errorf("%w: snapshot %s is already the chain head", ErrChainBroken, ref.Name)
		}
		kind = manifest.KindIncremental
		baseHandle = head.SnapshotHandle
		parentIndex = manifest.IntPtr(head.Index)
	}

	index := m.NextIndex()
	objName := manifest.ObjectKeyFor(index, kind)
	localPath := filepath.Join(cfg.ScratchDir, objName)
	sockPath := filepath.Join(cfg.ScratchDir, "nbd.sock")

	log.Info("planned backup",
		"kind", kind, "index", index, "base", baseHandle, "image", localPath)

	// ---- Build the target image ----------------------------------------
	// No backing file: parentage lives in the manifest and is applied at
	// restore with `qemu-img rebase -u`. research.md R2.
	if err := qemu.Create(ctx, localPath, devSize, m.ClusterSizeBytes); err != nil {
		return nil, err
	}
	defer os.Remove(localPath)

	srv := &qemu.NBDServer{Image: localPath, SocketPath: sockPath}
	if err := srv.Start(ctx); err != nil {
		return nil, err
	}
	stopped := false
	defer func() {
		if !stopped {
			_ = srv.Stop()
		}
	}()

	cli, err := nbd.Dial(ctx, "unix", sockPath, "")
	if err != nil {
		return nil, err
	}
	cli.MaxChunk = cfg.ChunkSize
	cli.LiteralZeroes = cfg.LiteralZeroes

	if cli.Size() != devSize {
		_ = cli.Close()
		return nil, fmt.Errorf("nbd export is %d bytes but the source device is %d", cli.Size(), devSize)
	}
	if !cli.CanWriteZeroes() && !cfg.LiteralZeroes {
		log.Warn("server did not advertise WRITE_ZEROES; falling back to literal zero writes")
	}
	if !cli.CanFlush() {
		// qemu-nbd runs with --cache=writeback. Without FLUSH we cannot claim
		// the image is durable before uploading it.
		_ = cli.Close()
		return nil, fmt.Errorf("nbd export does not support FLUSH; refusing to produce an unverifiable backup")
	}

	em := emitter.New(src, devSize, cli, cfg.ChunkSize)
	rep := progress.New(log, "qcow2-backup", devSize)
	em.Progress = func(cursor, capacity int64, s emitter.Stats) {
		rep.Tick(cursor, func() []any {
			return []any{
				"extents", s.ExtentCount, "bytesFromCBT", s.BytesFromCBT,
				"bytesWritten", s.BytesWritten, "zeroBytes", s.ZeroBytes,
			}
		})
	}

	// ---- Copy the data --------------------------------------------------
	// With CBT, stream exactly the changed (or allocated) ranges. Without it,
	// read the whole device -- the only correct choice when no source can tell
	// us what changed.
	if cbtOK {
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
		if kind == manifest.KindIncremental {
			// Setting PrevSnapshotID selects GetMetadataDelta. It is the CSI handle,
			// not the VolumeSnapshot name.
			args.PrevSnapshotID = baseHandle
		}
		if err := iterator.GetSnapshotMetadata(ctx, args); err != nil {
			_ = cli.Close()
			return nil, fmt.Errorf("cbt stream (cursor %d of %d): %w", em.Cursor(), devSize, err)
		}
	} else {
		log.Info("full device scan (no CBT)", "bytes", devSize)
		if err := em.FullScan(ctx); err != nil {
			_ = cli.Close()
			return nil, fmt.Errorf("full device scan (cursor %d of %d): %w", em.Cursor(), devSize, err)
		}
	}

	stats := em.Stats()
	log.Info("copy complete",
		"extents", stats.ExtentCount, "bytesFromCBT", stats.BytesFromCBT,
		"bytesWritten", stats.BytesWritten, "zeroBytes", stats.ZeroBytes)

	// Close flushes via NBD_CMD_DISC only after our explicit Flush in Done().
	if err := cli.Close(); err != nil {
		return nil, fmt.Errorf("close nbd connection: %w", err)
	}
	if err := srv.Stop(); err != nil {
		return nil, err
	}
	stopped = true

	// ---- Verify, compress, upload, commit -------------------------------
	if err := qemu.Check(ctx, localPath); err != nil {
		return nil, fmt.Errorf("produced image failed qemu-img check: %w", err)
	}
	qemuVer, _ := qemu.Version(ctx)

	imageSize, err := fileSize(localPath)
	if err != nil {
		return nil, err
	}

	// Compress the finished qcow2 as an opaque blob if requested. The image is
	// already sparse and carries explicit zero clusters; zstd shrinks the
	// allocated data and metadata on top without disturbing that structure --
	// unlike qcow2-native compression, which would (see internal/compress).
	uploadName := objName
	uploadPath := localPath
	compression := ""
	if cfg.Compression == compress.Name {
		uploadName = objName + ".zst"
		uploadPath = filepath.Join(cfg.ScratchDir, uploadName)
		csize, err := compress.Compress(ctx, localPath, uploadPath)
		if err != nil {
			return nil, err
		}
		defer os.Remove(uploadPath)
		compression = compress.Name
		log.Info("compressed", "codec", compression,
			"imageBytes", imageSize, "objectBytes", csize, "ratio", ratio(imageSize, csize))
	}

	objKey := cfg.Store.Key(cfg.BackupSetID, uploadName)
	size, sum, err := cfg.Store.PutFile(ctx, objKey, uploadPath)
	if err != nil {
		return nil, err
	}
	log.Info("uploaded", "key", objKey, "bytes", size, "sha256", sum)

	// A delta with nothing changed is a valid, successful backup that produces
	// zero stream records -- so the emitter never learned the capacity or the
	// metadata type. Fall back rather than committing an entry with capacity 0,
	// which would fail manifest validation after the object was already uploaded.
	capacity := em.VolumeCapacityBytes()
	if capacity == 0 {
		capacity = devSize
	}
	mdType := blockMetadataTypeName(em.BlockMetadataType())
	if !cbtOK {
		// Record how the data was obtained: this entry came from a full device
		// read, not from changed-block metadata.
		mdType = blockMetadataFullScan
	} else if em.VolumeCapacityBytes() == 0 && len(m.Entries) > 0 {
		mdType = m.Entries[len(m.Entries)-1].BlockMetadataType
	}

	entry := manifest.Entry{
		Index:               index,
		Kind:                kind,
		ObjectKey:           uploadName,
		ParentIndex:         parentIndex,
		SnapshotNamespace:   cfg.Namespace,
		SnapshotName:        ref.Name,
		SnapshotHandle:      ref.Handle,
		BaseSnapshotHandle:  baseHandle,
		VolumeCapacityBytes: capacity,
		BlockMetadataType:   mdType,
		ExtentCount:         stats.ExtentCount,
		BytesFromCBT:        stats.BytesFromCBT,
		BytesWritten:        stats.BytesWritten,
		ZeroBytes:           stats.ZeroBytes,
		ImageSizeBytes:      imageSize,
		ObjectSizeBytes:     size,
		CompressionType:     compression,
		SHA256:              sum,
		QemuVersion:         qemuVer,
		CreatedAt:           time.Now().UTC(),
	}
	if err := m.Append(entry); err != nil {
		// The object is uploaded but unreferenced. Remove it rather than leave
		// an orphan for the GC pass to puzzle over.
		_ = cfg.Store.Remove(ctx, objKey)
		return nil, err
	}
	if err := cfg.Store.PutManifest(ctx, m); err != nil {
		_ = cfg.Store.Remove(ctx, objKey)
		return nil, err
	}

	return &Result{
		Result: "ok",
		Kind:   kind,
		Index:  index,
		// The bare name, matching Entry.ObjectKey, so a consumer can feed it
		// back through Store.Key() without double-prefixing.
		ObjectKey:           uploadName,
		SnapshotName:        ref.Name,
		SnapshotHandle:      ref.Handle,
		BaseSnapshotHandle:  baseHandle,
		VolumeCapacityBytes: entry.VolumeCapacityBytes,
		BlockMetadataType:   mdType,
		ExtentCount:         stats.ExtentCount,
		BytesFromCBT:        stats.BytesFromCBT,
		BytesWritten:        stats.BytesWritten,
		ZeroBytes:           stats.ZeroBytes,
		ImageSizeBytes:      imageSize,
		ObjectSizeBytes:     size,
		CompressionType:     compression,
		SHA256:              sum,
		DurationSeconds:     time.Since(start).Seconds(),
	}, nil
}

// cbtAvailable reports whether the driver has a SnapshotMetadataService CR, i.e.
// whether changed-block tracking can be used. A missing CR (or a cluster where
// the CRD is not installed at all) means "no CBT" and is not an error -- the
// caller falls back to a full scan. Any other error (RBAC, API unreachable) is
// returned as-is rather than masked as "no CBT", so a misconfiguration does not
// silently turn every incremental into a full-size read.
func cbtAvailable(ctx context.Context, c iterator.Clients, driver string) (bool, error) {
	_, err := c.SmsCRClient.CbtV1beta1().SnapshotMetadataServices().Get(ctx, driver, metav1.GetOptions{})
	switch {
	case err == nil:
		return true, nil
	case apierrors.IsNotFound(err), meta.IsNoMatchError(err):
		return false, nil
	default:
		return false, fmt.Errorf("check SnapshotMetadataService %q: %w", driver, err)
	}
}

func fileSize(path string) (int64, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return 0, fmt.Errorf("stat %s: %w", path, err)
	}
	return fi.Size(), nil
}

// ratio is compressed/original as a percentage string, for logging only.
func ratio(orig, compressed int64) string {
	if orig <= 0 {
		return "n/a"
	}
	return fmt.Sprintf("%.1f%%", 100*float64(compressed)/float64(orig))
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
