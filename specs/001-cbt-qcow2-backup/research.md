# Phase 0 Research

## R1 — How do we get bytes into a qcow2?

**Decision:** `qemu-nbd` serves the image over a unix socket; we write at absolute offsets.

**Alternatives:**
- *Hand-written qcow2 writer.* Rejected. Refcount tables, L1/L2 indirection, cluster
  allocation and the zero-cluster flag are all load-bearing for correctness, and bugs surface
  only at restore time months later.
- *`qemu-img convert` per extent.* Rejected. No offset-targeted write mode; it converts whole
  images.
- *`qemu-io -c "write -f ..."` per extent.* Rejected. Process-per-extent; a volume with 50k
  changed extents means 50k forks.
- *`qemu-nbd --connect /dev/nbd0` (kernel client).* Rejected. Requires the `nbd` kernel module
  on the host and a privileged pod, violating Constitution V.

## R2 — Where does chain parentage live?

**Decision:** in `manifest.json`. The qcow2 header carries no `backing_file` at backup time;
`qemu-img rebase -u` writes it in at restore.

**Rationale:** if we created each incremental with `-b <parent>`, `qemu-nbd` would open and
validate the entire ancestor chain at backup time — meaning every ancestor image must be
present locally. To back up a 200 MB delta on a chain of thirty incrementals we would first
pull the whole chain out of S3. Recording parentage out-of-band makes each backup depend on
zero prior objects.

`qemu-img create -u -b parent` (unsafe create) would record the name without opening the
parent, but `qemu-nbd` then still fails to open the resulting image because the backing file
is missing. Rejected.

`rebase -u` is safe here in the precise sense that matters: "unsafe" means qemu does not
re-read the old and new backing files to reconcile data. That reconciliation is exactly what
we do *not* want, because the delta was already computed against that parent by the storage
system.

## R3 — Zero-filled extents

**Decision:** `NBD_CMD_WRITE_ZEROES` with `NBD_CMD_FLAG_NO_HOLE` set.

**The trap in full.** NBD maps "`WRITE_ZEROES` without `NO_HOLE`" onto QEMU's
`BDRV_REQ_MAY_UNMAP`. Our image has no backing file while we are writing it, so qcow2 may
legally satisfy a may-unmap zero write by deallocating the cluster — reading back as zeros,
which is correct *for that image in isolation*. `qemu-img check` passes. A read-back
verification passes. Then at restore we rebase the image onto its parent, and every
deallocated cluster now falls through to the parent's data. A region the application
deliberately zeroed reappears with its old contents.

Setting `NO_HOLE` forces qcow2 to record an explicit zero cluster (`QCOW_OFLAG_ZERO`), which
overrides the backing file after rebase. This is correct in both the standalone and rebased
cases.

**Alternatives:**
- *Skip zero extents entirely.* Rejected — identical bug, and it also loses the information
  that the range was deliberately zeroed.
- *Write literal zero buffers.* Correct but always allocates a full cluster of real data.
  Retained as a `--literal-zeroes` fallback for a qemu build whose `NO_HOLE` handling we do
  not trust.
- *Do not zero-detect at all; write whatever we read.* Simplest and always correct, but a
  freshly-provisioned volume's allocated-but-zero regions then materialise as real allocated
  clusters, inflating the full backup. Zero detection is the whole point of a sparse format.

## R4 — What do we read from?

**Decision:** a temporary `volumeMode: Block` PVC provisioned with
`dataSource: <VolumeSnapshot>`.

**Rationale:** the CBT stream describes the *snapshot*. Reading the live PVC pairs extent
boundaries from time T with byte contents from time T+n. The resulting image is internally
inconsistent in a way nothing downstream can detect. This is also the shape a real backup
product needs anyway — you cannot attach most CSI snapshots directly.

**Cost:** a full provision-and-attach cycle per run, which for some drivers is a full clone
and can dominate the runtime of a small delta. Noted; measure it. Drivers that support
attaching snapshot handles directly could skip this, but there is no portable API for it.

## R5 — Streaming to S3

**Decision:** stage the qcow2 on scratch, then multipart upload.

**Rationale:** qcow2 construction is inherently random-access — L2 tables are written at
cluster-allocation time and the header is finalised last. There is no streaming qcow2 writer.
`nbdkit-S3-plugin` can back an NBD export with object storage, which would let qemu write
"directly" to S3, but every L2 update becomes an object read-modify-write. Rejected as a
pathological access pattern for the first experiment; worth revisiting only if scratch space
turns out to be the binding constraint.

## R6 — NBD client library

**Decision:** a small in-tree pure-Go client.

**Alternatives:**
- *`libguestfs.org/libnbd` Go bindings.* The mature choice, with AIO and `BLOCK_STATUS`.
  Costs cgo, a C library in the runtime image, and a vanity-import dependency. Deferred to
  the point where write pipelining actually matters.
- *`pojntfx/go-nbd`.* Pure Go, but oriented toward serving; the client side is baseline-only
  and `WRITE_ZEROES` support would need patching.

We need exactly four commands — `WRITE`, `WRITE_ZEROES`, `FLUSH`, `DISC` — over
fixed-newstyle handshake with `NBD_OPT_GO`. That is roughly 250 lines and no dependencies.

**Consequence:** one request in flight at a time. Measure before optimising.

## R7 — Snapshot retention and the base handle

**Finding:** `GetMetadataDelta` takes `base_snapshot_id`, a CSI handle, which the sidecar
passes to the driver without verification. Whether the driver requires the corresponding
VolumeSnapshot object to still exist is driver-specific and explicitly called out in the KEP
as the backup application's responsibility.

**Decision:** assume it must exist. Retention keeps every snapshot referenced as a
`baseSnapshotHandle` by a live chain entry. Recorded as open question Q2 in the spec.

## R8 — Library API confirmed

`pkg/iterator` exposes a single entrypoint:

```go
func GetSnapshotMetadata(ctx context.Context, args Args) error
```

`Args` embeds `Clients` (built by `iterator.BuildClients(*rest.Config)`), and dispatches to
`GetMetadataAllocated` when neither `PrevSnapshotID` nor `PrevSnapshotName` is set, and to
`GetMetadataDelta` otherwise. **The caller passes no token** — the library resolves the
`SnapshotMetadataService` CR for the driver, mints the token itself via `TokenRequest` with
the CR's audience, and dials the CR's address with the CR's CA cert. Our only job is to
supply RBAC and an emitter:

```go
type IteratorEmitter interface {
    SnapshotMetadataIteratorRecord(recordNumber int, metadata IteratorMetadata) error
    SnapshotMetadataIteratorDone(numberRecords int) error
}

type IteratorMetadata struct {
    BlockMetadataType   api.BlockMetadataType
    VolumeCapacityBytes int64
    BlockMetadata       []*api.BlockMetadata  // {ByteOffset, SizeBytes int64}
}
```

Note the upstream `VerifierEmitter` in `pkg/iterator/emitters.go` already does device-to-device
extent copying — our `Qcow2Emitter` is the same shape with an NBD target and zero detection.

**Gotcha:** `Args.Validate()` requires `SANamespace` and `SAName` to be set together or both
empty. Leaving both empty triggers a `SelfSubjectReview` to discover the pod's own SA, which
needs an extra RBAC verb. Set them explicitly from the downward API instead.
