# Quickstart

Target: a kind or minikube cluster with the hostpath CSI driver's CBT build. Everything here
also works against a real driver that advertises `SNAPSHOT_METADATA_SERVICE`.

## 0. Prerequisites

```bash
# The CRD must exist BEFORE the CSI driver is installed.
kubectl get crd snapshotmetadataservices.cbt.storage.k8s.io

# After installing the driver + external-snapshot-metadata sidecar:
kubectl get snapshotmetadataservices
# NAME                    AGE
# hostpath.csi.k8s.io     2m
```

No CR for your driver means no CBT. `cbt-backup` exits 3 rather than silently falling back
to a full read.

## 1. Build

```bash
make image IMAGE=ghcr.io/you/cbt-backup:dev
kind load docker-image ghcr.io/you/cbt-backup:dev
```

## 2. Credentials and RBAC

```bash
kubectl create secret generic s3-creds \
  --from-literal=S3_ACCESS_KEY=minioadmin \
  --from-literal=S3_SECRET_KEY=minioadmin

kubectl apply -f deploy/00-rbac.yaml
```

## 3. A source volume with known contents

```bash
kubectl apply -f deploy/05-source-pvc.yaml       # 1Gi, volumeMode: Block

# write a recognisable pattern and record its hash
kubectl apply -f deploy/06-writer-pod.yaml
kubectl exec writer -- sh -c \
  'dd if=/dev/urandom of=/dev/xvda bs=1M count=64 conv=fsync && \
   dd if=/dev/xvda bs=1M count=1024 | sha256sum'
```

## 4. Full backup

```bash
./deploy/run-backup.sh --pvc source-block --backup-set demo --full
```

Under the hood: `VolumeSnapshot snap-0` → temp block PVC from it → backup Job with that PVC
at `/data` → `000-full.qcow2` + `manifest.json` in the bucket.

```bash
./deploy/inspect.sh demo
```

## 5. Change something, then an incremental

```bash
kubectl exec writer -- dd if=/dev/urandom of=/dev/xvda bs=1M count=8 seek=100 conv=fsync
./deploy/run-backup.sh --pvc source-block --backup-set demo
```

Expect `bytesFromCBT` in the low tens of MiB, not 1 GiB. If it reports the whole volume, the
driver returned every block as changed — check the driver's CBT implementation before
blaming this tool.

## 6. The test that actually matters

Zero a region that had data, then verify it restores as zeros:

```bash
kubectl exec writer -- dd if=/dev/zero of=/dev/xvda bs=1M count=8 seek=0 conv=fsync
./deploy/run-backup.sh --pvc source-block --backup-set demo

kubectl apply -f deploy/07-restore-pvc.yaml
./deploy/run-restore.sh --backup-set demo --pvc restore-target

kubectl exec restore-check -- sh -c \
  'dd if=/dev/xvda bs=1M count=8 | tr -d "\0" | wc -c'
# must print 0
```

A non-zero result means `NBD_CMD_FLAG_NO_HOLE` is not taking effect — see `research.md` R3.
Re-run with `--literal-zeroes` to confirm the diagnosis, then investigate the qemu version.

## 7. Full restore verification

```bash
./deploy/run-restore.sh --backup-set demo --pvc restore-target
kubectl exec restore-check -- sh -c 'dd if=/dev/xvda bs=1M count=1024 | sha256sum'
# must match the hash recorded in step 3 (as of the latest snapshot)
```

## Troubleshooting

| Symptom | Likely cause |
|---|---|
| exit 3, "driver does not support CBT" | no `SnapshotMetadataService` CR for `spec.driver` |
| gRPC `Unauthenticated` | SA lacks `create` on `serviceaccounts/token`, or the audience in the CR changed |
| gRPC `PermissionDenied` | sidecar's `SubjectAccessReview` failed — SA lacks `get` on the VolumeSnapshot |
| `qemu-nbd` exits immediately | scratch `emptyDir` full, or the image path is on a read-only filesystem |
| "device size does not match volume capacity" | temp PVC provisioned at a different size than the snapshot |
| Incremental transfers the whole volume | driver reports all blocks changed; not a bug here |
| `Permission denied` opening `/data` | pod not running as UID 0; `fsGroup` does not apply to block volumes |
