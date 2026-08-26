# Phase 1 — Data Model

## Object layout

```
s3://<bucket>/<prefix>/<backupSetID>/
    manifest.json          mutable, single writer
    000-full.qcow2         immutable
    001-incr.qcow2         immutable
    002-incr.qcow2         immutable
```

`backupSetID` is stable for the life of a source PVC. Default:
`<namespace>-<pvcName>-<pvcUID first 8>`.

## Manifest

```go
type Manifest struct {
    APIVersion          string    `json:"apiVersion"`          // "cbt-qcow2-backup/v1"
    BackupSetID         string    `json:"backupSetID"`
    SourceNamespace     string    `json:"sourceNamespace"`
    SourcePVC           string    `json:"sourcePVC"`
    CSIDriver           string    `json:"csiDriver"`
    VolumeCapacityBytes int64     `json:"volumeCapacityBytes"`
    ClusterSizeBytes    int       `json:"clusterSizeBytes"`    // qcow2 cluster size, fixed per set
    Entries             []Entry   `json:"entries"`             // ordered, index == position
    UpdatedAt           time.Time `json:"updatedAt"`
}

type Entry struct {
    Index               int       `json:"index"`
    Kind                string    `json:"kind"`                // "full" | "incremental"
    ObjectKey           string    `json:"objectKey"`
    ParentIndex         *int      `json:"parentIndex,omitempty"`

    SnapshotNamespace   string    `json:"snapshotNamespace"`
    SnapshotName        string    `json:"snapshotName"`
    SnapshotHandle      string    `json:"snapshotHandle"`      // base_snapshot_id for the NEXT entry
    BaseSnapshotHandle  string    `json:"baseSnapshotHandle,omitempty"`

    VolumeCapacityBytes int64     `json:"volumeCapacityBytes"`
    BlockMetadataType   string    `json:"blockMetadataType"`   // FIXED_LENGTH | VARIABLE_LENGTH
    ExtentCount         int64     `json:"extentCount"`
    BytesFromCBT        int64     `json:"bytesFromCBT"`        // sum of extent sizes
    BytesWritten        int64     `json:"bytesWritten"`        // non-zero data written
    ZeroBytes           int64     `json:"zeroBytes"`           // written via WRITE_ZEROES

    ObjectSizeBytes     int64     `json:"objectSizeBytes"`     // qcow2 file size
    SHA256              string    `json:"sha256"`
    QemuVersion         string    `json:"qemuVersion"`
    CreatedAt           time.Time `json:"createdAt"`
}
```

### Invariants

1. `Entries[i].Index == i`.
2. `Entries[0].Kind == "full"` and `Entries[0].ParentIndex == nil`.
3. For `i > 0`: `Kind == "incremental"`, `*ParentIndex == i-1`,
   and `BaseSnapshotHandle == Entries[i-1].SnapshotHandle`.
4. All entries share the same `VolumeCapacityBytes` as the manifest. A volume expansion
   forces a new backup set.
5. `SnapshotHandle` values are unique across entries.
6. An entry is appended only after its object is durably uploaded and hashed. There is never
   a manifest entry pointing at a missing object.

Multiple fulls in one set are *not* supported in v1 — invariant 3 would need to allow a
restart. A new full starts a new backup set.

## Extent (in flight, not persisted)

```go
type Extent struct {
    ByteOffset int64
    SizeBytes  int64
}
```

Guaranteed by the proto and re-checked by us:
- `SizeBytes > 0`
- `ByteOffset >= 0`
- `ByteOffset + SizeBytes <= VolumeCapacityBytes`
- for consecutive `A` then `B`: `A.ByteOffset + A.SizeBytes <= B.ByteOffset`

## Run state machine

```
      ┌──────────┐
      │ Snapshot │ create VolumeSnapshot, wait readyToUse
      └────┬─────┘
           ▼
      ┌──────────┐
      │ Provision│ temp block PVC from snapshot, wait Bound
      └────┬─────┘
           ▼
      ┌──────────┐  manifest absent or --full → Full
      │ Plan     │  else → Incremental(base = head.SnapshotHandle)
      └────┬─────┘
           ▼
      ┌──────────┐ qemu-img create; qemu-nbd start; NBD handshake
      │ Copy     │ iterate extents → pread → pwrite/write-zeroes
      └────┬─────┘ flush; disconnect; qemu-nbd stop
           ▼
      ┌──────────┐ qemu-img check
      │ Verify   │
      └────┬─────┘
           ▼
      ┌──────────┐ multipart PUT with streaming sha256
      │ Upload   │
      └────┬─────┘
           ▼
      ┌──────────┐ append entry, PUT manifest.json
      │ Commit   │
      └────┬─────┘
           ▼
      ┌──────────┐ delete temp PVC; RETAIN the snapshot; prune per policy
      │ Cleanup  │ (runs on failure paths too, minus Commit)
      └──────────┘
```

Failure before Commit leaves an orphan object at a key no manifest references. A GC pass
lists keys not present in `entries[].objectKey` and older than a grace period.

## Restore plan

```go
type RestorePlan struct {
    TargetIndex int
    Chain       []Entry   // entries[0..TargetIndex], ancestor-first
    LocalPaths  []string  // parallel to Chain, filled during download
}
```

Relink: for `i` in `1..len(Chain)-1`,
`qemu-img rebase -u -f qcow2 -F qcow2 -b LocalPaths[i-1] LocalPaths[i]`.

Apply: `qemu-img convert -f qcow2 -O raw -n -S 0 -t none -W LocalPaths[last] <device>`.
