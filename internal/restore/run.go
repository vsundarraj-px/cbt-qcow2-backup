// Package restore rebuilds a qcow2 chain and flattens it onto a block device.
package restore

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/purestorage/cbt-qcow2-backup/internal/compress"
	"github.com/purestorage/cbt-qcow2-backup/internal/emitter"
	"github.com/purestorage/cbt-qcow2-backup/internal/objstore"
	"github.com/purestorage/cbt-qcow2-backup/internal/progress"
	"github.com/purestorage/cbt-qcow2-backup/internal/qemu"
)

type Config struct {
	DevicePath  string
	ScratchDir  string
	BackupSetID string
	// Index is the chain entry to restore to. Negative means the head.
	Index int
	// ZeroTarget adds `-S 0` so unallocated ranges are written as zeros.
	// Turn it off only when the target device is known to be already zeroed.
	ZeroTarget bool
	Verify     bool

	Store objstore.Store
	Log   *slog.Logger
}

type Result struct {
	Result              string  `json:"result"`
	BackupSetID         string  `json:"backupSetID"`
	Index               int     `json:"index"`
	ChainLength         int     `json:"chainLength"`
	SnapshotName        string  `json:"snapshotName"`
	VolumeCapacityBytes int64   `json:"volumeCapacityBytes"`
	BytesDownloaded     int64   `json:"bytesDownloaded"`
	DurationSeconds     float64 `json:"durationSeconds"`
}

func Run(ctx context.Context, cfg Config) (*Result, error) {
	start := time.Now()
	log := cfg.Log

	if err := os.MkdirAll(cfg.ScratchDir, 0o700); err != nil {
		return nil, fmt.Errorf("create scratch dir %s: %w", cfg.ScratchDir, err)
	}

	m, err := cfg.Store.GetManifest(ctx, cfg.BackupSetID)
	if err != nil {
		return nil, err
	}

	index := cfg.Index
	if index < 0 {
		index = m.Head().Index
	}
	chain, err := m.ChainTo(index)
	if err != nil {
		return nil, err
	}
	log.Info("restore plan",
		"backupSet", cfg.BackupSetID, "index", index, "chainLength", len(chain),
		"snapshot", chain[len(chain)-1].SnapshotName)

	// ---- Target device sanity ------------------------------------------
	dev, err := os.OpenFile(cfg.DevicePath, os.O_RDWR, 0)
	if err != nil {
		return nil, fmt.Errorf("open target device %s: %w", cfg.DevicePath, err)
	}
	devSize, err := emitter.DeviceSize(dev)
	dev.Close()
	if err != nil {
		return nil, err
	}
	if devSize < m.VolumeCapacityBytes {
		return nil, fmt.Errorf("target device is %d bytes, need at least %d",
			devSize, m.VolumeCapacityBytes)
	}
	if devSize > m.VolumeCapacityBytes {
		log.Warn("target device is larger than the backed-up volume; the tail will be left untouched",
			"deviceBytes", devSize, "volumeBytes", m.VolumeCapacityBytes)
	}

	// ---- Download the chain ---------------------------------------------
	local := make([]string, len(chain))
	// Registered before the loop: a failure halfway through would otherwise
	// leak every image downloaded so far, which for a long chain is the whole
	// backup set sitting in scratch. os.Remove on an unwritten path is harmless.
	defer func() {
		for _, p := range local {
			if p != "" {
				_ = os.Remove(p)
			}
		}
	}()

	var downloaded int64
	for i, e := range chain {
		dlPath := filepath.Join(cfg.ScratchDir, e.ObjectKey)
		local[i] = dlPath
		key := cfg.Store.Key(cfg.BackupSetID, e.ObjectKey)

		want := e.SHA256
		if !cfg.Verify {
			want = ""
			log.Warn("checksum verification disabled for this object", "key", key)
		}
		// The checksum is over the stored object -- the compressed blob for a
		// compressed entry -- so it is verified before we decompress.
		if err := cfg.Store.GetFileVerified(ctx, key, dlPath, want); err != nil {
			return nil, err
		}
		downloaded += e.ObjectSizeBytes

		switch e.CompressionType {
		case "":
			// stored uncompressed; nothing to do
		case compress.Name:
			qcowPath := strings.TrimSuffix(dlPath, ".zst")
			if qcowPath == dlPath {
				qcowPath = dlPath + ".qcow2" // key lacked the expected suffix
			}
			if err := compress.Decompress(ctx, dlPath, qcowPath); err != nil {
				return nil, err
			}
			_ = os.Remove(dlPath)
			local[i] = qcowPath
			log.Info("decompressed", "key", key, "codec", e.CompressionType, "index", e.Index)
		default:
			return nil, fmt.Errorf("entry %d has unsupported compressionType %q", e.Index, e.CompressionType)
		}
		log.Info("downloaded", "key", key, "bytes", e.ObjectSizeBytes, "index", e.Index)
	}

	// ---- Relink the chain -----------------------------------------------
	// Each image was uploaded with no backing file. We now write the parent
	// reference into the header, ancestor-first, so that qemu resolves reads of
	// unallocated clusters down the chain. `-u` is correct precisely because the
	// deltas were already computed against these parents by the storage system.
	if err := qemu.Unlink(ctx, local[0]); err != nil {
		return nil, fmt.Errorf("clear backing reference on the full image: %w", err)
	}
	for i := 1; i < len(local); i++ {
		if err := qemu.Rebase(ctx, local[i], local[i-1]); err != nil {
			return nil, fmt.Errorf("relink %s onto %s: %w",
				chain[i].ObjectKey, chain[i-1].ObjectKey, err)
		}
		log.Info("relinked", "child", chain[i].ObjectKey, "parent", chain[i-1].ObjectKey)
	}

	head := local[len(local)-1]
	if err := qemu.Check(ctx, head); err != nil {
		return nil, fmt.Errorf("reconstructed chain failed qemu-img check: %w", err)
	}

	// ---- Flatten onto the device ----------------------------------------
	log.Info("writing to device", "device", cfg.DevicePath, "zeroTarget", cfg.ZeroTarget)
	rep := progress.New(log, "qcow2-restore", m.VolumeCapacityBytes)
	onProg := func(fraction float64) {
		rep.Tick(int64(fraction*float64(m.VolumeCapacityBytes)), nil)
	}
	if err := qemu.ConvertToDevice(ctx, head, cfg.DevicePath, cfg.ZeroTarget, onProg); err != nil {
		return nil, err
	}
	rep.Done(m.VolumeCapacityBytes, nil)

	return &Result{
		Result:              "ok",
		BackupSetID:         cfg.BackupSetID,
		Index:               index,
		ChainLength:         len(chain),
		SnapshotName:        chain[len(chain)-1].SnapshotName,
		VolumeCapacityBytes: m.VolumeCapacityBytes,
		BytesDownloaded:     downloaded,
		DurationSeconds:     time.Since(start).Seconds(),
	}, nil
}
