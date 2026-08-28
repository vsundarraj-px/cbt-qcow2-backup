# Tasks: CAS dedup format

`[P]` = no shared files with other `[P]` tasks in the same phase.
Tests precede implementation (constitution VII). Phase C (GC) is v2, not v1.

## Phase 0 — Governance & setup

- **T001** Ratify the constitution **II** amendment (research R12); bump
  `.specify/memory/constitution.md` to v1.1.0. *Gate: nothing below lands first.*
- **T002** Add `--format`, `--chunk-size`, `--pack-size`, `--bloom` flags and the
  `format` branch in `cmd/cbt-backup` + `internal/backup` (no-op `cas` stub).
- **T003** Extend `internal/manifest` with `format`, `chunkSizeBytes`,
  `packSizeBytes`, and CAS entry fields; validation (chunkSize constant, full has
  no holes). Update `contracts/manifest.schema.json`.

## Phase 1 — Tests first (must fail before Phase 2)

- **T004** [P] `cas/recipe`: encode→decode round-trip; typemap/hashtable lockstep;
  trailer-hash mismatch rejected; DATA/ZERO/HOLE walk composes a chain correctly.
- **T005** [P] `cas/chunk`: grid math (offsets, short last chunk); extent→touched-chunk
  mapping; classify DATA/ZERO/HOLE; **a changed-to-zero chunk is ZERO, never HOLE**.
- **T006** [P] `cas/pack`: write chunks → footer → PackReader ranged read returns
  exact bytes; footer lists all chunks; pack id is content-addressed & idempotent.
- **T007** [P] `cas/bloom`: no false negatives; measured FP ≈ target; save/load round-trip.
- **T008** [P] `cas/index`: put/lookup; **rebuild from pack footers** equals the
  original; missing index → rebuild, no data loss.
- **T009** Integration harness (loopback file as device, fake CBT + FullScan
  sources, real `objstore` FS backend): full backup → restore → byte-compare.

## Phase 2 — Core implementation (v1, append-only)

- **T010** `cas/chunk.go` — grid, classification, hashing; lift `emitter.isZero`
  to a shared helper.
- **T011** Refactor `internal/emitter` so the "iterate extents + classify" front
  half is reusable by both the NBD (qcow2) sink and a CAS sink.
- **T012** `cas/pack.go` — PackWriter (stream→scratch→`objstore` upload, footer),
  PackReader (ranged get + decompress + verify).
- **T013** `cas/bloom.go` and `cas/index.go` — load/build/probe/add/save; sharded
  in-run map; bloom-only degradation; rebuild-from-footers.
- **T014** `cas/recipe.go` — encode/decode/walk.
- **T015** `cas/backup.go` — orchestrate: extent source (CBT or FullScan) → chunker
  → bloom/index dedup → packer → recipe → manifest entry. Pipeline (T018).
- **T016** `cas/restore.go` — load manifest+recipes `0..k`, compose, fetch chunks
  (batch by pack), write to device; ZERO/HOLE handling; verify.
- **T017** Wire `--format cas` end-to-end in `cmd/cbt-backup`; `inspect` reports
  CAS stats.
- **T018** Bounded read→hash→dedup→compress→pack pipeline; concurrency cap; packs
  stream to scratch temp files.

## Phase 3 — Validation (hostpath first, constitution VII)

- **T019** Full, CBT, S3 — dedup within run; object count ≈ storedBytes/packSize.
- **T020** Full, **no-CBT**, NFS — FullScan path; equivalent logical result; inode
  count ≈ pack count.
- **T021** Incremental — stored ≈ new-unique changed bytes; unchanged = HOLE.
- **T022** **Zeroed-region regression (CAS)** — pattern → snapshot → zero → snapshot
  → backup → restore → assert zeros. *Gate: nothing ships until this passes.*
- **T023** Restore any index k — byte-for-byte vs source at snapshot k.
- **T024** Cross-backup dedup — second full of unchanged data stores ≈ 0 new chunks.
- **T025** Resumability — kill mid-run, re-run, converge.
- **T026** Measure dedup ratio, throughput, small-write amplification at 256 KiB;
  decide whether `--chunk-size` guidance or CDC is needed.

## Phase C — GC & consolidation (v2, out of v1 scope)

- **T027** Mark-and-sweep GC over surviving recipes; identify orphaned chunks.
- **T028** Pack repack/compaction; index update without touching recipes.
- **T029** Recipe forward-merge: commit / delete-base / synthetic-full (research R11).
- **T030** Locking/concurrency model for GC vs concurrent backups; delete safety
  tests (**never free a still-referenced chunk**).

## Dependencies

```
T001 → T002,T003 → T004..T009 (tests) → T010..T018 (impl) → T017 → T019..T026
T011 precedes T015 (shared front half)
T012,T013,T014 precede T015 and T016
Phase C (T027..T030) depends on all of Phase 2/3 and is v2.
```
