# Tasks: CBT-driven qcow2 incremental backup

`[P]` = no shared files with other `[P]` tasks in the same phase; safe to parallelise.

## Phase 3.1 — Setup

- **T001** Create the Go module and directory skeleton per `plan.md` §Architecture.
- **T002** Pin dependencies: `external-snapshot-metadata` (matching the sidecar deployed in
  the cluster), `external-snapshotter/client/v8`, `client-go` at the version the sidecar
  module pins, `minio-go/v7`. Run `go mod tidy` and record resolved versions.
- **T003** [P] Add `.golangci.yml`, `Makefile` (`build`, `test`, `image`, `lint`).
- **T004** [P] Dockerfile: distroless or ubi-minimal base + `qemu-img`, `qemu-nbd` from
  qemu-utils ≥ 6.2. Verify `qemu-img --version` at build time.

## Phase 3.2 — Tests first (must fail before 3.3)

- **T005** [P] `internal/nbd`: handshake unit test against a scripted fake server —
  `NBD_OPT_GO`, `NBD_INFO_EXPORT` parsing, error-reply handling.
- **T006** [P] `internal/nbd`: verify `WriteZeroes` sets `NBD_CMD_FLAG_NO_HOLE` on the wire.
  **This is the regression guard for the §5.1 trap; it must assert the flag bit explicitly.**
- **T007** [P] `internal/emitter`: table-driven validation tests — negative offset, zero size,
  extent past capacity, regressing offset, capacity change mid-stream. All must abort.
- **T008** [P] `internal/emitter`: `VARIABLE_LENGTH` and `FIXED_LENGTH` streams over identical
  data produce identical write sequences.
- **T009** [P] `internal/emitter`: an all-zero extent produces `WriteZeroes`, not `Pwrite`,
  and is never skipped.
- **T010** [P] `internal/manifest`: invariant checks from `data-model.md`, plus round-trip
  against `contracts/manifest.schema.json`.
- **T011** Integration test harness: loopback file as the "block device", real `qemu-nbd`,
  fake CBT iterator. Asserts the produced qcow2 matches a reference image.

## Phase 3.3 — Core implementation

- **T012** `internal/nbd/client.go` — `Dial`, fixed-newstyle handshake with `NBD_OPT_GO`,
  `Pwrite`, `WriteZeroes` (with `NO_HOLE`), `Flush`, `Close`, chunking to `MaxChunk`.
- **T013** `internal/qemu/qemu.go` — `Create`, `Check`, `Rebase`, `ConvertToDevice`, `Version`,
  and the `NBDServer` child-process supervisor with socket-ready polling and graceful stop.
- **T014** `internal/emitter/qcow2.go` — `Qcow2Emitter` implementing `iterator.IteratorEmitter`;
  validation, chunking, zero detection, cursor tracking, stats.
- **T015** [P] `internal/manifest/manifest.go` — types, `Head()`, `ChainTo()`, `Validate()`,
  `Append()`.
- **T016** [P] `internal/objstore/s3.go` — `GetManifest`, `PutManifest`, `PutObjectHashed`
  (streaming SHA-256), `GetObjectVerified`, `StatObject`.
- **T017** [P] `internal/k8s/snapshot.go` — resolve `VolumeSnapshot` →
  `VolumeSnapshotContent` → `snapshotHandle` + `driver`; create/wait/delete snapshot;
  create/wait/delete temp block PVC.
- **T018** `internal/backup/run.go` — orchestrate the state machine in `data-model.md`,
  including the pre-write preconditions from `contracts/cli.md`.
- **T019** `internal/restore/run.go` — plan, download+verify, `rebase -u` walk, convert.
- **T020** `cmd/cbt-backup/main.go` — `backup` / `restore` / `inspect`, flag and env binding,
  exit codes, JSON result on stdout.

## Phase 3.4 — Deployment

- **T021** [P] `deploy/00-rbac.yaml` exactly matching `contracts/rbac.md`. No extra verbs.
- **T022** [P] `deploy/30-backup-job.yaml` — `volumeDevices` mapping the temp PVC to `/data`,
  `emptyDir` scratch, downward-API env for SA name and namespace, S3 Secret ref, pod
  securityContext from `contracts/rbac.md`.
- **T023** [P] `deploy/40-restore-job.yaml`.
- **T024** `deploy/run-backup.sh` — snapshot → wait → temp PVC → Job → wait → cleanup.
  Keeps the snapshot; deletes the PVC on every exit path.

## Phase 3.5 — Validation

- **T025** Deploy the hostpath CSI driver with the CBT feature and the
  `external-snapshot-metadata` sidecar. Confirm the `SnapshotMetadataService` CR exists.
- **T026** Acceptance scenario 1 — full backup, verify sparse size and manifest.
- **T027** Acceptance scenario 2 — incremental, verify transferred bytes ≈ changed bytes.
- **T028** Acceptance scenario 3 — restore head, SHA-256 the whole device against the source.
- **T029** **Acceptance scenario 4 — zeroed-region regression.** Write a pattern, snapshot,
  `blkdiscard`/zero that region, snapshot, back up, restore, assert zeros.
  *Gate: nothing ships until this passes.*
- **T030** Acceptance scenario 6 — kill the pod at ~60%, re-run, compare images byte-for-byte.
- **T031** Measure: wall time and throughput for full and incremental; decide whether NBD
  request pipelining is needed before any optimisation work.

## Dependencies

```
T001 → T002 → {T003, T004}
T002 → T005..T011           (tests before implementation)
T005,T006 → T012
T012 → T013 → T014          (emitter needs a working NBD client and qemu supervisor)
T014,T015,T016,T017 → T018 → T020
T015,T016 → T019 → T020
T020 → {T021,T022,T023} → T024 → T025 → T026..T031
```

## Parallel batches

```
Batch A (after T002):  T003  T004
Batch B (after T002):  T005  T006  T007  T008  T009  T010
Batch C (after T013):  T015  T016  T017
Batch D (after T020):  T021  T022  T023
```
