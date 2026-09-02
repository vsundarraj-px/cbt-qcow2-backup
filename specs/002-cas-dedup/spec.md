# Spec: Content-addressed dedup backup (CAS format)

**Status:** design · unbuilt
**Depends on:** 001-cbt-qcow2-backup (reuses the CBT read side, `objstore.Store`, the
manifest concept, and the emitter's extent classification)

---

## 1. Summary

Add a second backup **format** alongside the existing qcow2 chain: a
content-addressed store (CAS) that deduplicates data across backups, backup sets,
and volumes, and is backend-independent (S3 or NFS). qcow2 stays the default; CAS
is opt-in via `--format cas`.

Instead of one qcow2 object per backup, a CAS backup produces:
- **chunks** — fixed-size (default 256 KiB), content-addressed by SHA-256, deduped;
- **packs** — many chunks aggregated into large objects (128 MiB–512 MiB) so the
  object/inode count and per-request overhead stay sane and throughput is
  bandwidth-bound, not request-bound;
- a **recipe** per backup — a compact binary map of chunk-hash-per-logical-position,
  encoding the full/incremental chain via `HOLE` inheritance;
- a rebuildable **chunk index** (`hash → pack, offset, len`) and a **Bloom filter**
  to make write-time dedup lookups fast without a per-chunk round trip.

## 2. Requirements (the seven, verbatim intent)

1. **Chunk 256 KiB** (efficient default, `--dedup-chunk-size` configurable, immutable
   per set — distinct from the qcow2 path's `--chunk-size`/NBD request size);
   **packing 128 MiB–512 MiB** (`--pack-size`, configurable).
2. **Bloom filter enabled** for dedup lookups.
3. **`dd` full-device path** for a StorageClass whose driver has no
   SnapshotMetadataService (no CBT) — reuse `emitter.FullScan` as the extent source.
4. **CBT path** for a driver that supports it — reuse the `iterator` stream.
5. **Works on both S3 and NFS** — reuse the backend-independent `objstore.Store`.
6. **Full + incremental**, with a **clean restore** of any point in the chain.
7. **Existing qcow2 remains an option** (the default); CAS is additive.

## 2a. Observability — progress reporting (both formats)

Long-running phases MUST emit periodic progress so the process never looks hung.
A shared `internal/progress` reporter logs time-throttled lines (default every 5s,
override with `CBT_PROGRESS_SECONDS`) with a uniform shape across **both formats
and both operations**:

```
msg=progress op=<phase> bytes=… capacity=… pct=… MBps=… etaSec=… <phase stats>
```

- `qcow2-backup` / `cas-backup` — reported through the copy loop.
- `qcow2-restore` — `qemu-img convert -p` output is parsed live and re-emitted
  through the same reporter (previously it was buffered and invisible).
- `cas-restore` — reported through the recipe/chunk-write walk.

Only the `op` label and trailing per-phase stats differ; the line shape and the
final `msg="progress done"` summary are identical.

## 3. Non-goals (v1)

- **Garbage collection / retention deletion.** v1 is **append-only**: backups and
  chunks are only ever added. Deletion, mark-and-sweep GC, pack repacking, and
  chain consolidation are designed (see research R7/R11) but deferred to v2. This
  keeps the dangerous "delete a still-referenced chunk" path out of v1.
- Content-defined (variable) chunking — fixed grid only; revisit if small-write
  amplification proves costly.
- Cross-format conversion (qcow2 chain ↔ CAS).
- Encryption at rest beyond backend SSE.

## 4. Format selection

`--format qcow2|cas` (env `CBT_FORMAT`, default `qcow2`). The flag branches the
orchestration *after* the shared setup (snapshot resolve, CBT-vs-full-scan
decision, device open). Both formats consume the same extent source:

```
                          ┌── qcow2 ──► qemu-nbd ► qcow2 object (± zstd blob)
snapshot ─► extents ──────┤
  (CBT or FullScan)       └── cas   ──► chunker ► packer ► chunks/packs + recipe
```

## 5. Correctness invariants (carried from 001 §5)

- **Zeroed regions restore as zeros, never as stale parent data.** In CAS this is
  the `ZERO` recipe entry, which *overrides* the parent exactly as a qcow2
  `QCOW_OFLAG_ZERO` cluster does. A changed-to-zero chunk is recorded `ZERO`,
  never dropped to `HOLE`.
- **Unchanged regions inherit the parent** via `HOLE` — the CAS equivalent of
  qcow2 backing-chain resolution.
- **An extent we could not read aborts the backup.**
- **CBT metadata is untrusted** — the same validation the emitter already applies.
- **Every object is verifiable without a restore**: chunks are self-verifying
  (their key *is* their SHA-256), recipes and packs carry a trailer hash, and the
  manifest records per-backup chunk/byte totals.

## 6. Acceptance scenarios

1. **Full backup, CBT, S3** — dedup identical chunks within the run; verify object
   count ≈ `stored_bytes / pack_size`, not chunk count.
2. **Full backup, no-CBT, NFS** — `dd` full scan path produces an identical logical
   result; inodes ≈ pack count.
3. **Incremental** — transferred/stored bytes ≈ *new unique* changed bytes;
   unchanged chunks are `HOLE`.
4. **Zeroed-region regression** (the 001 T029 gate, CAS variant) — write a pattern,
   snapshot, zero the region, snapshot, back up, restore, assert zeros — proves
   `ZERO` overrides parent.
5. **Restore any index k** — byte-for-byte equals the source at snapshot k.
6. **Cross-backup dedup** — a second full of unchanged data stores ≈ 0 new chunks.
7. **Resumability** — kill mid-run, re-run, converge (content-addressing makes
   re-store idempotent).

## 7. Open questions deferred to the plan

- Pack finalization on crash (partial pack in scratch) — recover or discard.
- Index/bloom refresh cadence and the rebuild-from-pack-footers fallback.
- Concurrency limits for the read→hash→compress→pack pipeline.
