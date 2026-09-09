# Tasks: Sparse CAS recipe + synthetic full

`[x]` done · `[ ]` not started. Verify with `go build ./... && go test ./...`.

## Phase A — sparse recipe + footprint restore (`5f2e9ee`)
- [x] **T001** `recipe.go`: sparse `marks` map; `At` defaults (HOLE incr / ZERO full).
- [x] **T002** `SetData`/`SetZero` (always record ZERO) / `SetHole` (delete); `Touched()`.
- [x] **T003** v2 extent encode; `DecodeRecipe` dispatch v2 (`decodeExtents`) + v1 (`decodeDense`).
- [x] **T004** `Counts`/`DataChunkCount` recomputed from marks (absent ⇒ HOLE incr / ZERO full).
- [x] **T005** `restore.go`: iterate the touched-union footprint, not `0..ChunkCount`; drop untouched zero-writes.
- [x] **T006** tests: sparse increment footprint < 1 KiB over 1.5 TiB; round-trip; existing integration round-trips still pass.

## Phase B — synthetic full every N (`37af821`)
- [x] **T007** `Config.SyntheticFullEvery` + `--synthetic-full-every` / `CBT_SYNTHETIC_FULL_EVERY`.
- [x] **T008** `lastFullIndex` + `synthesizeFull` (compose `[lastFull..head]+delta` → resolved full).
- [x] **T009** backup emits the merged full + `Kind=full` when `index-lastFull >= N`.
- [x] **T010** `manifest.ChainTo` re-anchors at nearest full; `Validate` allows a mid-chain full.
- [x] **T011** tests: `synthesizeFull` composition; `ChainTo` re-anchor cases.
- [x] **T012** kdmp `cbtbackup` passes `CBT_SYNTHETIC_FULL_EVERY` through to the job.

## Phase C — verification
- [x] **T013** `go build ./...` + `go test ./...` green (cbt-qcow2-backup); kdmp/stork vendored build green.
- [ ] **T014** cluster smoke: 1 full + N increments with `CBT_SYNTHETIC_FULL_EVERY=N`; confirm entry N is `kind=full` and restore reads a short chain. — pending.
- [ ] **T015** benchmark restore of a sparse volume: footprint positions ≪ gridChunks; no multi-TB zero write. — pending.

## Deferred (separate design/commit)
- [ ] **T016** GC / pack compaction: reachable-set walk → pack rewrite → index/bloom rebuild → delete orphaned packs, gated by retention.
- [ ] **T017** restore throughput: pack-batched + parallel + cached chunk fetch (orthogonal to sparse/synthetic).
- [ ] **T018** sparse in-memory index + interned pack IDs (the other half of the memory story).
