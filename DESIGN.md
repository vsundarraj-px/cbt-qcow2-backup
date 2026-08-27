# System Design — CBT-driven qcow2 incremental backup for block-mode PVCs

**Status:** experiment / design-complete, unbuilt
**Scope:** full + incremental backup and restore of a `volumeMode: Block` PVC, driven by KEP-3314 changed-block metadata, stored as a qcow2 chain in S3.

---

## 1. The one-paragraph version

We never write qcow2 ourselves. We ask the CSI SnapshotMetadataService which byte ranges matter (allocated blocks for a full, changed blocks for an incremental), we read exactly those ranges from a raw block device, and we push them over NBD into a qcow2 file that `qemu-nbd` owns. QEMU handles cluster allocation, refcounts, sparseness and zero-clusters. The result is a sparse qcow2 per backup, uploaded to S3. Chain parentage lives in a JSON manifest, not in the qcow2 header — the header is patched in only at restore time with `qemu-img rebase -u`. Restore is then one `qemu-img convert` over the reconstructed chain.

---

## 2. Why each piece is what it is

| Decision | Chosen | Rejected | Why |
|---|---|---|---|
| qcow2 writer | `qemu-nbd` serving the image, we speak NBD | hand-rolled qcow2 writer | L1/L2 tables, refcounts, cluster allocation and zero-clusters are exactly the part that is easy to get subtly wrong and impossible to debug later |
| Reader | `pread` on the raw block device | second `qemu-nbd` on the source | CBT already tells us which ranges to read; we do not need `NBD_CMD_BLOCK_STATUS` on the source |
| No-CBT fallback | full device scan (read every byte, zero-detect) → full backup | fail hard when no `SnapshotMetadataService` | a driver without CBT can still be backed up; without a changed-block source the only correct result is a full. `--require-cbt` restores the hard-fail for operators who need deltas |
| Chain linkage | manifest JSON; `backing_file` written at restore via `rebase -u` | `qemu-img create -b parent` at backup time | otherwise `qemu-nbd` must open the whole parent chain at backup time, which means pulling every ancestor out of S3 to back up 200 MB of deltas |
| Zero handling | `NBD_CMD_WRITE_ZEROES` **with `NBD_CMD_FLAG_NO_HOLE`** | skip zero ranges; or write literal zero buffers | see §5 — this is the single most dangerous correctness trap in the whole design |
| Source of truth for data | temp block PVC provisioned from the VolumeSnapshot | the live in-use PVC | CBT metadata describes the *snapshot*. Reading the live volume gives you extents from time T and bytes from time T+n — silently corrupt |
| Store write | stage to scratch, then commit to the store | stream qcow2 directly to the store | qcow2 construction is random-access. There is no streaming qcow2 writer, so the object is always built whole in scratch first |
| Compression | zstd the finished qcow2 as an opaque blob | `qemu-img convert -c` (qcow2-native zstd) | native compression re-derives allocation and, with no backing file, turns zero clusters into holes — silently reintroducing the §5.1 stale-parent bug on a delta. Blob compression preserves the image byte-for-byte. See §5.7 |
| Backup store | pluggable `objstore.Store`: S3 or an NFS/POSIX directory | S3 only | the qcow2 chain + manifest is just keyed blobs; an on-prem NFS share is a common target and needs no bucket. Both backends share one interface and the same key scheme, so a manifest is portable between them |
| NBD client | small pure-Go client (~250 LOC) | cgo `libguestfs.org/libnbd` | no cgo, no vendoring of a C library into the image; baseline NBD is all we need for WRITE/WRITE_ZEROES/FLUSH. libnbd remains the upgrade path if we want AIO pipelining |

---

## 3. Data flow, step by step

```
                    ┌─────────────────────────────────────────────┐
                    │ 1. VolumeSnapshot snap-N of source PVC       │
                    │    (kept — it is the CBT base for snap-N+1)  │
                    └───────────────┬─────────────────────────────┘
                                    │ dataSource
                    ┌───────────────▼─────────────────────────────┐
                    │ 2. temp PVC  volumeMode: Block              │
                    └───────────────┬─────────────────────────────┘
                                    │ volumeDevices → /data
┌───────────────────────────────────▼──────────────────────────────────────┐
│ 3. Backup Job — one pod, one container                                   │
│                                                                          │
│   ┌────────────────┐  GetMetadataAllocated / GetMetadataDelta (gRPC/TLS) │
│   │ cbt-backup     │◄─────────────────────────────────────────────────┐  │
│   │ (Go)           │                                                  │  │
│   │                │  TokenRequest(audience) ──► kube-apiserver        │  │
│   │  emitter:      │                                                  │  │
│   │   for each     │                            external-snapshot-────┘  │
│   │   extent:      │                            metadata sidecar         │
│   │    pread ──────┼──► /data  (raw block device, temp PVC)              │
│   │    pwrite ─────┼──► unix:///scratch/nbd.sock                         │
│   └────────────────┘                    │                                │
│                                         ▼                                │
│                              qemu-nbd (child process)                    │
│                                         │                                │
│                                         ▼                                │
│                          /scratch/NNN.qcow2  (sparse, no backing)        │
│                                         │                                │
│                        qemu-img check ──┤                                │
│                        sha256 + multipart upload                         │
│                                         ▼                                │
└─────────────────────────────────────────┼────────────────────────────────┘
                                          ▼
                    s3://bucket/prefix/<backupSetID>/
                        manifest.json
                        000-full.qcow2
                        001-incr.qcow2   ← delta snap-0 → snap-1
                        002-incr.qcow2   ← delta snap-1 → snap-2
```

### Backup run, ordered

1. **Snapshot.** Create `VolumeSnapshot snap-N` on the source PVC. Wait `status.readyToUse`.
2. **Resolve handles.** Read `VolumeSnapshot.status.boundVolumeSnapshotContentName` → `VolumeSnapshotContent.status.snapshotHandle` (this is `base_snapshot_id` for the *next* run) and `.spec.driver` (selects the `SnapshotMetadataService` CR).
3. **Temp PVC.** Provision `volumeMode: Block` PVC with `dataSource: snap-N`, size = source PVC size. Wait `Bound`.
4. **Load manifest** from S3. Absent, or `--full` → full backup. Present → incremental with `PrevSnapshotID = manifest.head.snapshotHandle`.
5. **Create target.** `qemu-img create -f qcow2 -o cluster_size=64k /scratch/NNN.qcow2 <volumeCapacityBytes>`. No backing file.
6. **Start `qemu-nbd`** as a child process on a unix socket in the scratch `emptyDir`. Poll for the socket, then NBD handshake (`NBD_OPT_GO`).
7. **Iterate.** `iterator.GetSnapshotMetadata(ctx, Args{...})` with our `Qcow2Emitter`. The library mints the SA token via `TokenRequest` with the CR's audience, trusts the CR's CA cert, and streams `BlockMetadata{ByteOffset, SizeBytes}` records.
8. **Per extent:** chunk to ≤4 MiB, `pread` from `/data`, zero-detect, `NBD_CMD_WRITE_ZEROES|NO_HOLE` or `NBD_CMD_WRITE` at the same offset.
9. **Finish.** `NBD_CMD_FLUSH`, `NBD_CMD_DISC`, SIGTERM `qemu-nbd`, `qemu-img check`.
10. **Upload** with a streaming SHA-256, then append the entry and rewrite `manifest.json`.
11. **Retain `snap-N`.** Delete the temp PVC. Prune snapshots older than the retention floor.

### Restore run

1. Load manifest, pick target index `k`.
2. Download `entries[0..k]`, verify SHA-256 each.
3. Relink: for `i` in `1..k`, `qemu-img rebase -u -f qcow2 -F qcow2 -b <entry[i-1] local path> <entry[i] local path>`. `-u` is "unsafe" — it rewrites the header only, which is exactly right because the deltas were computed against that parent.
4. `qemu-img convert -f qcow2 -O raw -n -S 0 -t none -W <entry[k]> /data`.
   - `-n` — target device already exists, do not create.
   - `-S 0` — write zeros for unallocated ranges. Mandatory if the restore target may be dirty.

---

## 4. Full vs incremental — the only API difference

```go
// full
iterator.Args{ Namespace: ns, SnapshotName: "snap-0" }
// → GetMetadataAllocated

// incremental
iterator.Args{ Namespace: ns, SnapshotName: "snap-1",
               PrevSnapshotID: "<snapshotHandle of snap-0>" }
// → GetMetadataDelta
```

`PrevSnapshotID` is the **CSI handle**, not the VolumeSnapshot name. `PrevSnapshotName` also exists and resolves the handle for you; prefer the handle because the manifest already stores it and the name may have been pruned.

### 4.1 When the driver has no CBT

If no `SnapshotMetadataService` CR exists for the driver, there is no changed-block
source at all. Rather than fail, we fall back to a **full device scan**: read
`[0, capacity)` from the snapshot device sequentially through the same
zero-detecting NBD write path (`emitter.FullScan`, effectively a `dd` of the
snapshot into the qcow2). Everything downstream — zero clusters, `qemu-img
check`, SHA-256, manifest, restore — is identical to a CBT full; only the source
of the ranges differs, and the manifest records `blockMetadataType: FULL_SCAN`
so the entry's provenance is auditable.

Two rules keep this safe:

- **A full scan can only be chain entry 0.** Without CBT there is no delta to
  compute, so a full scan into a backup set that already has entries is refused
  (exit 3) — a full may only be index 0. Start a new backup set instead.
- **`--require-cbt` opts out of the fallback**, failing loudly (exit 3) when CBT
  is absent. Use it where a silent full-size read of a large volume would be
  unacceptable and incrementals are mandatory.

A missing CR, or a cluster where the CBT CRD is not installed at all, both count
as "no CBT". Any *other* error resolving the CR (RBAC denied, API unreachable) is
surfaced, not masked as "no CBT" — otherwise a misconfiguration would silently
turn every incremental into a full-size read.

---

## 5. The correctness traps

These are the ones that produce backups that restore *plausibly but wrongly* — the worst failure mode.

**5.1 `WRITE_ZEROES` must set `NBD_CMD_FLAG_NO_HOLE`.**
Without the flag, NBD grants QEMU `BDRV_REQ_MAY_UNMAP`. Since our image has no backing file at write time, qcow2 is free to satisfy that by *deallocating* the cluster. It reads back as zeros — so the backup verifies fine. Then at restore we `rebase` it onto a parent, and every deallocated cluster silently falls through to stale parent data. A region the application deliberately zeroed comes back with its old contents. Setting `NO_HOLE` forces an explicit qcow2 zero-cluster (`QCOW_OFLAG_ZERO`), which correctly overrides the backing file.

**5.2 Never skip a zero extent.** CBT reporting a range as changed, and that range now reading as zeros, means "this was zeroed". Skipping it leaves the parent's data visible after rebase. Same bug as 5.1, different cause.

**5.3 Handle `VARIABLE_LENGTH` and `FIXED_LENGTH` identically.** Do not assume `size_bytes` is constant, do not assume it is cluster-aligned, do not batch on the assumption of a fixed stride. The proto only guarantees ranges are strictly increasing and non-overlapping. Code against that guarantee and both types just work.

**5.4 Validate every extent against `volume_capacity_bytes`.** The response carries the capacity; reject `byte_offset < 0`, `size_bytes <= 0`, `byte_offset + size_bytes > capacity`, and any offset that regresses. A driver bug here becomes an out-of-bounds `pread` or a corrupt image.

**5.5 The base snapshot must still exist.** Most drivers require the base VolumeSnapshot to be present to compute a delta against its handle. Retention that prunes `snap-N-1` before `snap-N` is taken breaks the chain. Retention policy is a chain property, not a per-snapshot property.

**5.6 Verify capacity against the device.** `Seek(0, io.SeekEnd)` on `/data` must equal `volume_capacity_bytes`. A mismatch means the temp PVC was provisioned at a different size than the snapshot — resize it or fail loudly.

**5.7 Compress the file, not the qcow2.** It is tempting to store deltas with qcow2-native zstd via `qemu-img convert -c -o compression_type=zstd`. Do not. `qemu-img convert` re-derives cluster allocation from block status, and when the destination has no backing file — which every object here does at build time — it applies an optimisation that leaves zero regions *unallocated* instead of writing explicit zero clusters. Standalone, the image still reads as zeros; but once it is rebased onto a parent at restore, those now-holes fall through to the parent's stale data — the exact §5.1 failure, reached by a different route. So compression is applied to the *finished qcow2 file as an opaque byte stream* (zstd, in `internal/compress`): the image — every `QCOW_OFLAG_ZERO` cluster included — is preserved bit-for-bit, and only the stored/transferred blob is smaller. Restore decompresses back to the identical qcow2 before the `rebase -u` walk. The manifest's `sha256` and `objectSizeBytes` describe the compressed blob, so `GetFileVerified` checks integrity before decompression; `qemu-img check` on the reconstructed chain then validates the image itself.

---

## 6. Resumability

`Args.StartingOffset` exists so an interrupted stream can restart mid-volume. The emitter tracks a cursor of the last fully-written extent end. Persist it to `s3://.../<backupSetID>/.checkpoint-NNN.json` every M records; on restart, reopen the same partial qcow2 and pass `StartingOffset = cursor`. The proto guarantees no returned tuple ends before `starting_offset`, so replay is at worst one partially-rewritten extent — idempotent, because we write the same bytes to the same offsets.

For the first experiment this is stubbed; the cursor is tracked and logged but not persisted.

Both stores commit an object write-once and atomically — S3 through a single
`PutObject`, NFS through a temp file that is fsync'd and renamed into place. A
crashed or re-run backup therefore never leaves a half-written object for a later
run to read as if it were complete; a reader sees either the previous object or
the whole new one. Only `manifest.json` is ever overwritten, and its
read-modify-write is still unlocked (§8).

---

## 7. RBAC surface

The backup ServiceAccount needs, at minimum:

| Verb | Resource |
|---|---|
| `create` | `serviceaccounts/token` (its own SA — this is how the audience-scoped token is minted) |
| `create` | `selfsubjectreviews.authentication.k8s.io` (only if `SAName`/`SANamespace` are left unset) |
| `get`, `list`, `create`, `delete` | `volumesnapshots.snapshot.storage.k8s.io` |
| `get`, `list` | `volumesnapshotcontents.snapshot.storage.k8s.io` |
| `get`, `list` | `snapshotmetadataservices.cbt.storage.k8s.io` |
| `get`, `list`, `create`, `delete` | `persistentvolumeclaims` (temp PVC lifecycle) |

The sidecar independently authorizes the request via `TokenReview` + `SubjectAccessReview`, so a token alone is not sufficient — the SA must also be RBAC-authorized for the snapshot objects it names.

---

## 8. Known limits of this experiment

- Single-threaded NBD writes (one in-flight request). Expect ~200–400 MB/s on a unix socket. Pipelining via `libnbd` AIO or a request-window in our client is the obvious next step.
- `manifest.json` read-modify-write has no locking. Two concurrent runs on one backup set will lose an entry. Production needs conditional PUT (`If-None-Match`) or a lease.
- Scratch `emptyDir` must hold the largest single delta. Size it, or use a scratch PVC.
- No encryption at rest beyond whatever SSE the bucket enforces. qcow2 has native LUKS; unexplored here.
- Chain length is unbounded. Consolidation via `qemu-img commit` and periodic synthetic fulls is designed for but not implemented.
