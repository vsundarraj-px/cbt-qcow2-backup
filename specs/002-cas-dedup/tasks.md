# Tasks: CAS dedup format

`[x]` done · `[~]` intentionally deviated (see note) · `[ ]` not started.
Status reflects branch `002-cas-dedup`. Phase C (GC) is v2, not v1.

## Phase 0 — Governance & setup

- [x] **T001** Ratify constitution **II** amendment; bumped to v1.1.0 (`bd95181`).
- [x] **T002** `--format` / `--dedup-chunk-size` / `--pack-size` / `--bloom` flags +
  Config fields; `cas` validated (`4b9e240`).
- [x] **T003** CAS manifest (option B: own type in `internal/cas`, `8ebffca`).
  - [ ] JSON-schema contract file for the CAS manifest (`contracts/` — still TODO;
    it is validated in code but has no schema doc yet).

## Phase 1 — Tests first

- [x] **T004** recipe encode/decode/walk + trailer + full-with-HOLE reject (`cea0b6c`).
- [x] **T005** chunk grid / extent→chunk mapping / classify; zero-not-skipped (`03ebc7c`).
- [x] **T006** pack write→footer→ranged read; content-addressed id (`a736973`).
- [x] **T007** bloom no-false-negatives / FP rate / round-trip (`50aa015`).
- [x] **T008** index put/lookup + rebuild-from-footers (`30c2402`).
- [x] **T009** integration: full backup→restore byte-compare; incremental
  zeroed-region override; restore-the-base (`cdde81d`).

## Phase 2 — Core implementation (v1, append-only)

- [x] **T010** `cas/chunk.go` grid, classification, hashing (`03ebc7c`).
- [~] **T011** emitter refactor — **NOT done by design.** CAS has its own
  validating emitter in `cas/backup.go`; `internal/emitter` is left frozen to keep
  the tested qcow2 path untouched. Validation is duplicated (documented). See
  plan.md "Deviations".
- [x] **T012** `cas/pack.go` writer/reader + footer (`a736973`).
- [x] **T013** `cas/bloom.go` + `cas/index.go` (`50aa015`, `30c2402`); sharded
  in-run map + bloom-only degradation is future work (single map for now).
- [x] **T014** `cas/recipe.go` (`cea0b6c`).
- [x] **T015** `cas/backup.go` orchestration (`cdde81d`).
- [x] **T016** `cas/restore.go` orchestration (`cdde81d`).
- [x] **T017** wire `--format cas` end-to-end; restore/inspect auto-detect (`d5bcab3`).
- [~] **T018** pipeline — **NOT done.** v1 is single-threaded (correctness first);
  worker-pool is a later optimization.

## Cross-cutting (added during implementation)

- [x] **T018a** `internal/progress`: shared time-throttled reporter; wired into
  qcow2 backup, cas backup, and cas restore; qcow2 restore streams
  `qemu-img convert -p` through it. Uniform line shape across both formats and
  both operations. `CBT_PROGRESS_SECONDS` override (`7b21b44`, `cbeec66`, `51b33bb`).

## Phase 3 — Validation (hostpath first, constitution VII)

- [ ] **T019** Full, CBT, S3 — dedup within run; object count ≈ storedBytes/packSize.
- [ ] **T020** Full, **no-CBT**, NFS — FullScan path; inode count ≈ pack count.
- [ ] **T021** Incremental — stored ≈ new-unique changed bytes; unchanged = HOLE.
- [ ] **T022** **Zeroed-region regression (CAS)** on-cluster. *Ship gate.*
      (The data-path case is already covered by T009; T022 is the on-cluster CBT run.)
- [ ] **T023** Restore any index k — byte-for-byte vs source at snapshot k.
- [ ] **T024** Cross-backup dedup — second full of unchanged data stores ≈ 0 new.
- [ ] **T025** Resumability — kill mid-run, re-run, converge.
- [ ] **T026** Measure dedup ratio, throughput, small-write amplification at 256 KiB.

## Phase C — GC & consolidation (v2, out of v1 scope)

- [ ] **T027** Mark-and-sweep GC over surviving recipes.
- [ ] **T028** Pack repack/compaction; index update without touching recipes.
- [ ] **T029** Recipe forward-merge: commit / delete-base / synthetic-full (R11).
- [ ] **T030** GC/backup concurrency + delete-safety tests.

## Not yet wired (deploy)

- [ ] A `deploy/` example Job for `--format cas` (mirrors the qcow2/NFS jobs) and
  a `CBT_PROGRESS_SECONDS` knob documented in the job env.
