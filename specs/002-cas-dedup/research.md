# Research: CAS dedup design decisions

Each entry is a decision with its rationale and the rejected alternative, in the
style of 001/research.md. These record *why*, so the plan and code don't have to
re-argue them.

## R1 — Chunk and pack are different units

**Decision:** the dedup unit (chunk) and the storage unit (pack) are separate.
**Rejected:** chunk == pack (one object per chunk).
**Why:** dedup wants *small* units (so identical content matches often); object
stores want *large* objects (or you drown in objects/inodes and go request-bound
instead of bandwidth-bound). One unit cannot satisfy both. chunk==pack at 256 KiB
= 4.19 M objects/TiB (explosion); at 4 MiB = near-zero dedup. Separating them —
small chunks packed into big objects — gets both.

## R2 — Chunk size: 256 KiB, fixed grid anchored at offset 0

**Decision:** fixed-size chunks on a global grid (`chunk i = [i·C, (i+1)·C)`),
default C = 256 KiB, `--chunk-size` configurable, **immutable per backup set**.
**Rejected:** aligning chunk boundaries to CBT extents; matching CBT's 8 KiB.
**Why:** the CBT extent size (8 KiB fixed, or 8 KiB–8 MiB variable) says only
*which bytes changed*; it must not set the chunk size, or the same data would be
carved differently each run and dedup would collapse. A stable grid makes the
same logical data always hash to the same chunk. 8 KiB chunks are unaffordable
for a software CAS (134 M chunks/TiB, 4.3 GB recipe/TiB, 161 MB bloom/TiB, poor
zstd). 256 KiB balances dedup granularity, metadata, and small-write amplification
(an 8 KiB change reads/stores a full 256 KiB chunk — 32× — accepted). Chunk size
is immutable per set because incremental recipes reference grid positions that
must align with the parent for `HOLE` inheritance; changing it starts a new set,
like the existing "resized volume → new set" rule.

## R3 — Pack size: 128 MiB–512 MiB, self-describing footer

**Decision:** aggregate chunks into packs of `--pack-size` (default 256 MiB,
clamp 128–512 MiB), streamed to a scratch temp file then uploaded as one object.
Each pack ends with a footer listing `{hash, offset, len}` for its chunks.
**Why:** object count becomes `stored_bytes / pack_size` (~4 K objects/TiB at
128 MiB), independent of chunk size — this is what makes 256 KiB chunks viable.
The footer makes packs self-describing, so the chunk index is rebuildable by
scanning footers (R5).

## R4 — Recipe: compact binary, references chunks by hash

**Decision:** per-backup recipe is a versioned binary object (see data-model),
not JSON. It stores a 2-bit type per grid position (`DATA`/`ZERO`/`HOLE`) plus a
packed table of 32-byte hashes for `DATA` positions. It references chunks **by
hash**, never by pack location.
**Rejected:** JSON (280 MB/TiB and multi-second parse for 4 M entries); storing
pack locations in the recipe.
**Why:** binary is ~134 MB/TiB and streams. Referencing by hash (not location) is
what lets GC/repack (v2) reorganize packs by updating only the index, without
rewriting any backup's recipe.

## R5 — Index is a rebuildable accelerator; Bloom filter in front

**Decision:** a global `hash → (pack, offset, len)` index, treated as a *cache*
rebuildable from pack footers, plus a Bloom filter object for fast "definitely
new" checks. The source of truth is packs + recipes in the backend.
**Why:** dedup correctness rests on content-addressing (existence in the store),
not on the index. The index/bloom only make the common case fast. If lost or
stale, rebuild/refresh — no correctness impact.

## R6 — No SQLite; in-memory sharded map + Bloom; cgo-free

**Decision:** in-RAM structures are a sharded `map[[32]byte]struct{}` (this-run
exact set) and a Bloom filter (all known chunks). Optional local persistence uses
**bbolt** (pure Go), never SQLite.
**Rejected:** SQLite as index.
**Why:** (a) the project builds `CGO_ENABLED=0`; the standard SQLite driver needs
cgo. (b) A shared SQLite over NFS/S3 is unsafe (broken locks / no random writes).
(c) Lookup latency is dominated by the *backend round trip*, which a Bloom filter
removes for new chunks — a B-tree doesn't help. Pointer-free map keys keep the GC
from scanning the map; sharding removes lock contention; the map degrades to
bloom-only at scale (~1.2 B/chunk vs ~55 B/chunk).

## R7 — GC by mark-and-sweep + repack; deferred to v2

**Decision:** v1 is append-only (no deletion). v2 GC derives liveness by scanning
all surviving recipes (mark), sweeps unreferenced chunks, and repacks live chunks
out of mostly-dead packs.
**Rejected:** incremental refcount database.
**Why:** incremental refcounts need transactions + locking the design lacks, and
a wrong refcount silently corrupts other backups (the one unacceptable bug).
Mark-and-sweep is stateless and rebuildable. Deferring it keeps the dangerous
delete path out of v1 entirely.

## R8 — Compress per-chunk (zstd), not qcow2-native

**Decision:** each *unique* chunk is zstd-compressed individually before packing.
**Why:** dedup on the *uncompressed* content hash (so identical data matches),
then compress once per unique chunk. Per-chunk (not per-pack) compression keeps
ranged reads decompressable. Whole-file/qcow2-native compression is unsafe for
the same reason as 001 §5.7 and defeats block dedup.

## R9 — Reuse both extent sources (CBT and full-scan)

**Decision:** the CAS chunker consumes the existing extent stream — the CBT
`iterator` when a SnapshotMetadataService exists, else `emitter.FullScan` (`dd`).
**Why:** requirements 3 and 4. The "which bytes to read" logic is already built and
tested; CAS only changes "where the bytes go" (chunker/packer instead of NBD).

## R10 — Backend-independent via the existing `objstore.Store`

**Decision:** chunks, packs, recipes, index, and bloom are all ordinary keyed
objects written through `objstore.Store` (S3 or NFS).
**Why:** requirement 5; the interface is already backend-independent and atomic on
write. CAS adds a key layout, not a new backend.

## R11 — Chain ops = recipe rewrites (rebase/commit/synthetic-full)

**Decision (v2):** qcow2 backing-chain operations map to metadata-only recipe
rewrites — no data movement:
- **commit / delete base** = fill the child's `HOLE` positions from the base's
  recipe (inherit hash/`ZERO`), mark the child a standalone full, drop the base
  recipe, then GC the base's now-orphaned chunks.
- **synthetic full / drop prefix** = compose a recipe against all ancestors
  `0..k` (child wins per position), write it as a full, drop `0..k-1`, GC.
**Why:** chunks are content-addressed and shared, so consolidation rewrites a
~134 MB/TiB recipe instead of copying the volume (unlike `qemu-img commit`). Space
is reclaimed by GC, and cross-backup/volume sharing means only truly-orphaned
chunks are freed.

## R12 — Constitution principle II amendment (proposed)

Principle II ("Do not reimplement the image format") forbids reimplementing
qcow2's cluster allocation / zero-clusters / backing-chain resolution. The CAS
format re-implements the *equivalent* semantics (grid map, `ZERO`, `HOLE`
inheritance) in the recipe. Proposed amendment (bump constitution to v1.1.0):

> **II. Do not reimplement the image format.** On the **qcow2** path, cluster
> allocation, refcounts, zero-clusters, and backing-chain resolution are
> delegated to QEMU without exception. The **CAS** path deliberately implements
> its own sparse map (`DATA`/`ZERO`/`HOLE`) and chain resolution, because a
> content-addressed dedup store has no QEMU equivalent; in exchange it carries the
> §5 correctness invariants explicitly and must pass the zeroed-region and
> restore-compare regression gates before shipping.

This keeps the qcow2 default under the original rule and scopes the exception to
CAS. **Ratify before implementation begins** (tasks T001).

## R13 — Progress reporting: shared, time-based, uniform

**Decision:** one `internal/progress` reporter, used by both formats and both
operations, logging on a time interval (default 5s, `CBT_PROGRESS_SECONDS`).
**Rejected:** count-based throttling; per-format bespoke logging.
**Why:** a count-based throttle (the old qcow2 "every 50 records") still looks
hung when records are large or sparse, and gives no signal during a full-scan or
a `qemu-img convert`. Time-based guarantees a line every N seconds regardless of
work shape. A single reporter keeps the line shape identical across qcow2/cas and
backup/restore, so operators read one format. Note a latent bug this surfaced:
`qemu.run()` buffers stdout, so the qcow2 restore's `qemu-img convert -p` progress
was invisible; `ConvertToDevice` now streams and re-emits it through the reporter.
Fields are computed lazily so per-chunk `Tick` calls stay cheap.
