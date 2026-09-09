---
name: cbt-nfs-backup
description: Run a CBT qcow2 backup OR restore of a Block-mode PVC in OCP 171 against the NFS share on 10.13.110.55, using the artifactory image and zstd compression. Trigger when the user asks to "run the NFS backup", "take a backup of pvc X in ns Y to NFS", "restore <backup-set> to ns Y", "repeat the NFS backup", or otherwise wants to drive deploy/run-backup-nfs.sh or deploy/41-restore-job-nfs.yaml against the ocp-171 cluster.
---

# cbt-nfs-backup

Drives one NFS-store backup run of a Block-mode PVC in the OCP 171 cluster from
the local repo checkout. All kubectl work happens on the remote build host
(`build@10.13.110.55`) so the NFS share and the artifactory image are both
locally reachable to the Job pods.

## Fixed environment (do not re-discover)

- Remote host: `build@10.13.110.55` (SSH, key-based)
- KUBECONFIG on remote: `/home/vsundarraj/configs/ocp-171`
- Repo on remote: `~/cbt-qcow2-backup` (already built; image pushed)
- Image: `pure-artifactory.dev.purestorage.com/px-docker-dev-virtual/vsundarraj/cbt-backup:dev`
- NFS server: `10.13.110.55`, export `/mnt/nfs` (the same node)
- Storage class: `px-csi-db`
- Snapshot class: `px-csi-snapclass`
- Backup script: `deploy/run-backup-nfs.sh` (already includes `--compress zstd`
  default; still pass it explicitly)

## Inputs

Ask the user only if not already given:
- `NAMESPACE` (default `aaa`)
- `PVC` — must be volumeMode=Block. In ns `aaa`, the canonical target is
  `px-pvc-block`. If the user says a slightly-off name like "pvc-block-pvc",
  confirm the intended PVC by listing `kubectl -n <ns> get pvc`.
- `BACKUP_SET` — a stable label per source PVC. Reuse across runs to build a
  CBT chain. For a fresh chain, use `<pvc>-nfs-<YYYYMMDD>`.
- `FULL` — pass `--full` for the first run of a new backup-set, or when the
  user asks for a full. Otherwise omit to let the tool take a delta.

## Site overlay (do NOT modify the repo)

Node-specific overrides live outside the git tree at `~/cbt-site/` on
`build@10.13.110.55` so that `~/cbt-qcow2-backup/` stays committable with only
template changes. The overlay adds:

- `imagePullPolicy: Always` on every Job — the ocp-171 kubelet caches `:dev`
  layers, and `IfNotPresent` will keep serving a stale binary after a fresh
  artifactory push. This once produced a "successful" run that wrote a raw
  `.qcow2` instead of `.qcow2.zst` because the cached binary predated the
  compression code path.
- Default `IMAGE`, `NFS_SERVER`, `NFS_PATH`, `SNAPSHOT_CLASS`, `STORAGE_CLASS`
  for this cluster.

Layout on the build host:
```
~/cbt-site/
├── env.sh                                  # site defaults
├── patches/imagepullpolicy-always.sed      # the only yaml override
├── render.sh                               # cp repo/deploy → rendered/deploy, apply patches
├── backup.sh                               # wrapper: render + run-backup-nfs.sh
└── restore.sh                              # wrapper: render + envsubst + kubectl apply
```

Every invocation regenerates `~/cbt-site/rendered/deploy/` — the repo checkout
is never touched. `deploy/41-restore-job-nfs.yaml` and `deploy/run-backup-nfs.sh`
are `.gitignore`'d in the repo, so they live on disk untracked; render.sh
copies them in the same way as the tracked yamls.

**Use the wrappers, not `~/cbt-qcow2-backup/deploy/run-backup-nfs.sh` directly.**
Direct invocation would run the un-patched yaml and hit the stale-image trap.

## Steps (backup)

1. Verify SSH and the PVC:
   ```bash
   ssh build@10.13.110.55 "export KUBECONFIG=/home/vsundarraj/configs/ocp-171 && \
     kubectl -n <NS> get pvc <PVC> -o jsonpath='mode={.spec.volumeMode} size={.status.capacity.storage}'"
   ```
   Bail if `volumeMode` is not `Block`.

2. Run the site wrapper — it sources `env.sh`, re-renders the patched deploy
   dir, and forwards remaining flags to `run-backup-nfs.sh`. Timeout the Bash
   tool call to at least 10 minutes:
   ```bash
   ssh build@10.13.110.55 "~/cbt-site/backup.sh \
     --namespace <NS> \
     --pvc <PVC> \
     --backup-set <BACKUP_SET> \
     --compress zstd \
     [--full]"
   ```

   `--image`, `--nfs-server`, `--nfs-path` are already injected by the wrapper
   from `env.sh`. Override any of them with `IMAGE=... ~/cbt-site/backup.sh ...`.

   **Portworx caveat**: the `pxd.portworx.com` driver has no
   SnapshotMetadataService, so a delta on top of an existing backup-set fails
   with `"CSI driver does not support changed block tracking"`. Every run needs
   a fresh `--backup-set` and `--full`, OR the source PVC must be on a driver
   that ships CBT.

4. Verify artifacts landed on the share (path is read-restricted; needs sudo):
   ```bash
   ssh build@10.13.110.55 "sudo ls -la /mnt/nfs/cbt-backups/<BACKUP_SET>/"
   ```
   Expect `manifest.json` plus `NNNNN-full.qcow2.zst` (or `NNNNN-delta.qcow2.zst`).
   If the extension is `.qcow2` without `.zst`, compression did NOT run — see
   step 5.

5. Confirm compression was applied. Two independent checks:
   - The upload log line prints `compressed codec=zstd imageBytes=... objectBytes=... ratio=...%`
   - The manifest entry has `"compressionType": "zstd"` and the object key ends in `.zst`
   - The object's first four bytes are `28 B5 2F FD` (zstd magic):
     ```bash
     ssh build@10.13.110.55 "sudo head -c 4 /mnt/nfs/cbt-backups/<BACKUP_SET>/00000-full.qcow2.zst | xxd"
     ```
   If any check fails, the pod is running a stale image — compare the pod's
   `containerStatuses[].imageID` (`kubectl -n <NS> get pod -o json`) against the
   artifactory digest (`sudo docker inspect <image> --format '{{.RepoDigests}}'`).
   Different digests → the pull-policy fix in the pre-flight was not applied.

## Notes

- The Portworx CSI driver has no SnapshotMetadataService, so every run does a
  full device scan. `bytesWritten` will still be small for a mostly-empty
  volume — zero extents are dropped, not written.
- The snapshot is retained by design as the next CBT base. The temp PVC is
  torn down on every exit path by the script's trap.
- If the run fails: script leaves the snapshot in place. Grab logs with
  `kubectl -n <NS> logs job/cbt-backup-<snapshot-name>` before rerunning.
- Do **not** hardcode `--full` after the first run — chains are the whole
  point of CBT.
- The 30/31 yaml files already set `CBT_COMPRESS=zstd`; `--compress` on the
  script is the surface for changing it at run time.

## Restore

Restore into a **fresh Block-mode PVC** (same size or larger). The target is
overwritten in place — never point this at a live PVC you care about.

1. Ensure RBAC + SA exist in the destination namespace (already present in
   `default` and `aaa`). If a new ns, apply `deploy/00-rbac.yaml` after
   substituting `namespace:`.

2. Provision the target PVC:
   ```bash
   ssh build@10.13.110.55 "export KUBECONFIG=/home/vsundarraj/configs/ocp-171 && \
     cat <<'YAML' | kubectl apply -f -
   apiVersion: v1
   kind: PersistentVolumeClaim
   metadata:
     name: <TARGET_PVC>
     namespace: <NS>
   spec:
     storageClassName: px-csi-db
     volumeMode: Block
     accessModes: [ReadWriteOnce]
     resources:
       requests:
         storage: 5Gi
   YAML"
   ```

3. Fire the site restore wrapper. It renders the patched yaml, envsubsts,
   applies, polls, and tails logs. `--index -1` = chain head:
   ```bash
   ssh build@10.13.110.55 "~/cbt-site/restore.sh \
     --namespace <NS> \
     --target-pvc <TARGET_PVC> \
     --backup-set <BACKUP_SET> \
     --index -1"
   ```
   Expect a `decompressed ... codec=zstd` line for every `.zst` object and a
   final `writing to device device=/data zeroTarget=true` before the JSON
   result. `chainLength` should match the number of manifest entries.

## Reference successful run (2026-08-28)

```
--pvc px-pvc-block --backup-set px-pvc-block-nfs-20260828-v2 --full
→ /mnt/nfs/cbt-backups/px-pvc-block-nfs-20260828-v2/00000-full.qcow2.zst
  imageBytes=51249152  objectBytes=27153  ratio=0.1%
  sha256=2e942ce4a8cb5119150209489228fbb772e041f85e2c6c8d181352ad10232546
```

The initial run of the day (`px-pvc-block-nfs-20260828`, no `-v2`) produced a
raw `00000-full.qcow2` at 51249152 bytes — the pre-flight pull-policy fix
above was added specifically to prevent that failure mode from recurring.

Restore from that backup back into `default/restored-px-pvc-block`:
```
BACKUP_SET=px-pvc-block-nfs-20260828-v2 INDEX=-1 chainLength=1
  bytesDownloaded=27153 durationSeconds=10.05
  → PVC restored-px-pvc-block Bound, volumeMode=Block, 5Gi
```
