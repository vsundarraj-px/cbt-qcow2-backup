#!/usr/bin/env bash
#
# Drives one backup run: snapshot -> temp block PVC -> Job -> cleanup.
#
# This is deliberately a shell script and not a controller. Provisioning the
# temp PVC has to happen before the pod is scheduled, so it cannot live inside
# the backup container. A real product replaces this with a CR and a reconciler;
# for an experiment, kubectl is clearer than a half-built operator.
#
# The snapshot is KEPT on purpose -- it is the CBT base for the next run.
# The temp PVC is deleted on every exit path.

set -euo pipefail

NAMESPACE="${NAMESPACE:-default}"
SOURCE_PVC=""
BACKUP_SET=""
FULL=""
SNAPSHOT_CLASS="${SNAPSHOT_CLASS:-csi-hostpath-snapclass}"
STORAGE_CLASS="${STORAGE_CLASS:-csi-hostpath-sc}"
IMAGE="${IMAGE:-ghcr.io/you/cbt-backup:dev}"
S3_ENDPOINT="${S3_ENDPOINT:-minio.default.svc:9000}"
S3_BUCKET="${S3_BUCKET:-backups}"
S3_INSECURE="${S3_INSECURE:-true}"
COMPRESS="${COMPRESS:-zstd}"
TIMEOUT="${TIMEOUT:-30m}"

while [[ $# -gt 0 ]]; do
  case "$1" in
    --pvc)        SOURCE_PVC="$2"; shift 2 ;;
    --backup-set) BACKUP_SET="$2"; shift 2 ;;
    --namespace)  NAMESPACE="$2";  shift 2 ;;
    --image)      IMAGE="$2";      shift 2 ;;
    --compress)   COMPRESS="$2";   shift 2 ;;
    --full)       FULL="--full";   shift ;;
    *) echo "unknown flag: $1" >&2; exit 2 ;;
  esac
done

[[ -n "$SOURCE_PVC"  ]] || { echo "--pvc is required" >&2; exit 2; }
[[ -n "$BACKUP_SET"  ]] || { echo "--backup-set is required" >&2; exit 2; }

# Rejected here rather than in the pod: a typo would otherwise cost a snapshot, a
# temp PVC and a Job before the binary rejects it on startup. An empty value is
# safe either way -- the binary falls back to zstd -- but it is not a valid flag.
[[ "$COMPRESS" == "zstd" || "$COMPRESS" == "none" ]] || {
  echo "--compress must be zstd or none, got '$COMPRESS'" >&2; exit 2; }

STAMP="$(date -u +%Y%m%d-%H%M%S)"
SNAPSHOT_NAME="cbt-${BACKUP_SET}-${STAMP}"
TEMP_PVC="cbt-temp-${BACKUP_SET}-${STAMP}"

# Size the temp PVC from the source PVC so the device matches
# volume_capacity_bytes exactly. A mismatch aborts the run in the emitter.
VOLUME_SIZE="$(kubectl -n "$NAMESPACE" get pvc "$SOURCE_PVC" \
  -o jsonpath='{.status.capacity.storage}')"
[[ -n "$VOLUME_SIZE" ]] || { echo "could not read capacity of pvc/$SOURCE_PVC" >&2; exit 1; }

SOURCE_MODE="$(kubectl -n "$NAMESPACE" get pvc "$SOURCE_PVC" -o jsonpath='{.spec.volumeMode}')"
[[ "$SOURCE_MODE" == "Block" ]] || {
  echo "pvc/$SOURCE_PVC is volumeMode=$SOURCE_MODE; this tool only handles Block" >&2
  exit 2
}

cleanup() {
  local rc=$?
  echo "--- cleaning up temp PVC $TEMP_PVC (snapshot $SNAPSHOT_NAME is retained as the next CBT base)"
  kubectl -n "$NAMESPACE" delete pvc "$TEMP_PVC" --ignore-not-found --wait=false || true
  exit $rc
}
trap cleanup EXIT

export NAMESPACE SNAPSHOT_NAME SOURCE_PVC SNAPSHOT_CLASS TEMP_PVC \
       STORAGE_CLASS VOLUME_SIZE BACKUP_SET IMAGE S3_ENDPOINT S3_BUCKET S3_INSECURE \
       COMPRESS

DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

echo "--- creating snapshot $SNAPSHOT_NAME and temp PVC $TEMP_PVC ($VOLUME_SIZE)"
envsubst < "$DIR/10-snapshot-and-temp-pvc.yaml" | kubectl apply -f -

echo "--- waiting for snapshot to be ready"
kubectl -n "$NAMESPACE" wait --for=jsonpath='{.status.readyToUse}'=true \
  "volumesnapshot/$SNAPSHOT_NAME" --timeout="$TIMEOUT"

# Most CSI drivers use WaitForFirstConsumer, so the PVC stays Pending until the
# Job pod is scheduled. Do not wait for Bound here -- it would deadlock.

echo "--- launching backup job (compression: $COMPRESS)"
JOB_YAML="$(envsubst < "$DIR/30-backup-job.yaml")"
if [[ -n "$FULL" ]]; then
  JOB_YAML="$(printf '%s\n' "$JOB_YAML" | sed "s|- --backup-set=|- $FULL\n            - --backup-set=|")"
fi
printf '%s\n' "$JOB_YAML" | kubectl apply -f -

JOB="cbt-backup-${SNAPSHOT_NAME}"
kubectl -n "$NAMESPACE" wait --for=condition=complete --timeout="$TIMEOUT" "job/$JOB" &
COMPLETE_PID=$!
kubectl -n "$NAMESPACE" wait --for=condition=failed --timeout="$TIMEOUT" "job/$JOB" &
FAILED_PID=$!
wait -n $COMPLETE_PID $FAILED_PID
kill $COMPLETE_PID $FAILED_PID 2>/dev/null || true

kubectl -n "$NAMESPACE" logs "job/$JOB" --tail=-1

if [[ "$(kubectl -n "$NAMESPACE" get job "$JOB" -o jsonpath='{.status.succeeded}')" != "1" ]]; then
  echo "--- backup FAILED; snapshot $SNAPSHOT_NAME left in place for investigation" >&2
  exit 1
fi

echo "--- backup complete"
