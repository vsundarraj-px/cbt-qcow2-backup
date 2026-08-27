# cbt-qcow2-backup

Experiment: full and incremental backup of a `volumeMode: Block` PVC using
KEP-3314 CSI changed block tracking, writing a qcow2 chain to S3 via `qemu-nbd`.

Not a KubeVirt tool. The volume is treated as an opaque block device.

## What it does

CBT tells us which byte ranges matter. We read exactly those from a block device
provisioned from the snapshot, and push them over NBD into a qcow2 that
`qemu-nbd` owns. QEMU handles cluster allocation, refcounts and zero-clusters;
we handle the manifest. Restore relinks the chain with `qemu-img rebase -u` and
flattens it with one `qemu-img convert`.

If the driver has no `SnapshotMetadataService` (no CBT), we fall back to reading
the whole device — a full backup — instead of failing. `--require-cbt` turns the
fallback off. See [`DESIGN.md`](./DESIGN.md) §4.1.

Each object is zstd-compressed before upload (`--compress zstd`, the default;
`none` to disable). The qcow2 is already sparse and zeroed; zstd compresses the
allocated data and metadata on top. Compression is applied to the finished file
as an opaque blob, **not** with qcow2-native compression — see
[`DESIGN.md`](./DESIGN.md) §5.7 for why that distinction is a correctness one.

```
VolumeSnapshot ──► temp block PVC ──► /data
                                        │  pread(extents from CBT)
                                        ▼
                              cbt-backup (Go)
                                        │  NBD_CMD_WRITE / WRITE_ZEROES
                                        ▼
                              qemu-nbd ──► NNNNN-incr.qcow2 ──► S3
```

## Read these first

| | |
|---|---|
| [`DESIGN.md`](./DESIGN.md) | Architecture, the decision table, and **§5 the correctness traps** |
| [`specs/001-cbt-qcow2-backup/`](./specs/001-cbt-qcow2-backup/) | Spec-Kit artifacts: spec, plan, research, data model, contracts, tasks |
| [`.specify/memory/constitution.md`](./.specify/memory/constitution.md) | The principles the plan is checked against |
| [`specs/001-cbt-qcow2-backup/quickstart.md`](./specs/001-cbt-qcow2-backup/quickstart.md) | Hostpath-driver walkthrough |

If you read only one thing, read DESIGN.md §5.1 — `NBD_CMD_FLAG_NO_HOLE` is the
difference between a correct backup and one that silently restores stale data
over deliberately-zeroed regions.

## Layout

```
cmd/cbt-backup/          CLI: backup | restore | inspect
internal/nbd/            minimal pure-Go NBD client (WRITE, WRITE_ZEROES, FLUSH)
internal/qemu/           qemu-img wrappers + qemu-nbd child-process supervisor
internal/emitter/        Qcow2Emitter — implements iterator.IteratorEmitter
internal/manifest/       chain manifest, invariants
internal/objstore/       backup store: S3 or an NFS/POSIX directory, put/get with SHA-256
internal/k8s/            snapshot handle + driver resolution
internal/backup/         backup orchestration
internal/restore/        chain reconstruction
deploy/                  RBAC, VolumeSnapshot + temp PVC, backup/restore Jobs, driver script
```

## Status

**Unbuilt.** The code has been reviewed but never compiled, and nothing has run
against a cluster. `go mod tidy` will move the dependency versions in `go.mod` —
they are indicative. Work `specs/001-cbt-qcow2-backup/tasks.md` in order; T029
(the zeroed-region regression test) is the gate that decides whether the central
design assumption actually holds on your qemu build.

## Requirements

- Kubernetes ≥ 1.36 with the `SnapshotMetadataService` CRD installed **before**
  the CSI driver
- A CSI driver advertising `SNAPSHOT_METADATA_SERVICE` with the
  `external-snapshot-metadata` sidecar deployed (hostpath CSI works for dev).
  Without it, backups still work but every run is a full device scan

- qemu-utils ≥ 6.2 in the runtime image
- A backup store, either:
  - an S3-compatible bucket (`--store s3`, the default), or
  - an NFS share mounted into the pod (`--store nfs --nfs-path <mount>`); see
    [`deploy/31-backup-job-nfs.yaml`](./deploy/31-backup-job-nfs.yaml)
