# Data model: CAS dedup format

All multi-byte integers are little-endian. All hashes are SHA-256 (32 bytes).

## 1. Object layout in the backend

Under the store prefix, a CAS backup set is:

```
<prefix>/<backupSetID>/
    manifest.json                     # set metadata + list of backups (JSON)
    recipes/<index>.recipe            # per-backup chunk map (binary, R4)
    index/chunks.idx                  # hash -> (pack, offset, len)   (rebuildable)
    index/bloom.bin                   # Bloom filter over known hashes (rebuildable)
<prefix>/_packs/                      # SHARED across all sets/volumes
    <pack-id>.pack                    # many compressed chunks + footer
```

`_packs/` (and, in v2, the index/bloom) are **shared** so dedup spans sets and
volumes. Recipes and the manifest are per-set. Chunks are addressed by hash; the
index resolves hash → physical location.

## 2. The chunk grid

The logical volume `[0, capacity)` is divided into fixed chunks of `chunkSize`
(default 256 KiB), anchored at offset 0: `chunk i = [i·chunkSize, (i+1)·chunkSize)`,
`chunkCount = ceil(capacity / chunkSize)`. The last chunk may be short. Grid is
independent of CBT extent boundaries (research R2) and immutable per set.

A CBT/full-scan extent is mapped by marking every grid chunk it overlaps as
*touched*; each touched chunk is processed once (full chunk read from the snapshot
device, classified, hashed).

Per-chunk classification (the 001 §5 rule, in CAS terms):
- **DATA** — chunk read as non-zero → hashed, deduped, stored; recipe holds its hash.
- **ZERO** — chunk read as all zero → recipe holds `ZERO`; **overrides** parent.
- **HOLE** — chunk not touched this backup (incremental only) → recipe holds
  `HOLE`; **inherits** parent. A full has no `HOLE` (unallocated → `ZERO`).

## 3. Recipe format (`recipes/<index>.recipe`)

```
magic        [8]  "CBTRCPE1"
version      u32
flags        u32        bit0 = incremental (HOLE permitted)
chunkSize    u32
capacity     u64
chunkCount   u64
hashAlgo     u8         1 = sha256
hashLen      u8         32
reserved     [6]
─────────────────────────────────────────────────────────
typemap      2 bits × chunkCount, packed   (DATA=0 ZERO=1 HOLE=2, 3=reserved)
hashtable    hashLen × dataChunkCount        packed, in ascending chunk-index order
─────────────────────────────────────────────────────────
trailer      [32]  sha256 of all preceding bytes
```

- Position implies offset (`i·chunkSize`); no offsets stored.
- `dataChunkCount` = count of DATA entries in the typemap; the hashtable is read
  in lockstep with the typemap walk.
- The whole recipe object MAY be zstd-wrapped for storage (the typemap compresses;
  hashes don't) — `compressionType` on the manifest entry records it.

**Restore walk** for target index k: compose entries `0..k`; for each chunk index
i take the *topmost* non-HOLE entry — DATA → fetch chunk by hash, write at
`i·chunkSize`; ZERO → write zeros; all-HOLE across the chain → zero (base) — then
one pass to the device. (Equivalently: zero the device, apply `0..k` in order,
later entries overriding.)

## 4. Pack format (`_packs/<pack-id>.pack`)

```
[ chunk blob ][ chunk blob ] ... [ chunk blob ][ footer ][ footer-len u32 ][ magic "CBTPACK1" ]
```

- Each **chunk blob** is one zstd-compressed chunk (research R8). Its byte range
  within the pack is `(offset, len)`.
- **footer**: a packed table of `{ hash[32], offset u64, len u32, rawLen u32 }`
  for every chunk in the pack (rawLen = uncompressed size, for a read-time
  integrity check). Makes the pack self-describing → index is rebuildable.
- `pack-id` = SHA-256 of the pack contents (content-addressed pack) or a random
  128-bit id; content-addressed is preferred so a re-uploaded identical pack
  dedups and writes are idempotent.
- Packs are immutable once written; only v2 GC creates new packs and deletes old.

**Read one chunk:** index → `(pack, offset, len)` → ranged read `[offset, offset+len)`
→ zstd-decompress → verify length/hash.

## 5. Chunk index (`index/chunks.idx`) — rebuildable

A compact map `hash → (packId, offset, len)`. On-backend form: a sorted array of
`{hash[32], packId[16], offset u64, len u32}` records (binary, mmappable) plus a
trailer hash; or a set of per-pack index blobs merged at load. Either way it is a
**cache**: if missing/stale, rebuild by listing `_packs/` and reading footers.

In-RAM during a run (research R6):
- sharded `map[[32]byte]struct{}` of hashes confirmed/written this run;
- Bloom filter loaded from `index/bloom.bin` (`~1.2 B/chunk`, k=7, 1% FP), giving
  "definitely new" locally and dropping to bloom-only when the exact map would
  exceed a memory budget.

## 6. Manifest additions (`manifest.json`, JSON)

Extends the 001 manifest with CAS fields:

```jsonc
{
  "apiVersion": "cbt-qcow2-backup/v1",
  "format": "cas",                 // "qcow2" (default) | "cas"
  "backupSetID": "...",
  "sourceNamespace": "...", "sourcePVC": "...", "csiDriver": "...",
  "volumeCapacityBytes": 10737418240,
  "chunkSizeBytes": 262144,        // immutable per set
  "packSizeBytes": 268435456,      // target; informational
  "entries": [
    {
      "index": 0,
      "kind": "full",              // full | incremental (chain rule from 001)
      "parentIndex": null,
      "recipeKey": "recipes/00000.recipe",
      "recipeSHA256": "…64 hex…",
      "compressionType": "zstd",   // of the recipe object; chunks are always zstd
      "snapshotName": "...", "snapshotHandle": "...", "baseSnapshotHandle": "...",
      "volumeCapacityBytes": 10737418240,
      "blockMetadataType": "FIXED_LENGTH | VARIABLE_LENGTH | FULL_SCAN",
      "chunkCount": 40960, "dataChunkCount": 12034, "zeroChunkCount": 128,
      "holeChunkCount": 28798,     // 0 for a full
      "newChunkCount": 12034,      // chunks this backup actually stored (dedup ratio = new/data)
      "logicalBytes": 10737418240, "storedBytes": 786432000,
      "createdAt": "..."
    }
  ],
  "updatedAt": "..."
}
```

Chain invariants from 001 carry over (entry 0 = full, no parent; entry i>0 =
incremental, parentIndex = i-1, baseSnapshotHandle = parent.snapshotHandle). The
qcow2-specific `objectKey` is replaced by `recipeKey`; `format` selects the reader.

## 7. Invariants (validated on manifest load and after each backup)

- `chunkSizeBytes` identical across all entries in a set; `format` == "cas".
- Every `DATA` position's hash resolves via the index to a stored chunk
  (`Exists`), and the recipe trailer hash verifies.
- A `ZERO` never silently becomes `HOLE` (the §5.1 guard) — checked by the
  zeroed-region regression gate.
- A full entry has `holeChunkCount == 0`.
- `newChunkCount ≤ dataChunkCount` (dedup can only remove work, never add).
