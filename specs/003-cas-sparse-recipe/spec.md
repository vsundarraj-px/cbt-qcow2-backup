# Spec: Sparse CAS recipe + synthetic full

**Repo:** cbt-qcow2-backup · branch `003-cas-sparse-recipe`
**Status:** implemented (A + B) · GC deferred
**Landed:** `5f2e9ee` (A: sparse recipe + footprint restore) · `37af821` (B: synthetic full every N)
**Builds on:** 002-cas-dedup (packs, index, manifest, recipe)

---

## 1. Problem

The CAS recipe was **dense over the whole device capacity**: a 2-bit typemap entry
for every position of the volume, on *every* backup. At scale this cost three ways:

1. **Restore loop** ran `0 .. capacity/chunk` — e.g. 6.29M iterations for a 1.5 TB
   volume — regardless of how little was allocated or changed.
2. **Zero-write penalty:** a 1.5 TB volume with 100 MB allocated restored by writing
   ~1.5 TB of zeros for the unallocated positions.
3. **Recipe footprint:** every recipe (even a 200 MB increment) carried a
   full-capacity typemap (~1.5 MB on disk, ~6 MB in memory), so a long chain held
   hundreds of MB of typemaps and the restore compose loop walked capacity, not change.

## 2. What changed

### A — Sparse recipe + footprint-bounded restore
- A recipe stores **only the positions a backup set** (extent list on disk, sparse
  map in memory). An **absent** position is HOLE in an incremental (inherit parent)
  or ZERO/unallocated in a full. Increment recipe size now scales with the *change*.
- Restore iterates the **footprint** = the union of every recipe's touched positions,
  not `0..ChunkCount`. Never-scanned space is left untouched on the target, which
  must be zeroed (always true for a freshly provisioned volume). This removes the
  1.5-TB-of-zeros write and bounds the compose loop to allocation/change.
- On-disk recipe is **v2** (extents); `DecodeRecipe` still reads the dense **v1**.

### B — Synthetic full every N increments
- A tunable cadence `N` (`--synthetic-full-every` / `CBT_SYNTHETIC_FULL_EVERY`, 0=off).
  After N increments since the last full, the backup writes its recipe as a **merged,
  resolved full** (compose `[lastFull..head] + this delta`, topmost non-HOLE wins) —
  metadata only, since the packs/index already hold every chunk.
- The manifest **re-anchors**: a full may sit mid-chain; `ChainTo` stops at the
  nearest preceding full, so a later restore reads a **short** chain instead of the
  whole history.
- N is one knob across the whole spectrum: **N=1** = synthetic full every increment
  (fastest, shallowest restore; footprint-sized recipe per backup); **large N** =
  incremental-forever (cheap backups; deeper restore walk).

## 3. Requirements

1. Increment recipe size ∝ change, not capacity. (3 marks over 1.5 TiB < 1 KiB.)
2. Restore visits only the footprint; a sparse volume restores without writing the
   unallocated remainder.
3. Backward compatible: existing v1 (dense) recipes still restore.
4. Correctness invariants preserved: an explicit ZERO still overrides a parent's data
   (never silently dropped to HOLE); a full has no HOLEs.
5. Synthetic full is metadata only (no chunk re-copy) and re-anchors the chain.

## 4. Non-goals / follow-ups

- **GC of orphaned chunks.** Re-anchoring (and overwrites) leave chunks referenced
  only by retired recipes. Reclaiming them = reachable-set walk + pack rewrite +
  index rebuild — a **separate design/commit** (deliberately deferred).
- **Sparse restore assumes a zeroed target.** Restoring onto a *dirty/reused* device
  would leave stale bytes in never-touched regions; the fresh-PVC restore path is safe.
- **Pack-batched / parallel / cached chunk fetch** — orthogonal restore-throughput
  work (per-chunk ranged GET is unchanged here).
