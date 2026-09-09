# Plan: Sparse CAS recipe + synthetic full

Technical design. Refs as of `37af821`.

## A — sparse recipe (`internal/cas/recipe.go`)
- In memory: `marks map[int64]mark` where `mark = {t ChunkType; h [32]byte}`. Only
  DATA and ZERO are stored; **HOLE is the absence of a mark**.
- `At(i)`: mark if present, else default — HOLE (incremental) / ZERO (full).
- `SetData`/`SetZero` record; `SetHole` deletes. `SetZero` is **always recorded**
  (even in a full) so the scanned/allocated footprint includes it and restore can
  zero it onto a dirty target; only *never-scanned* positions stay absent.
- `Touched()` → sorted set positions = this recipe's footprint contribution.
- On-disk **v2**: header (unchanged) + `numExtents` + per extent `{start,count,type}`
  and, for DATA extents, `count`×32-byte hashes. `DecodeRecipe` dispatches on the
  version: v2 → `decodeExtents`, v1 → `decodeDense` (reads the old 2-bit typemap and
  populates the sparse map; a v1 full stays dense-behaving, which is fine — only new
  v2 backups get the sparse win).

## A — footprint-bounded restore (`internal/cas/restore.go`)
- Build `positions` = sorted union of every loaded recipe's `Touched()`.
- Loop over `positions` only (was `0..grid.ChunkCount`). For each, compose top-down
  (first non-HOLE wins): DATA → index → pack → `WriteAt`; ZERO → `WriteAt(zeros)` iff
  `ZeroTarget`. Untouched positions are never visited or written.
- Logs `cas: restore footprint positions=… gridChunks=…` so the reduction is visible.

## B — synthetic full (`internal/cas/backup.go`, `manifest.go`)
- `Config.SyntheticFullEvery int` (0=off), threaded from `cmd/cbt-backup`
  (`--synthetic-full-every` / `CBT_SYNTHETIC_FULL_EVERY`) via `internal/backup.Config`.
- After the delta recipe is built and packs/index are saved, if
  `kind == incremental && index - lastFullIndex(m) >= N`:
  `synthesizeFull(store, m, lastFull, delta)` loads `[lastFull..head]` recipes, appends
  the delta, composes the union footprint top-down into a resolved **full** recipe,
  and that is written as this entry's recipe with `Kind = full`.
- `manifest.ChainTo(index)` walks back to the nearest `KindFull` (entry 0 is always
  full, so it terminates) and returns `[thatFull..index]`.
- `manifest.Validate` allows a `KindFull` at `i>0` (synthetic; 0 holes; optional
  parentIndex = i-1). Incrementals still require parentIndex = i-1 + matching
  baseSnapshotHandle.

## Cost model (the N knob)
| | backup metadata | restore chain | recipe storage (100 PIT) |
|---|---|---|---|
| N=∞ (incr-forever, A only) | ∝ change | walk whole history | base + tiny deltas |
| N=k | cheap, 1 merge per k | ≤ k | + a full per k |
| N=1 | footprint recipe each backup | 1 recipe | ~full per backup |

`synthesizeFull` reads only recipes (no pack I/O); the packs/index are shared and
untouched, so a synthetic full copies **no data**.

## kdmp wiring
`pkg/drivers/cbtbackup` passes `CBT_SYNTHETIC_FULL_EVERY` through to the executor job
when it's set on the stork deployment (default off). No stork controller change; A is
entirely tool-internal (stork/kdmp just run the image).

## Deferred: GC / compaction
Re-anchoring and overwrites orphan chunks (referenced only by retired recipes). A
future pass: reachable-set = ⋃ hashes over retained recipes → rewrite packs dropping
dead chunks → rebuild index/bloom → delete old packs. Gated by retention policy.
