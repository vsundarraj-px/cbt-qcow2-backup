package cas

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"os"
	"sort"
	"time"

	"github.com/purestorage/cbt-qcow2-backup/internal/progress"
)

// RestoreConfig drives one CAS restore.
type RestoreConfig struct {
	DevicePath  string
	BackupSetID string
	Index       int // chain entry to restore to; negative = head
	// ZeroTarget writes zeros for ZERO/unresolved positions. Turn off only when
	// the target device is known to be already zeroed.
	ZeroTarget bool
	// Verify checks each recipe's SHA-256 against the manifest.
	Verify bool

	Store Blobstore
	Log   *slog.Logger
}

// RestoreResult is the JSON printed on stdout for a CAS restore.
type RestoreResult struct {
	Result              string  `json:"result"`
	Format              string  `json:"format"`
	BackupSetID         string  `json:"backupSetID"`
	Index               int     `json:"index"`
	ChainLength         int     `json:"chainLength"`
	SnapshotName        string  `json:"snapshotName"`
	VolumeCapacityBytes int64   `json:"volumeCapacityBytes"`
	ChunksWritten       int64   `json:"chunksWritten"`
	ZeroChunks          int64   `json:"zeroChunks"`
	BytesWritten        int64   `json:"bytesWritten"`
	DurationSeconds     float64 `json:"durationSeconds"`
}

// Restore reconstructs the volume at chain index k onto the target device by
// composing recipes 0..k (later entries override earlier; HOLE inherits) and
// fetching each DATA chunk from its pack. This is the CAS equivalent of the
// qcow2 rebase+convert, done by us in the recipe walk.
func Restore(ctx context.Context, cfg RestoreConfig) (*RestoreResult, error) {
	start := time.Now()
	log := cfg.Log

	m, err := LoadManifest(ctx, cfg.Store, cfg.BackupSetID)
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
	log.Info("cas: restore plan", "backupSet", cfg.BackupSetID, "index", index,
		"chainLength", len(chain), "snapshot", chain[len(chain)-1].SnapshotName)

	// ---- load + verify the recipe chain --------------------------------
	recipes := make([]*Recipe, len(chain))
	for k, e := range chain {
		b, err := cfg.Store.GetBytes(ctx, cfg.Store.Key(cfg.BackupSetID, e.RecipeKey))
		if err != nil {
			return nil, fmt.Errorf("cas: get recipe %s: %w", e.RecipeKey, err)
		}
		if cfg.Verify {
			if sum := sha256.Sum256(b); hex.EncodeToString(sum[:]) != e.RecipeSHA256 {
				return nil, fmt.Errorf("cas: recipe %s sha256 mismatch", e.RecipeKey)
			}
		}
		rec, err := DecodeRecipe(bytes.NewReader(b))
		if err != nil {
			return nil, err
		}
		recipes[k] = rec
	}

	ix, err := LoadIndex(ctx, cfg.Store, cfg.BackupSetID)
	if err != nil {
		return nil, err
	}

	// ---- target device --------------------------------------------------
	dev, err := os.OpenFile(cfg.DevicePath, os.O_RDWR, 0)
	if err != nil {
		return nil, fmt.Errorf("cas: open target %s: %w", cfg.DevicePath, err)
	}
	defer dev.Close()
	devSize, err := deviceSize(dev)
	if err != nil {
		return nil, err
	}
	if devSize < m.VolumeCapacityBytes {
		return nil, fmt.Errorf("cas: target device is %d bytes, need at least %d", devSize, m.VolumeCapacityBytes)
	}

	grid := NewGrid(m.ChunkSizeBytes, m.VolumeCapacityBytes)
	zeros := make([]byte, m.ChunkSizeBytes)
	rep := progress.New(log, "cas-restore", m.VolumeCapacityBytes)

	// Footprint = union of every recipe's touched (non-HOLE) positions. Sparse
	// restore iterates only these, never 0..ChunkCount: positions no layer ever
	// set are logically zero and left untouched on the target (which must be
	// zeroed -- always true for a freshly provisioned volume). This bounds the
	// loop to the change/allocation and removes the write-1.5TB-of-zeros penalty.
	seen := make(map[int64]struct{})
	positions := make([]int64, 0)
	for _, rec := range recipes {
		for _, i := range rec.Touched() {
			if _, ok := seen[i]; !ok {
				seen[i] = struct{}{}
				positions = append(positions, i)
			}
		}
	}
	sort.Slice(positions, func(a, b int) bool { return positions[a] < positions[b] })
	log.Info("cas: restore footprint", "positions", len(positions), "gridChunks", grid.ChunkCount,
		"zeroTarget", cfg.ZeroTarget)

	var chunksWritten, zeroChunks, bytesWritten int64
	for _, i := range positions {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		off, length := grid.Range(i)
		rep.Tick(off, func() []any {
			return []any{"chunksWritten", chunksWritten, "zeroChunks", zeroChunks, "bytesWritten", bytesWritten}
		})

		// Compose: topmost non-HOLE entry wins.
		for k := len(recipes) - 1; k >= 0; k-- {
			t, h := recipes[k].At(i)
			if t == ChunkHole {
				continue
			}
			if t == ChunkData {
				loc, ok := ix.Get(h)
				if !ok {
					return nil, fmt.Errorf("cas: chunk %x referenced at position %d is not in the index; chain is broken", h, i)
				}
				raw, err := ReadChunk(ctx, cfg.Store, cfg.Store.Key(cfg.BackupSetID, PackObjectName(loc.PackID)),
					PackEntry{Hash: h, Offset: loc.Offset, Len: loc.Len, RawLen: loc.RawLen})
				if err != nil {
					return nil, err
				}
				if int64(len(raw)) != length {
					return nil, fmt.Errorf("cas: chunk at position %d is %d bytes, expected %d", i, len(raw), length)
				}
				if _, err := dev.WriteAt(raw, off); err != nil {
					return nil, fmt.Errorf("cas: write device at %d: %w", off, err)
				}
				chunksWritten++
				bytesWritten += length
			} else { // ChunkZero -- overrides an ancestor's data with zeros
				if cfg.ZeroTarget {
					if _, err := dev.WriteAt(zeros[:length], off); err != nil {
						return nil, fmt.Errorf("cas: zero device at %d: %w", off, err)
					}
				}
				zeroChunks++
			}
			break
		}
	}

	rep.Done(m.VolumeCapacityBytes, func() []any {
		return []any{"chunksWritten", chunksWritten, "zeroChunks", zeroChunks, "bytesWritten", bytesWritten}
	})

	if err := dev.Sync(); err != nil {
		return nil, fmt.Errorf("cas: fsync device: %w", err)
	}

	log.Info("cas: restore complete", "chunks", chunksWritten, "zeroChunks", zeroChunks, "bytes", bytesWritten)

	return &RestoreResult{
		Result: "ok", Format: ManifestFormat, BackupSetID: cfg.BackupSetID, Index: index,
		ChainLength: len(chain), SnapshotName: chain[len(chain)-1].SnapshotName,
		VolumeCapacityBytes: m.VolumeCapacityBytes, ChunksWritten: chunksWritten,
		ZeroChunks: zeroChunks, BytesWritten: bytesWritten, DurationSeconds: time.Since(start).Seconds(),
	}, nil
}
