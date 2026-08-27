# Contract — `cbt-backup` CLI

Exit codes: `0` success · `1` operational failure · `2` invalid arguments ·
`3` CBT unavailable and no full-scan fallback was possible · `4` chain integrity failure.

Exit `3` now means the driver has no `SnapshotMetadataService` **and** a full
scan could not stand in for it: either `--require-cbt` was set, or the backup set
already has entries (a full scan can only be chain entry 0). When CBT is absent
and the set is new, the run falls back to a full device scan and exits `0`.

All commands emit structured JSON to stdout on completion and human-readable progress to stderr.

---

## `cbt-backup backup`

Reads a snapshot's data from a block device and appends one entry to a backup set.

| Flag | Env | Default | Meaning |
|---|---|---|---|
| `--device` | `CBT_DEVICE` | `/data` | Raw block device provisioned from the snapshot |
| `--scratch` | `CBT_SCRATCH` | `/scratch` | Working directory; must hold one full image |
| `--namespace` | `POD_NAMESPACE` | *required* | Namespace of the VolumeSnapshot |
| `--snapshot` | `CBT_SNAPSHOT` | *required* | VolumeSnapshot name to back up |
| `--source-pvc` | `CBT_SOURCE_PVC` | *required* | Source PVC name, recorded in the manifest |
| `--backup-set` | `CBT_BACKUP_SET` | *required* | Backup set ID |
| `--full` | `CBT_FULL` | `false` | Force `GetMetadataAllocated` even if a chain exists |
| `--service-account` | `POD_SERVICE_ACCOUNT` | *required* | SA to mint the audience token for |
| `--sa-namespace` | `POD_NAMESPACE` | *required* | Namespace of that SA |
| `--csi-driver` | `CBT_CSI_DRIVER` | auto | Driver name; resolved from the VolumeSnapshotContent if unset |
| `--cluster-size` | `CBT_CLUSTER_SIZE` | `65536` | qcow2 cluster size for a new backup set |
| `--chunk-size` | `CBT_CHUNK_SIZE` | `4194304` | Max bytes per NBD request |
| `--max-results` | | `0` | `max_results` per CBT stream message; 0 = driver decides |
| `--literal-zeroes` | | `false` | Write real zero buffers instead of `WRITE_ZEROES\|NO_HOLE` |
| `--require-cbt` | `CBT_REQUIRE` | `false` | Fail (exit 3) if the driver has no `SnapshotMetadataService`, instead of falling back to a full device scan |
| `--compress` | `CBT_COMPRESS` | `zstd` | Compress the qcow2 object before upload: `zstd` or `none`. Applied to the finished file as a blob; a compressed object's key ends `.qcow2.zst` and its manifest entry records `compressionType: zstd` |
| `--store` | `CBT_STORE` | `s3` | Backup store backend: `s3` or `nfs` |
| `--s3-endpoint` | `S3_ENDPOINT` | *required for `s3`* | e.g. `s3.amazonaws.com` or `minio.default:9000` |
| `--s3-bucket` | `S3_BUCKET` | *required for `s3`* | |
| `--s3-prefix` | `S3_PREFIX` | `cbt-backups` | |
| `--s3-region` | `S3_REGION` | `us-east-1` | |
| `--s3-insecure` | `S3_INSECURE` | `false` | Plain HTTP |
| | `S3_ACCESS_KEY` / `S3_SECRET_KEY` | *required for `s3`* | Credentials, env only — never flags |
| `--nfs-path` | `CBT_NFS_PATH` | *required for `nfs`* | In-pod mount point of the NFS share; the share is attached as an ordinary volume |
| `--nfs-prefix` | `CBT_NFS_PREFIX` | `cbt-backups` | Key prefix under `--nfs-path` |

The two backends share one key scheme (`<prefix>/<backupSetID>/<object>`), so a
manifest and its objects can be copied between S3 and NFS without rewriting.
The `nfs` backend writes each object via a temp file, fsync, and atomic rename;
S3 writes it in a single `PutObject`. Neither ever exposes a half-written object.

**Output (stdout, on success):**

```json
{
  "result": "ok",
  "kind": "incremental",
  "index": 2,
  "objectKey": "00002-incr.qcow2.zst",
  "snapshotName": "snap-2",
  "snapshotHandle": "snapid-8f2e...",
  "baseSnapshotHandle": "snapid-4c19...",
  "volumeCapacityBytes": 10737418240,
  "extentCount": 1834,
  "bytesFromCBT": 121634816,
  "bytesWritten": 118489088,
  "zeroBytes": 3145728,
  "imageSizeBytes": 119275520,
  "objectSizeBytes": 41156608,
  "compressionType": "zstd",
  "sha256": "e3b0c442...",
  "durationSeconds": 41.2
}
```

**Preconditions checked before any write:**
- `--device` is a block device and `Seek(0, SeekEnd)` equals the CBT-reported capacity
- a `SnapshotMetadataService` CR exists for the driver — or, if not, the fallback
  full scan is permitted (new backup set, `--require-cbt` unset); else exit 3
- for an incremental, the head entry's object exists in the bucket (else exit 4)
- `--scratch` has free space ≥ CBT-reported changed bytes × 1.1

---

## `cbt-backup restore`

| Flag | Default | Meaning |
|---|---|---|
| `--device` | `/data` | Target block device |
| `--scratch` | `/scratch` | Must hold the whole chain |
| `--backup-set` | *required* | |
| `--index` | head | Chain entry to restore to |
| `--no-zero-target` | `false` | Omit `-S 0`. Only safe on a known-zeroed target |
| `--verify` | `true` | Check each object's SHA-256 against the manifest |
| `--store` + backend flags | | as above (`s3` or `nfs`) |

Refuses to run if the target device is smaller than `volumeCapacityBytes`. A larger target is
allowed; the tail is untouched.

---

## `cbt-backup inspect`

Prints the manifest and validates the invariants in `data-model.md`. Exit 4 on violation.
Read-only; safe against a live backup set. Requires no block device.
