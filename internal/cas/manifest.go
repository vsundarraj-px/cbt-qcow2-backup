package cas

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"
)

// The CAS manifest is deliberately its own type, separate from the qcow2
// internal/manifest (option B): the tested qcow2 path is untouched. It lists a
// backup set's chain of recipes; the qcow2 concept of an objectKey is replaced by
// a recipeKey, plus per-backup chunk/dedup stats. See data-model §6.

const (
	ManifestAPIVersion = "cbt-cas-backup/v1"
	ManifestFormat     = "cas"
	ManifestObject     = "manifest.json"

	KindFull        = "full"
	KindIncremental = "incremental"
)

// ErrNoManifest means the backup set does not exist yet.
var ErrNoManifest = errors.New("cas: manifest not found")

type Manifest struct {
	APIVersion          string    `json:"apiVersion"`
	Format              string    `json:"format"`
	BackupSetID         string    `json:"backupSetID"`
	SourceNamespace     string    `json:"sourceNamespace"`
	SourcePVC           string    `json:"sourcePVC"`
	CSIDriver           string    `json:"csiDriver"`
	VolumeCapacityBytes int64     `json:"volumeCapacityBytes"`
	ChunkSizeBytes      int64     `json:"chunkSizeBytes"`
	PackSizeBytes       int64     `json:"packSizeBytes"`
	Entries             []Entry   `json:"entries"`
	UpdatedAt           time.Time `json:"updatedAt"`
}

type Entry struct {
	Index       int    `json:"index"`
	Kind        string `json:"kind"`
	ParentIndex *int   `json:"parentIndex,omitempty"`

	RecipeKey    string `json:"recipeKey"`
	RecipeSHA256 string `json:"recipeSHA256"`

	SnapshotNamespace  string `json:"snapshotNamespace"`
	SnapshotName       string `json:"snapshotName"`
	SnapshotHandle     string `json:"snapshotHandle"`
	BaseSnapshotHandle string `json:"baseSnapshotHandle,omitempty"`

	VolumeCapacityBytes int64  `json:"volumeCapacityBytes"`
	BlockMetadataType   string `json:"blockMetadataType"`

	ChunkCount     int64 `json:"chunkCount"`
	DataChunkCount int64 `json:"dataChunkCount"`
	ZeroChunkCount int64 `json:"zeroChunkCount"`
	HoleChunkCount int64 `json:"holeChunkCount"`
	NewChunkCount  int64 `json:"newChunkCount"`
	LogicalBytes   int64 `json:"logicalBytes"`
	StoredBytes    int64 `json:"storedBytes"`

	CreatedAt time.Time `json:"createdAt"`
}

// NewManifest starts an empty CAS backup set.
func NewManifest(backupSetID, ns, pvc, driver string, capacity, chunkSize, packSize int64) *Manifest {
	return &Manifest{
		APIVersion:          ManifestAPIVersion,
		Format:              ManifestFormat,
		BackupSetID:         backupSetID,
		SourceNamespace:     ns,
		SourcePVC:           pvc,
		CSIDriver:           driver,
		VolumeCapacityBytes: capacity,
		ChunkSizeBytes:      chunkSize,
		PackSizeBytes:       packSize,
		UpdatedAt:           time.Now().UTC(),
	}
}

// Head is the newest entry, or nil for an empty set.
func (m *Manifest) Head() *Entry {
	if len(m.Entries) == 0 {
		return nil
	}
	return &m.Entries[len(m.Entries)-1]
}

// NextIndex is the index the next appended entry will take.
func (m *Manifest) NextIndex() int { return len(m.Entries) }

// ChainTo returns the entries needed to reconstruct index, ancestor-first: from
// the nearest full at or before index (a synthetic full re-anchors the chain) up
// to index. Entry 0 is always a full, so this always terminates.
func (m *Manifest) ChainTo(index int) ([]Entry, error) {
	if index < 0 || index >= len(m.Entries) {
		return nil, fmt.Errorf("cas: index %d out of range (%d entries)", index, len(m.Entries))
	}
	f := index
	for f > 0 && m.Entries[f].Kind != KindFull {
		f--
	}
	out := make([]Entry, index-f+1)
	copy(out, m.Entries[f:index+1])
	return out, nil
}

// Append adds an entry and revalidates the whole manifest.
func (m *Manifest) Append(e Entry) error {
	m.Entries = append(m.Entries, e)
	m.UpdatedAt = time.Now().UTC()
	if err := m.Validate(); err != nil {
		m.Entries = m.Entries[:len(m.Entries)-1]
		return err
	}
	return nil
}

// Validate enforces the CAS chain invariants (data-model §7). Run it after load
// as well as before write.
func (m *Manifest) Validate() error {
	if m.APIVersion != ManifestAPIVersion {
		return fmt.Errorf("cas: unsupported apiVersion %q (want %q)", m.APIVersion, ManifestAPIVersion)
	}
	if m.Format != ManifestFormat {
		return fmt.Errorf("cas: manifest format %q, want %q", m.Format, ManifestFormat)
	}
	if m.BackupSetID == "" {
		return fmt.Errorf("cas: empty backupSetID")
	}
	if m.VolumeCapacityBytes <= 0 {
		return fmt.Errorf("cas: volumeCapacityBytes is %d", m.VolumeCapacityBytes)
	}
	if m.ChunkSizeBytes <= 0 {
		return fmt.Errorf("cas: chunkSizeBytes is %d", m.ChunkSizeBytes)
	}
	if len(m.Entries) == 0 {
		return fmt.Errorf("cas: no entries")
	}

	wantChunks := ChunkCountFor(m.VolumeCapacityBytes, m.ChunkSizeBytes)
	seen := make(map[string]int, len(m.Entries))
	for i := range m.Entries {
		e := &m.Entries[i]
		if e.Index != i {
			return fmt.Errorf("cas: entry at position %d has index %d", i, e.Index)
		}
		if e.SnapshotHandle == "" {
			return fmt.Errorf("cas: entry %d has no snapshotHandle", i)
		}
		if prev, dup := seen[e.SnapshotHandle]; dup {
			return fmt.Errorf("cas: entries %d and %d share snapshotHandle %q", prev, i, e.SnapshotHandle)
		}
		seen[e.SnapshotHandle] = i

		if e.RecipeKey == "" {
			return fmt.Errorf("cas: entry %d has no recipeKey", i)
		}
		if len(e.RecipeSHA256) != 64 {
			return fmt.Errorf("cas: entry %d has malformed recipeSHA256 %q", i, e.RecipeSHA256)
		}
		if e.VolumeCapacityBytes != m.VolumeCapacityBytes {
			return fmt.Errorf("cas: entry %d capacity %d differs from set capacity %d; a resized volume needs a new set",
				i, e.VolumeCapacityBytes, m.VolumeCapacityBytes)
		}
		if e.ChunkCount != wantChunks {
			return fmt.Errorf("cas: entry %d chunkCount %d != %d for this set", i, e.ChunkCount, wantChunks)
		}
		if e.NewChunkCount > e.DataChunkCount {
			return fmt.Errorf("cas: entry %d newChunkCount %d > dataChunkCount %d", i, e.NewChunkCount, e.DataChunkCount)
		}

		// A full re-anchors the chain. Entry 0 is always a full; a full at i>0 is
		// a synthetic full (merge of its predecessors up to the previous full).
		if e.Kind == KindFull {
			if e.HoleChunkCount != 0 {
				return fmt.Errorf("cas: full entry %d has %d holes, must be 0", i, e.HoleChunkCount)
			}
			if i == 0 && e.ParentIndex != nil {
				return fmt.Errorf("cas: entry 0 has a parent")
			}
			if i > 0 && e.ParentIndex != nil && *e.ParentIndex != i-1 {
				return fmt.Errorf("cas: synthetic full %d has parentIndex %d, must be %d", i, *e.ParentIndex, i-1)
			}
			continue
		}

		if i == 0 {
			return fmt.Errorf("cas: entry 0 is %q, must be %q", e.Kind, KindFull)
		}
		if e.Kind != KindIncremental {
			return fmt.Errorf("cas: entry %d is %q, must be %q", i, e.Kind, KindIncremental)
		}
		if e.ParentIndex == nil {
			return fmt.Errorf("cas: entry %d has no parentIndex", i)
		}
		if *e.ParentIndex != i-1 {
			return fmt.Errorf("cas: entry %d has parentIndex %d, must be %d", i, *e.ParentIndex, i-1)
		}
		if e.BaseSnapshotHandle == "" {
			return fmt.Errorf("cas: entry %d has no baseSnapshotHandle", i)
		}
		if e.BaseSnapshotHandle != m.Entries[i-1].SnapshotHandle {
			return fmt.Errorf("cas: entry %d computed against %q but parent is %q; chain is broken",
				i, e.BaseSnapshotHandle, m.Entries[i-1].SnapshotHandle)
		}
	}
	return nil
}

// MarshalIndent renders the manifest as pretty JSON.
func (m *Manifest) MarshalIndent() ([]byte, error) {
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("cas: marshal manifest: %w", err)
	}
	return append(b, '\n'), nil
}

// UnmarshalManifest parses and validates a manifest.
func UnmarshalManifest(b []byte) (*Manifest, error) {
	var m Manifest
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("cas: parse manifest: %w", err)
	}
	if err := m.Validate(); err != nil {
		return nil, err
	}
	return &m, nil
}

// LoadManifest reads a set's manifest, returning ErrNoManifest if absent.
func LoadManifest(ctx context.Context, store Blobstore, backupSetID string) (*Manifest, error) {
	b, err := store.GetBytes(ctx, store.Key(backupSetID, ManifestObject))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrNoManifest
		}
		return nil, err
	}
	return UnmarshalManifest(b)
}

// Save writes the manifest object.
func (m *Manifest) Save(ctx context.Context, store Blobstore) error {
	if err := m.Validate(); err != nil {
		return err
	}
	b, err := m.MarshalIndent()
	if err != nil {
		return err
	}
	return store.PutBytes(ctx, store.Key(m.BackupSetID, ManifestObject), b)
}

// IntPtr is a helper for ParentIndex.
func IntPtr(i int) *int { return &i }
