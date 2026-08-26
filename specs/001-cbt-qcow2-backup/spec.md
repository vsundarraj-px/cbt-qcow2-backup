# Feature Specification: CBT-driven qcow2 incremental backup for block-mode PVCs

**Feature Branch:** `001-cbt-qcow2-backup`
**Created:** 2026-08-26
**Status:** Draft
**Input:** Back up a `volumeMode: Block` PVC — not necessarily a KubeVirt VM disk — using KEP-3314 changed-block metadata, producing a qcow2 chain in S3-compatible object storage.

---

## User Scenarios & Testing

### Primary story

A platform operator has a block-mode PVC backing a database. They want a nightly backup that
transfers only what changed since last night, stored off-cluster, restorable to a new PVC
with the same contents as the source at snapshot time.

### Acceptance scenarios

1. **Given** a 10 GiB block PVC with 1 GiB of written data and no existing backup set,
   **When** a backup runs,
   **Then** a full qcow2 appears in S3 whose allocated size is close to 1 GiB, a manifest is
   created with exactly one entry of kind `full`, and the VolumeSnapshot is retained.

2. **Given** an existing backup set whose head is `snap-0`,
   **When** 100 MiB is written to the source and a backup runs,
   **Then** an incremental qcow2 of roughly 100 MiB appears, the manifest gains an entry of
   kind `incremental` with `parentIndex: 0` and `baseSnapshotHandle` equal to `snap-0`'s CSI
   handle, and no full re-read of the volume occurs.

3. **Given** a chain of one full and two incrementals,
   **When** a restore to a fresh block PVC runs targeting the head,
   **Then** the restored device is byte-identical to the source volume as of the head
   snapshot, verified by SHA-256 over the full device.

4. **Given** a region that contained data at `snap-0` and was explicitly zeroed before `snap-1`,
   **When** the chain is restored to the head,
   **Then** that region reads as zeros, not as its `snap-0` contents.
   *(This is the regression test for the `NO_HOLE` trap.)*

5. **Given** a CSI driver that reports `VARIABLE_LENGTH` block metadata,
   **When** a backup runs,
   **Then** it succeeds with identical results to a `FIXED_LENGTH` driver on the same data.

6. **Given** a backup interrupted at 60% by pod eviction,
   **When** it is re-run,
   **Then** it completes and produces an image identical to an uninterrupted run.

### Edge cases

- Source device size ≠ `volume_capacity_bytes` from the response → abort with a clear error.
- Extent extending past `volume_capacity_bytes` → abort; do not clamp.
- Zero changed blocks between snapshots → produce a valid empty incremental, still recorded.
- `SnapshotMetadataService` CR absent for the driver → abort with "driver does not support CBT",
  do not silently fall back to a full read.
- Base snapshot deleted before the incremental runs → abort and recommend a new full.
- Manifest present but head object missing from the bucket → abort; chain is broken.

---

## Requirements

### Functional

- **FR-001** System MUST obtain changed-block metadata via the Kubernetes SnapshotMetadataService
  API using an audience-scoped ServiceAccount token minted per run.
- **FR-002** System MUST perform a full backup using `GetMetadataAllocated` when no prior entry
  exists for the backup set, or when a full is explicitly requested.
- **FR-003** System MUST perform an incremental using `GetMetadataDelta`, passing the CSI
  snapshot handle of the chain head as `base_snapshot_id`.
- **FR-004** System MUST read source data from a block device provisioned from the VolumeSnapshot
  being backed up, never from the live source PVC.
- **FR-005** System MUST write extents into a qcow2 image via `qemu-nbd`, at byte offsets
  identical to their offsets in the source volume.
- **FR-006** System MUST write all-zero extents using `NBD_CMD_WRITE_ZEROES` with
  `NBD_CMD_FLAG_NO_HOLE`, and MUST NOT skip them.
- **FR-007** System MUST validate every extent against the reported volume capacity and the
  strictly-increasing, non-overlapping guarantee, and MUST abort on violation.
- **FR-008** System MUST handle `FIXED_LENGTH` and `VARIABLE_LENGTH` metadata identically.
- **FR-009** System MUST run `qemu-img check` on the produced image before upload.
- **FR-010** System MUST upload each image as an immutable object and record its SHA-256,
  byte size, extent count, snapshot name, snapshot handle, and parent index in a manifest.
- **FR-011** System MUST record chain parentage in the manifest, and MUST NOT record a
  `backing_file` in the qcow2 header at backup time.
- **FR-012** System MUST reconstruct the chain at restore by applying `qemu-img rebase -u`
  in ancestor order, then a single `qemu-img convert` to the target block device.
- **FR-013** System MUST write zeros to unallocated ranges of the restore target so that a
  dirty target restores correctly.
- **FR-014** System MUST retain the VolumeSnapshot that a chain head refers to until a
  successor entry exists.
- **FR-015** System MUST delete the temporary block PVC after a run, on both success and failure.
- **FR-016** System MUST verify each downloaded object's SHA-256 against the manifest before use.
- **FR-017** System MUST track a resume cursor of the last fully-written extent and expose it
  in logs and run status.

### Non-functional

- **NFR-001** The backup pod runs unprivileged with all capabilities dropped.
- **NFR-002** No credential with a lifetime longer than the run is used to reach the
  SnapshotMetadataService.
- **NFR-003** Bytes transferred to object storage for an incremental MUST be within 10% of the
  bytes reported changed by CBT.
- **NFR-004** A failed run MUST leave no partial object visible at a manifest-referenced key.

### Out of scope for this feature

- Application quiescing / consistency groups.
- Chain consolidation, synthetic fulls, and GC of superseded objects.
- Encryption beyond bucket-level SSE.
- Multi-volume / whole-application backup.
- A Kubernetes controller and CRDs — this feature ships a CLI plus Job manifests.
- Filesystem-mode PVCs.

---

## Key Entities

- **BackupSet** — the chain for one source PVC. Identified by a stable `backupSetID`. Owns a
  manifest and an ordered list of entries.
- **ChainEntry** — one qcow2 object: its kind (full/incremental), its parent, the snapshot it
  represents, the CSI handle of that snapshot, and its integrity metadata.
- **Extent** — a `(byteOffset, sizeBytes)` tuple from the CBT stream.
- **SnapshotMetadataService CR** — cluster-scoped, named for the CSI driver; supplies the gRPC
  address, CA certificate and audience string.

---

## Review Checklist

- [x] No implementation detail in requirements that isn't a genuine external contract
- [x] Every requirement testable
- [x] Acceptance scenarios cover the known correctness traps
- [x] Out-of-scope explicitly bounded
- [ ] Reviewed against a real (non-hostpath) CSI driver's CBT behaviour — **pending**

## Open Questions

- **Q1** Which CSI drivers in our target environments actually advertise
  `SNAPSHOT_METADATA_SERVICE`? Ceph-CSI does. Confirm the rest before committing to a rollout.
- **Q2** Does the target driver require the base VolumeSnapshot object to exist, or only its
  handle? This changes retention materially. Assume "must exist" until proven otherwise.
- **Q3** Should the resume checkpoint live in S3 or in a ConfigMap? S3 assumed; revisit if
  checkpoint write amplification matters.
