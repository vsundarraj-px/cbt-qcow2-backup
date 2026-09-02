# Plan: CAS dedup format

## Constitution check

- **I (no silent wrong restore):** upheld — `ZERO`/`HOLE` carry the §5.1 semantics
  explicitly; gated by the zeroed-region and restore-compare tests.
- **II (don't reimplement the image format):** **amended** — see research R12.
  Ratify the v1.1.0 amendment (T001) before code.
- **III (CBT untrusted):** unchanged — reuses the emitter's validation.
- **IV (idempotent/resumable):** content-addressing makes re-store idempotent;
  packs and recipes are write-once; v1 append-only.
- **V (least privilege):** unchanged — no new RBAC; same pod security.
- **VI (verifiable without restore):** chunks self-verify by hash; packs/recipes
  carry trailer hashes; manifest records counts.
- **VII (hostpath first):** all acceptance scenarios run on the hostpath driver.

## Architecture

Shared, unchanged: snapshot resolve (`internal/k8s`), CBT-vs-full-scan decision
and the extent source (`internal/backup` gate + `internal/emitter`), backend
(`internal/objstore`), CLI (`cmd/cbt-backup`).

New package `internal/cas`:

```
internal/cas/
    chunk.go      grid math; classify a chunk (DATA/ZERO/HOLE); SHA-256
    pack.go       PackWriter (stream chunks→scratch temp→upload), footer; PackReader (ranged)
    index.go      chunk index load/rebuild(from footers)/lookup/put; bbolt-backed local cache (optional)
    bloom.go      Bloom filter: load/build/probe/add/save
    recipe.go     recipe binary encode/decode + walk
    backup.go     CAS backup orchestration (consumes the extent stream)
    restore.go    CAS restore orchestration (recipe walk → device)
```

Reuse map:

| Need | Reused from |
|---|---|
| which bytes changed | `iterator` (CBT) or `emitter.FullScan` (dd) — R9 |
| read full chunk from snapshot | `os.File.ReadAt` on the device (as emitter does) |
| object put/get/exists (S3/NFS) | `objstore.Store` — R10 |
| chunk compression | `internal/compress`'s zstd (per-chunk) — R8 |
| progress reporting | `internal/progress` (shared with qcow2) |

Shared new package `internal/progress`: a time-throttled reporter used by both
formats and both operations, so backup/restore never look hung. Default 5s,
override `CBT_PROGRESS_SECONDS`. Same line shape everywhere (see spec §2a).

### Deviations from this plan (as built)

- **T011 (emitter refactor) was NOT done.** To keep the tested qcow2 path
  literally untouched (user requirement), the CAS path has its **own** validating
  emitter in `internal/cas/backup.go` rather than sharing a refactored
  `internal/emitter`. The constitution-III tuple validation is therefore
  duplicated (documented in both places) — an accepted trade for a frozen qcow2
  path. `internal/emitter` is unchanged except that qcow2 backup now drives its
  `Progress` callback through `internal/progress`.
- **T018 (pipeline) was NOT done.** v1 is single-threaded (correctness first);
  the read→hash→dedup→compress→pack worker pool is a later optimization.
- **CAS manifest = its own type in `internal/cas` (option B)**, not an extension
  of `internal/manifest`. The qcow2 manifest is untouched.
- **qcow2 restore convert** now streams `qemu-img -p` through `internal/progress`
  (was buffered/invisible) — a cross-cutting fix that also touched `internal/qemu`.

## Extent source → chunker

The CAS backup path drives the emitter interface but with a **CAS sink** instead
of the qcow2/NBD sink: for each touched grid chunk, read the full chunk from the
device, classify, and for `DATA` hash → bloom/index/store-check → (new) compress +
append to the open pack → record in the recipe. This means factoring the emitter's
"iterate extents, classify" loop away from its "write to NBD" tail so both the
qcow2 and CAS sinks can reuse the front half.

## Pipeline (latency/throughput, research R6/R3)

Bounded worker pool: read chunk → SHA-256 (SHA-NI) → bloom probe → (maybe) store
existence check → (new) zstd + append to a per-worker pack. Packs finalize at
`--pack-size` and upload via multipart; many chunks in flight so backend RTT is
hidden. Recipe entries are written in chunk-index order (buffered/sorted).

## CLI additions

| Flag | Env | Default | Meaning |
|---|---|---|---|
| `--format` | `CBT_FORMAT` | `qcow2` | `qcow2` or `cas` |
| `--dedup-chunk-size` | `CBT_DEDUP_CHUNK_SIZE` | `262144` | CAS dedup chunk size (immutable per set); distinct from the qcow2 path's `--chunk-size` (NBD request size) |
| `--pack-size` | `CBT_PACK_SIZE` | `268435456` | CAS pack target (clamp 128–512 MiB) |
| `--bloom` | `CBT_BLOOM` | `true` | enable the Bloom filter accelerator |
| (env only) | `CBT_PROGRESS_SECONDS` | `5` | progress log interval (both formats, backup + restore) |

`inspect` reports `format` and, for CAS, per-entry chunk/dedup stats. `--compress`
in CAS mode controls per-chunk zstd (default on).

## Phasing

- **Phase A — read/write path (v1, append-only):** chunk, pack, recipe, bloom,
  index (rebuildable), CAS backup + restore, both extent sources, both backends,
  full + incremental. No deletion/GC.
- **Phase B — verification:** the acceptance gates (esp. zeroed-region and
  restore-compare) on the hostpath driver; dedup-ratio and throughput measurement.
- **Phase C — GC + consolidation (v2):** mark-and-sweep, pack repack, recipe
  forward-merge (commit / synthetic full / delete-base — research R11), with the
  locking model this needs. Not in v1.

## Risks

- **Small-write amplification** at 256 KiB — measure; lever is `--chunk-size` or
  future CDC.
- **Pipeline back-pressure / scratch** for in-flight packs — bound concurrency;
  packs stream to scratch temp files, not RAM.
- **Index/bloom staleness** — always safe to rebuild from pack footers; never a
  correctness dependency.
- **Phase C GC** is the genuinely hard, correctness-sensitive part — kept out of v1
  deliberately.
