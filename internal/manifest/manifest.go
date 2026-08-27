// Package manifest holds the chain metadata for a backup set.
//
// The qcow2 objects carry no backing_file reference. This manifest is the only
// record of chain parentage, and is reapplied with `qemu-img rebase -u` at
// restore time. See research.md R2.
package manifest

import (
	"encoding/json"
	"fmt"
	"time"
)

const APIVersion = "cbt-qcow2-backup/v1"

const (
	KindFull        = "full"
	KindIncremental = "incremental"
)

type Manifest struct {
	APIVersion          string    `json:"apiVersion"`
	BackupSetID         string    `json:"backupSetID"`
	SourceNamespace     string    `json:"sourceNamespace"`
	SourcePVC           string    `json:"sourcePVC"`
	CSIDriver           string    `json:"csiDriver"`
	VolumeCapacityBytes int64     `json:"volumeCapacityBytes"`
	ClusterSizeBytes    int       `json:"clusterSizeBytes"`
	Entries             []Entry   `json:"entries"`
	UpdatedAt           time.Time `json:"updatedAt"`
}

type Entry struct {
	Index       int    `json:"index"`
	Kind        string `json:"kind"`
	ObjectKey   string `json:"objectKey"`
	ParentIndex *int   `json:"parentIndex,omitempty"`

	SnapshotNamespace string `json:"snapshotNamespace"`
	SnapshotName      string `json:"snapshotName"`
	// SnapshotHandle is the CSI handle of this entry's snapshot. It becomes
	// base_snapshot_id for the next incremental, which is why retention must
	// keep the corresponding VolumeSnapshot alive.
	SnapshotHandle     string `json:"snapshotHandle"`
	BaseSnapshotHandle string `json:"baseSnapshotHandle,omitempty"`

	VolumeCapacityBytes int64  `json:"volumeCapacityBytes"`
	BlockMetadataType   string `json:"blockMetadataType"`
	ExtentCount         int64  `json:"extentCount"`
	BytesFromCBT        int64  `json:"bytesFromCBT"`
	BytesWritten        int64  `json:"bytesWritten"`
	ZeroBytes           int64  `json:"zeroBytes"`

	// ImageSizeBytes is the size of the qcow2 image on disk before compression.
	// ObjectSizeBytes is the size of the stored object, and SHA256 is its hash --
	// so for a compressed entry both describe the compressed blob that was
	// uploaded, which is exactly what GetFileVerified checks on download.
	ImageSizeBytes  int64 `json:"imageSizeBytes,omitempty"`
	ObjectSizeBytes int64 `json:"objectSizeBytes"`
	// CompressionType is the codec applied to the object: "" (none) or "zstd".
	// Restore decompresses accordingly before rebuilding the chain.
	CompressionType string    `json:"compressionType,omitempty"`
	SHA256          string    `json:"sha256"`
	QemuVersion     string    `json:"qemuVersion,omitempty"`
	CreatedAt       time.Time `json:"createdAt"`
}

// New starts an empty backup set.
func New(backupSetID, ns, pvc, driver string, capacity int64, clusterSize int) *Manifest {
	return &Manifest{
		APIVersion:          APIVersion,
		BackupSetID:         backupSetID,
		SourceNamespace:     ns,
		SourcePVC:           pvc,
		CSIDriver:           driver,
		VolumeCapacityBytes: capacity,
		ClusterSizeBytes:    clusterSize,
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

// ObjectKeyFor is the canonical key for an entry, relative to the backup set prefix.
func ObjectKeyFor(index int, kind string) string {
	suffix := "incr"
	if kind == KindFull {
		suffix = "full"
	}
	// Five digits so keys stay lexicographically ordered past a thousand
	// incrementals, which a long-lived chain will reach.
	return fmt.Sprintf("%05d-%s.qcow2", index, suffix)
}

// ChainTo returns entries[0..index] in ancestor-first order.
func (m *Manifest) ChainTo(index int) ([]Entry, error) {
	if index < 0 || index >= len(m.Entries) {
		return nil, fmt.Errorf("manifest: index %d out of range (%d entries)", index, len(m.Entries))
	}
	out := make([]Entry, index+1)
	copy(out, m.Entries[:index+1])
	return out, nil
}

// Append adds an entry and revalidates the whole manifest. It is the only
// supported mutation.
func (m *Manifest) Append(e Entry) error {
	m.Entries = append(m.Entries, e)
	m.UpdatedAt = time.Now().UTC()
	if err := m.Validate(); err != nil {
		m.Entries = m.Entries[:len(m.Entries)-1]
		return err
	}
	return nil
}

// Validate enforces the invariants in data-model.md. Callers should run it after
// loading a manifest from object storage as well as before writing one.
func (m *Manifest) Validate() error {
	if m.APIVersion != APIVersion {
		return fmt.Errorf("manifest: unsupported apiVersion %q (want %q)", m.APIVersion, APIVersion)
	}
	if m.BackupSetID == "" {
		return fmt.Errorf("manifest: empty backupSetID")
	}
	if m.VolumeCapacityBytes <= 0 {
		return fmt.Errorf("manifest: volumeCapacityBytes is %d", m.VolumeCapacityBytes)
	}
	if len(m.Entries) == 0 {
		return fmt.Errorf("manifest: no entries")
	}

	seenHandles := make(map[string]int, len(m.Entries))
	for i := range m.Entries {
		e := &m.Entries[i]
		if e.Index != i {
			return fmt.Errorf("manifest: entry at position %d has index %d", i, e.Index)
		}
		if e.SnapshotHandle == "" {
			return fmt.Errorf("manifest: entry %d has no snapshotHandle", i)
		}
		if prev, dup := seenHandles[e.SnapshotHandle]; dup {
			return fmt.Errorf("manifest: entries %d and %d share snapshotHandle %q", prev, i, e.SnapshotHandle)
		}
		seenHandles[e.SnapshotHandle] = i

		if e.ObjectKey == "" {
			return fmt.Errorf("manifest: entry %d has no objectKey", i)
		}
		if len(e.SHA256) != 64 {
			return fmt.Errorf("manifest: entry %d has malformed sha256 %q", i, e.SHA256)
		}
		if e.VolumeCapacityBytes != m.VolumeCapacityBytes {
			return fmt.Errorf(
				"manifest: entry %d capacity %d differs from set capacity %d; "+
					"a resized volume needs a new backup set",
				i, e.VolumeCapacityBytes, m.VolumeCapacityBytes)
		}

		if i == 0 {
			if e.Kind != KindFull {
				return fmt.Errorf("manifest: entry 0 is %q, must be %q", e.Kind, KindFull)
			}
			if e.ParentIndex != nil {
				return fmt.Errorf("manifest: entry 0 has a parent")
			}
			continue
		}

		if e.Kind != KindIncremental {
			return fmt.Errorf("manifest: entry %d is %q, must be %q", i, e.Kind, KindIncremental)
		}
		if e.ParentIndex == nil {
			return fmt.Errorf("manifest: entry %d has no parentIndex", i)
		}
		if *e.ParentIndex != i-1 {
			return fmt.Errorf("manifest: entry %d has parentIndex %d, must be %d", i, *e.ParentIndex, i-1)
		}
		if e.BaseSnapshotHandle == "" {
			return fmt.Errorf("manifest: entry %d has no baseSnapshotHandle", i)
		}
		if e.BaseSnapshotHandle != m.Entries[i-1].SnapshotHandle {
			return fmt.Errorf(
				"manifest: entry %d was computed against handle %q but its parent is %q; chain is broken",
				i, e.BaseSnapshotHandle, m.Entries[i-1].SnapshotHandle)
		}
	}
	return nil
}

func (m *Manifest) MarshalIndent() ([]byte, error) {
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("manifest: marshal: %w", err)
	}
	return append(b, '\n'), nil
}

func Unmarshal(b []byte) (*Manifest, error) {
	var m Manifest
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("manifest: parse: %w", err)
	}
	if err := m.Validate(); err != nil {
		return nil, err
	}
	return &m, nil
}

func IntPtr(i int) *int { return &i }
