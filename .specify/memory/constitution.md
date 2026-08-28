# Constitution — cbt-qcow2-backup

Version 1.1.0 · Ratified 2026-08-26 · Amended 2026-08-28 (principle II, for specs/002-cas-dedup)

These principles are checked at the Constitution Check gate in `plan.md`. A plan that
violates one must either be changed or record an explicit, justified exception in the
Complexity Tracking table.

## I. A restore that silently succeeds with wrong data is the only unacceptable bug

Every design choice is evaluated first against "can this produce a restore that completes
without error and returns incorrect bytes?" Loud failure is always preferred to quiet
divergence. Specifically: zeroed regions must restore as zeros, never as stale parent data;
an extent we could not read must abort the backup, never be skipped.

## II. Do not reimplement the image format

On the **qcow2** path, cluster allocation, refcount tables, zero-clusters and backing-chain
resolution are delegated to QEMU without exception. This project speaks NBD and manages a
manifest. Any proposal to write qcow2 structures directly is rejected.

**Amendment (v1.1.0, for the CAS dedup path — specs/002-cas-dedup).** The content-addressed
dedup format deliberately implements its own sparse map (`DATA`/`ZERO`/`HOLE`) and chain
resolution in its recipe, because a content-addressed dedup store has no QEMU equivalent to
delegate to. This is a scoped exception, not a repeal: the qcow2 path remains bound by the
rule above and stays the default. In exchange, the CAS path must (a) carry the principle I
correctness invariants explicitly in the recipe — a changed-to-zero region is recorded
`ZERO` and overrides the parent, never dropped to `HOLE` — and (b) pass the zeroed-region and
restore-compare regression gates before shipping. It must still not reimplement the *qcow2*
on-disk format; it may only define its own.

## III. CBT metadata is untrusted input

Every `BlockMetadata` tuple is validated against the response's `volume_capacity_bytes` and
against the monotonicity guarantee before it reaches a syscall. `FIXED_LENGTH` and
`VARIABLE_LENGTH` are handled by the same code path. No assumption of constant extent size,
cluster alignment, or extent count.

## IV. Operations are idempotent and resumable

Re-running an interrupted backup writes the same bytes to the same offsets and converges to
the same image. State needed to resume lives in object storage, not in pod memory.
Backup objects are immutable once uploaded; only `manifest.json` is mutated.

## V. Least privilege, no privileged pods

The backup pod is unprivileged, drops all capabilities, and holds only the RBAC verbs
enumerated in `contracts/rbac.md`. Access to the SnapshotMetadataService is via a
short-lived audience-scoped token minted per run, never a static credential.

## VI. Every backup is verifiable without a restore

Each object carries a SHA-256 recorded in the manifest, passes `qemu-img check` before
upload, and records the extent count and byte totals it claims to contain. A verification
job can validate a chain without touching a production volume.

## VII. Test against the hostpath CSI driver first

The sample hostpath driver implements the CBT feature. No change lands without exercising
it there — full, incremental, zeroed-region, and restore-and-compare — before being pointed
at a real storage backend.
