# Implementation Plan: CBT-driven qcow2 incremental backup

**Branch:** `001-cbt-qcow2-backup` · **Spec:** [spec.md](./spec.md)

## Summary

A Go CLI (`cbt-backup`) run as a Kubernetes Job. It reads changed-block metadata from the
`external-snapshot-metadata` sidecar via `pkg/iterator`, reads the corresponding byte ranges
from a block device at `/data` (a temp PVC provisioned from the VolumeSnapshot), and writes
them over a unix-socket NBD connection into a qcow2 image served by a `qemu-nbd` child
process. The image is checked, hashed, and uploaded to S3 alongside a manifest that records
chain parentage. Restore downloads the chain, relinks it with `qemu-img rebase -u`, and
converts it onto a target block device.

## Technical Context

| | |
|---|---|
| Language | Go 1.24+ |
| Key deps | `kubernetes-csi/external-snapshot-metadata/pkg/iterator`, `external-snapshotter/client/v8`, `k8s.io/client-go`, `minio/minio-go/v7` |
| External binaries | `qemu-img`, `qemu-nbd` (qemu-utils ≥ 6.2) |
| Storage | S3-compatible object storage |
| Target platform | Linux/amd64 container, Kubernetes ≥ 1.36 (matches external-snapshot-metadata v1.0.0) |
| Project type | Single binary, multi-command |
| Performance goal | Incremental transfer ≈ CBT-reported changed bytes; ≥ 200 MB/s to local scratch |
| Constraints | Unprivileged pod; no cgo; scratch space ≥ largest single delta |

## Constitution Check

| Principle | Status | Note |
|---|---|---|
| I. Silent wrong restore is the only unacceptable bug | PASS | FR-006/007/013 plus acceptance scenario 4 |
| II. Do not reimplement the image format | PASS | all qcow2 mutation via qemu-nbd / qemu-img |
| III. CBT metadata is untrusted | PASS | FR-007/008, validation in the emitter before any syscall |
| IV. Idempotent and resumable | PARTIAL | cursor tracked (FR-017); persistence deferred — see Complexity Tracking |
| V. Least privilege | PASS | NFR-001/002, `contracts/rbac.md` |
| VI. Verifiable without restore | PASS | FR-009/010/016 |
| VII. Hostpath driver first | PASS | quickstart targets hostpath CSI |

### Complexity Tracking

| Deviation | Why | Simpler alternative rejected because |
|---|---|---|
| Resume cursor not persisted in v1 | Keeps the first experiment to one moving part | Persisting it requires a checkpoint-object lifecycle and GC that would double the S3 surface before we know the failure rate |
| `manifest.json` RMW without locking | Single-writer assumption per backup set | Conditional PUT support varies across S3 implementations; deferring until we test against the actual bucket |

## Architecture

```
cmd/cbt-backup            CLI: backup | restore | inspect
internal/backup           run orchestration, full-vs-incremental decision
internal/restore          chain download, rebase, convert
internal/emitter          Qcow2Emitter — implements iterator.IteratorEmitter
internal/nbd              minimal NBD client (fixed-newstyle, WRITE/WRITE_ZEROES/FLUSH)
internal/qemu             qemu-img wrappers + qemu-nbd child-process supervisor
internal/manifest         chain manifest types, load/save
internal/objstore         S3 put/get with streaming SHA-256
internal/k8s              snapshot handle + driver resolution
```

Dependency direction is strictly downward; `internal/emitter` depends on `internal/nbd` and
nothing else in the tree.

## Phases

**Phase 0 — Research** → [research.md](./research.md). Resolve NBD client choice, chain
linkage strategy, zero-write semantics, staging vs streaming.

**Phase 1 — Design** → [data-model.md](./data-model.md), [contracts/](./contracts/),
[quickstart.md](./quickstart.md).

**Phase 2 — Tasks** → [tasks.md](./tasks.md).

**Phase 3 — Implement.** Bottom-up: `nbd` → `qemu` → `emitter` → `manifest`/`objstore` →
`backup`/`restore` → CLI → deploy.

**Phase 4 — Validate.** Hostpath CSI driver, all six acceptance scenarios, with scenario 4
(zeroed region) as the gate.

## Risks

| Risk | Impact | Mitigation |
|---|---|---|
| `NO_HOLE` semantics differ across qemu versions | Silent wrong restore | Pin qemu ≥ 6.2 in the image; scenario 4 is a required test; `--literal-zeroes` escape hatch that writes actual zero buffers |
| Target CSI driver lacks CBT | Feature unusable | Detect the CR up front and fail with a clear message; hostpath for development |
| Single in-flight NBD request is slow | Long backup windows | Measure first; upgrade path is a request window or libnbd AIO |
| Scratch `emptyDir` exhaustion | Job fails late | Size from CBT-reported changed bytes before creating the image; support a scratch PVC |
