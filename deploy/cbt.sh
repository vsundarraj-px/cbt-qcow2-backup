#!/usr/bin/env bash
#
# cbt.sh — one driver for CBT backup + restore across any cluster.
#
# Two verbs (backup, restore), two formats (qcow2, cas), two stores (nfs, s3).
# Reads the deploy/*.yaml templates from the directory it lives in; edit the
# templates if you need cluster-invariant behaviour changes. Anything cluster-
# specific (kubeconfig, image tag, NFS server, S3 endpoint, storage classes)
# comes in via flags, not by editing the yaml.

set -euo pipefail

DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

# ---------------------------------------------------------------------------
# Usage
# ---------------------------------------------------------------------------
usage() {
  cat <<EOF
Usage:
  cbt.sh backup   [flags]
  cbt.sh restore  [flags]

Common flags:
  --namespace <ns>             REQUIRED
  --image <ref>                REQUIRED (cbt-backup image)
  --store nfs|s3               REQUIRED (backup store backend)
  --format qcow2|cas           default qcow2
  --kubeconfig <path>          override \$KUBECONFIG for this run
  --compress zstd|none         default zstd
  --pull always|ifnotpresent   default always (safe on :dev/:latest tags)
  --timeout <duration>         default 30m
  --skip-scc                   skip OpenShift SCC binding (auto-skipped on vanilla k8s)
  --strip-seccomp auto|yes|no  drop seccompProfile from the Job podspec.
                               Some OpenShift SCC chains synthesise seccomp
                               annotations from that field and then reject
                               the resulting pod. Default auto = on-OpenShift.

Backup flags:
  --pvc <name>                 REQUIRED source PVC (must be volumeMode=Block)
  --backup-set <id>            REQUIRED chain identifier
  --snapshot-class <name>      REQUIRED VolumeSnapshotClass for the source
  --storage-class <name>       REQUIRED StorageClass for the temp PVC
  --full                       start / force a new chain
  --dedup-chunk-size <bytes>   cas only, default 262144 (256 KiB)
  --pack-size <bytes>          cas only, default 268435456 (256 MiB)
  --bloom true|false           cas only, default true

Restore flags:
  --target-pvc <name>          REQUIRED destination PVC (Block mode)
  --backup-set <id>            REQUIRED chain identifier
  --index <n>                  default -1 (chain head); use N for point-in-time
  --target-storage-class <sc>  StorageClass used when cbt.sh has to create the
                               target PVC. Falls back to --storage-class, then
                               to the cluster's default StorageClass.
  --target-size <size>         size of a created target PVC (e.g. 100Gi). Default
                               is the source volume's capacity, read out of the
                               backup set's manifest by an in-cluster inspect Job.
  --target-access-mode <mode>  default ReadWriteOnce
  --no-create-pvc              fail if the target PVC does not exist instead of
                               creating it

NFS store flags (--store nfs):
  --nfs-server <host|ip>       REQUIRED
  --nfs-path <path>            REQUIRED (server export path)
  --nfs-prefix <str>           default cbt-backups (dir under the export)

S3 store flags (--store s3):
  --s3-endpoint <host:port>    REQUIRED
  --s3-bucket <name>           REQUIRED
  --s3-access-key <key>        REQUIRED
  --s3-secret-key <key>        REQUIRED
  --s3-prefix <str>            default cbt-backups
  --s3-insecure true|false     default false

Examples:
  cbt.sh backup --namespace app --pvc data --backup-set data-daily \\
    --image reg.example/cbt:1.0 --format cas --full \\
    --snapshot-class csi-snapclass --storage-class fast-block \\
    --store nfs --nfs-server 10.0.0.1 --nfs-path /export

  cbt.sh restore --namespace app-restore --target-pvc data-recovered \\
    --backup-set data-daily --index -1 --image reg.example/cbt:1.0 \\
    --store nfs --nfs-server 10.0.0.1 --nfs-path /export
EOF
}

die() { echo "cbt: $*" >&2; exit 2; }

# ---------------------------------------------------------------------------
# Flag parsing
# ---------------------------------------------------------------------------
[[ $# -ge 1 ]] || { usage; exit 2; }
case "$1" in
  -h|--help) usage; exit 0 ;;
  backup|restore) VERB="$1"; shift ;;
  *) die "verb must be backup or restore (got $1)" ;;
esac

NAMESPACE=""
IMAGE=""
STORE=""
FORMAT="qcow2"
KUBECONFIG_ARG=""
COMPRESS="zstd"
PULL="always"
TIMEOUT="30m"
SKIP_SCC=0
STRIP_SECCOMP="auto"

PVC=""
BACKUP_SET=""
SNAPSHOT_CLASS=""
STORAGE_CLASS=""
FULL=""
DEDUP_CHUNK_SIZE="262144"
PACK_SIZE="268435456"
BLOOM="true"

TARGET_PVC=""
INDEX="-1"
TARGET_STORAGE_CLASS=""
TARGET_SIZE=""
TARGET_ACCESS_MODE="ReadWriteOnce"
CREATE_PVC=1

NFS_SERVER=""
NFS_PATH=""
NFS_PREFIX="cbt-backups"

S3_ENDPOINT=""
S3_BUCKET=""
S3_ACCESS_KEY=""
S3_SECRET_KEY=""
S3_PREFIX="cbt-backups"
S3_INSECURE="false"

while [[ $# -gt 0 ]]; do
  case "$1" in
    --namespace)         NAMESPACE="$2"; shift 2 ;;
    --image)             IMAGE="$2"; shift 2 ;;
    --store)             STORE="$2"; shift 2 ;;
    --format)            FORMAT="$2"; shift 2 ;;
    --kubeconfig)        KUBECONFIG_ARG="$2"; shift 2 ;;
    --compress)          COMPRESS="$2"; shift 2 ;;
    --pull)              PULL="$2"; shift 2 ;;
    --timeout)           TIMEOUT="$2"; shift 2 ;;
    --skip-scc)          SKIP_SCC=1; shift ;;
    --strip-seccomp)     STRIP_SECCOMP="$2"; shift 2 ;;

    --pvc)               PVC="$2"; shift 2 ;;
    --backup-set)        BACKUP_SET="$2"; shift 2 ;;
    --snapshot-class)    SNAPSHOT_CLASS="$2"; shift 2 ;;
    --storage-class)     STORAGE_CLASS="$2"; shift 2 ;;
    --full)              FULL="--full"; shift ;;
    --dedup-chunk-size)  DEDUP_CHUNK_SIZE="$2"; shift 2 ;;
    --pack-size)         PACK_SIZE="$2"; shift 2 ;;
    --bloom)             BLOOM="$2"; shift 2 ;;

    --target-pvc)        TARGET_PVC="$2"; shift 2 ;;
    --index)             INDEX="$2"; shift 2 ;;
    --target-storage-class) TARGET_STORAGE_CLASS="$2"; shift 2 ;;
    --target-size)       TARGET_SIZE="$2"; shift 2 ;;
    --target-access-mode) TARGET_ACCESS_MODE="$2"; shift 2 ;;
    --no-create-pvc)     CREATE_PVC=0; shift ;;

    --nfs-server)        NFS_SERVER="$2"; shift 2 ;;
    --nfs-path)          NFS_PATH="$2"; shift 2 ;;
    --nfs-prefix)        NFS_PREFIX="$2"; shift 2 ;;

    --s3-endpoint)       S3_ENDPOINT="$2"; shift 2 ;;
    --s3-bucket)         S3_BUCKET="$2"; shift 2 ;;
    --s3-access-key)     S3_ACCESS_KEY="$2"; shift 2 ;;
    --s3-secret-key)     S3_SECRET_KEY="$2"; shift 2 ;;
    --s3-prefix)         S3_PREFIX="$2"; shift 2 ;;
    --s3-insecure)       S3_INSECURE="$2"; shift 2 ;;

    -h|--help)           usage; exit 0 ;;
    *) die "unknown flag: $1 (see --help)" ;;
  esac
done

# ---------------------------------------------------------------------------
# Validation
# ---------------------------------------------------------------------------
[[ -n "$NAMESPACE" ]] || die "--namespace required"
[[ -n "$IMAGE" ]] || die "--image required"
[[ -n "$STORE" ]] || die "--store nfs|s3 required"
case "$STORE"  in nfs|s3) ;; *) die "--store must be nfs or s3" ;; esac
case "$FORMAT" in qcow2|cas) ;; *) die "--format must be qcow2 or cas" ;; esac
case "$COMPRESS" in zstd|none) ;; *) die "--compress must be zstd or none" ;; esac
case "$PULL"   in always|ifnotpresent) ;; *) die "--pull must be always or ifnotpresent" ;; esac
case "$TARGET_ACCESS_MODE" in
  ReadWriteOnce|ReadWriteOncePod|ReadWriteMany|ReadOnlyMany) ;;
  *) die "--target-access-mode must be ReadWriteOnce, ReadWriteOncePod, ReadWriteMany or ReadOnlyMany" ;;
esac

if [[ "$STORE" == "nfs" ]]; then
  [[ -n "$NFS_SERVER" && -n "$NFS_PATH" ]] || die "nfs store needs --nfs-server + --nfs-path"
elif [[ "$STORE" == "s3" ]]; then
  [[ -n "$S3_ENDPOINT" && -n "$S3_BUCKET" && -n "$S3_ACCESS_KEY" && -n "$S3_SECRET_KEY" ]] \
    || die "s3 store needs --s3-endpoint + --s3-bucket + --s3-access-key + --s3-secret-key"
fi

# ---------------------------------------------------------------------------
# kubectl helper
# ---------------------------------------------------------------------------
KUBECTL=(kubectl)
[[ -n "$KUBECONFIG_ARG" ]] && KUBECTL+=(--kubeconfig="$KUBECONFIG_ARG")

WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

# ---------------------------------------------------------------------------
# YAML mutation
# ---------------------------------------------------------------------------
# Read templates from deploy/. Fail early if any are missing.
require_template() {
  local f="$DIR/$1"
  [[ -f "$f" ]] || die "template not found: $f"
  cat "$f"
}

is_openshift() {
  # Capture-then-match instead of pipe-into-grep: under `set -o pipefail`,
  # `grep -q` exits on first hit and closes the pipe, kubectl gets SIGPIPE
  # (exit 141), the pipeline fails, and the caller thinks we're on vanilla k8s.
  local out
  out=$("${KUBECTL[@]}" api-resources 2>/dev/null) || return 1
  [[ "$out" == *securitycontextconstraints* ]]
}

# The patches every Job we submit needs, regardless of verb:
#   1. pull policy (default Always for :dev tag hygiene)
#   2. seccomp strip (auto on OpenShift; some SCC chains reject the pod)
patch_pod() {
  local yaml="$1"
  # 1. pull policy
  if [[ "$PULL" == "always" ]]; then
    yaml="${yaml//imagePullPolicy: IfNotPresent/imagePullPolicy: Always}"
  fi
  # 2. seccomp strip
  local strip="$STRIP_SECCOMP"
  if [[ "$strip" == "auto" ]]; then
    if is_openshift; then strip=yes; else strip=no; fi
  fi
  if [[ "$strip" == "yes" ]]; then
    # Drop the whole seccompProfile: block by indentation, not by line count:
    # everything indented deeper than the key belongs to it. Counting lines
    # instead would silently eat the next key whenever the block is not
    # followed by the blank line the templates happen to have.
    yaml=$(printf '%s\n' "$yaml" | awk '
      /^[[:space:]]*seccompProfile:[[:space:]]*$/ {
        match($0, /^[[:space:]]*/); ind = RLENGTH; skipping = 1; next
      }
      skipping {
        if ($0 ~ /^[[:space:]]*$/) next
        match($0, /^[[:space:]]*/)
        if (RLENGTH > ind) next
        skipping = 0
      }
      { print }
    ')
  fi
  printf '%s\n' "$yaml"
}

# patch_pod plus the backup-only patch: CBT_FORMAT + dedup env (--format=cas).
patch_job() {
  local yaml
  yaml=$(patch_pod "$1")
  # cas env — append after CBT_COMPRESS block. If the template has no
  # CBT_COMPRESS env (older template revisions), we still emit the vars via
  # a fallback that appends to the env: block found right after POD_NAMESPACE.
  if [[ "$FORMAT" == "cas" ]]; then
    local cas_env
    cas_env=$(cat <<EOF
            - name: CBT_FORMAT
              value: cas
            - name: CBT_DEDUP_CHUNK_SIZE
              value: "${DEDUP_CHUNK_SIZE}"
            - name: CBT_PACK_SIZE
              value: "${PACK_SIZE}"
            - name: CBT_BLOOM
              value: "${BLOOM}"
EOF
)
    if echo "$yaml" | grep -q 'name: CBT_COMPRESS'; then
      # sed 'a' after the value line of CBT_COMPRESS
      yaml=$(printf '%s\n' "$yaml" | awk -v env="$cas_env" '
        /name: CBT_COMPRESS/ { print; getline; print; print env; next }
        { print }
      ')
    else
      # fall back: after POD_NAMESPACE block
      yaml=$(printf '%s\n' "$yaml" | awk -v env="$cas_env" '
        /name: POD_NAMESPACE/ { p=1; print; next }
        p==1 && /valueFrom:/ { print; getline; print; getline; print; print env; p=0; next }
        { print }
      ')
    fi
  fi
  printf '%s\n' "$yaml"
}

# ---------------------------------------------------------------------------
# RBAC
# ---------------------------------------------------------------------------
# Per-namespace ClusterRoleBinding suffix keeps multiple namespaces coexisting
# on the same cluster — the shipped 00-rbac.yaml uses a single CRB name which
# would clobber prior namespaces' subjects on re-apply.
ensure_rbac() {
  local ns="$1"
  # Ensure the namespace exists (idempotent) before applying ns-scoped objects.
  "${KUBECTL[@]}" create namespace "$ns" --dry-run=client -o yaml | "${KUBECTL[@]}" apply -f - >/dev/null
  local rbac
  rbac=$(require_template 00-rbac.yaml)
  rbac="${rbac//namespace: default/namespace: $ns}"
  # Rename the ClusterRoleBinding per-ns so multiple namespaces on the same
  # cluster can each have their own SA bound to the ClusterRole without
  # overwriting each other's subjects on apply.
  rbac=$(printf '%s\n' "$rbac" | awk -v ns="$ns" '
    /^kind: ClusterRoleBinding/ { crb=1 }
    crb==1 && /^  name: cbt-backup$/ { print "  name: cbt-backup-" ns; crb=0; next }
    { print }
  ')
  printf '%s\n' "$rbac" | "${KUBECTL[@]}" apply -f -

  # OpenShift SCC — best-effort. Skip on vanilla k8s or when --skip-scc set.
  if [[ "$SKIP_SCC" == "1" ]]; then return; fi
  is_openshift || return 0
  local scc=hostmount-anyuid-v2
  "${KUBECTL[@]}" get scc "$scc" &>/dev/null || scc=hostmount-anyuid
  "${KUBECTL[@]}" apply -f - >/dev/null <<YAML
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: cbt-backup-scc
  namespace: $ns
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: system:openshift:scc:$scc
subjects:
  - kind: ServiceAccount
    name: cbt-backup
    namespace: $ns
YAML
}

default_storage_class() {
  "${KUBECTL[@]}" get storageclass -o go-template='{{range .items}}{{if or (eq (index .metadata.annotations "storageclass.kubernetes.io/is-default-class") "true") (eq (index .metadata.annotations "storageclass.beta.kubernetes.io/is-default-class") "true")}}{{.metadata.name}}{{"\n"}}{{end}}{{end}}' 2>/dev/null | head -1
}

ensure_s3_secret() {
  local ns="$1"
  "${KUBECTL[@]}" -n "$ns" create secret generic s3-creds \
    --from-literal=S3_ACCESS_KEY="$S3_ACCESS_KEY" \
    --from-literal=S3_SECRET_KEY="$S3_SECRET_KEY" \
    --dry-run=client -o yaml | "${KUBECTL[@]}" apply -f - >/dev/null
}

# ---------------------------------------------------------------------------
# Wait for a Job to finish (Complete or Failed)
# ---------------------------------------------------------------------------
wait_for_job() {
  local ns="$1" job="$2"
  # kubectl wait --for=condition=complete OR --for=condition=failed both
  # succeed only when their condition is met, so race two waits and take the
  # first result — matches run-backup-nfs.sh's pattern.
  set +e
  "${KUBECTL[@]}" -n "$ns" wait --for=condition=complete --timeout="$TIMEOUT" "job/$job" &>/dev/null &
  local cp=$!
  "${KUBECTL[@]}" -n "$ns" wait --for=condition=failed   --timeout="$TIMEOUT" "job/$job" &>/dev/null &
  local fp=$!
  wait -n $cp $fp 2>/dev/null
  kill $cp $fp 2>/dev/null || true
  wait 2>/dev/null || true
  set -e
  # Compat for shells without `wait -n` (older bash / zsh): poll instead.
  local succ
  succ=$("${KUBECTL[@]}" -n "$ns" get job "$job" -o jsonpath='{.status.succeeded}{" "}{.status.failed}' 2>/dev/null)
  if [[ "$succ" == " " || "$succ" == "" ]]; then
    for _ in $(seq 1 360); do
      succ=$("${KUBECTL[@]}" -n "$ns" get job "$job" -o jsonpath='{.status.succeeded}{" "}{.status.failed}' 2>/dev/null)
      case "$succ" in 1*|*' 1'*) break ;; esac
      sleep 5
    done
  fi
  "${KUBECTL[@]}" -n "$ns" logs "job/$job" --tail=-1 || true
  case "$succ" in
    1*)     return 0 ;;
    *' 1'*) return 1 ;;
    *)      return 2 ;;
  esac
}

# ---------------------------------------------------------------------------
# Restore target PVC
# ---------------------------------------------------------------------------
# The size of a restore target is not a free choice: restore refuses to run if
# the device is smaller than the manifest's volumeCapacityBytes. Rather than ask
# the operator to remember the source volume's size, run `cbt-backup inspect`
# in-cluster -- the pod is the only thing that can reach the backup store -- and
# read the capacity straight off the manifest. Both formats work: qcow2 and cas
# manifests each carry a top-level volumeCapacityBytes.
#
# Everything progress-ish goes to stderr; stdout is the capacity in bytes.
inspect_capacity() {
  local stamp job args_store env_store mounts_store vols_store
  stamp=$(date -u +%Y%m%d-%H%M%S)
  job="cbt-inspect-${BACKUP_SET}-${stamp}"

  if [[ "$STORE" == "nfs" ]]; then
    args_store=$(cat <<EOF
            - --store=nfs
            - --nfs-path=/backups
            - --nfs-prefix=${NFS_PREFIX}
EOF
)
    env_store=""
    mounts_store=$(cat <<EOF
            - name: backups
              mountPath: /backups
EOF
)
    vols_store=$(cat <<EOF
        - name: backups
          nfs:
            server: ${NFS_SERVER}
            path: ${NFS_PATH}
EOF
)
  else
    args_store=$(cat <<EOF
            - --store=s3
            - --s3-endpoint=${S3_ENDPOINT}
            - --s3-bucket=${S3_BUCKET}
            - --s3-prefix=${S3_PREFIX}
            - --s3-insecure=${S3_INSECURE}
EOF
)
    # Creds come from the same Secret the backup/restore Jobs use, never flags.
    env_store=$(cat <<EOF
            - name: S3_ACCESS_KEY
              valueFrom:
                secretKeyRef:
                  name: s3-creds
                  key: S3_ACCESS_KEY
            - name: S3_SECRET_KEY
              valueFrom:
                secretKeyRef:
                  name: s3-creds
                  key: S3_SECRET_KEY
EOF
)
    mounts_store=""
    vols_store=""
  fi

  # No volumeDevices here: inspect only reads the manifest, so this pod needs
  # neither the target PVC nor scratch space.
  local yaml
  yaml=$(cat <<EOF
apiVersion: batch/v1
kind: Job
metadata:
  name: ${job}
  namespace: ${NAMESPACE}
  labels:
    app.kubernetes.io/name: cbt-backup
spec:
  backoffLimit: 0
  ttlSecondsAfterFinished: 600
  template:
    metadata:
      labels:
        app.kubernetes.io/name: cbt-backup
    spec:
      restartPolicy: Never
      serviceAccountName: cbt-backup
      securityContext:
        runAsUser: 0
        runAsNonRoot: false
        seccompProfile:
          type: RuntimeDefault
      containers:
        - name: cbt-inspect
          image: ${IMAGE}
          imagePullPolicy: IfNotPresent
          args:
            - inspect
            - --backup-set=${BACKUP_SET}
${args_store}
          securityContext:
            allowPrivilegeEscalation: false
            privileged: false
            readOnlyRootFilesystem: true
            capabilities:
              drop: ["ALL"]
          env:
            - name: POD_NAMESPACE
              valueFrom:
                fieldRef:
                  fieldPath: metadata.namespace
${env_store}
          volumeMounts:
${mounts_store}
            - name: tmp
              mountPath: /tmp
          resources:
            requests:
              cpu: 100m
              memory: 128Mi
            limits:
              cpu: "1"
              memory: 512Mi
      volumes:
${vols_store}
        - name: tmp
          emptyDir: {}
EOF
)
  # The store-specific chunks are empty for one backend or the other; drop the
  # blank lines they leave behind so the document reads cleanly in `apply` errors.
  yaml=$(printf '%s\n' "$yaml" | awk 'NF')
  yaml=$(patch_pod "$yaml")
  printf '%s\n' "$yaml" | "${KUBECTL[@]}" apply -f - >&2

  local out rc=0
  out=$(wait_for_job "$NAMESPACE" "$job") || rc=$?
  "${KUBECTL[@]}" -n "$NAMESPACE" delete job "$job" \
    --ignore-not-found --wait=false >/dev/null 2>&1 || true
  if [[ "$rc" != "0" ]]; then
    printf '%s\n' "$out" >&2
    return 1
  fi

  # First match is the top-level field: both manifest types emit it ahead of
  # `entries`, whose members repeat the same key per entry.
  local cap
  cap=$(printf '%s\n' "$out" \
        | sed -n 's/.*"volumeCapacityBytes"[[:space:]]*:[[:space:]]*\([0-9][0-9]*\).*/\1/p' \
        | head -1)
  if [[ -z "$cap" || "$cap" == "0" ]]; then
    printf '%s\n' "$out" >&2
    return 1
  fi
  printf '%s' "$cap"
}

# Make sure $NAMESPACE/$TARGET_PVC exists and is usable as a restore target,
# creating it when it does not. An existing PVC is never resized or replaced --
# if it is too small the restore Job itself refuses, which is the right place
# for that call.
ensure_target_pvc() {
  local vol_mode
  if vol_mode=$("${KUBECTL[@]}" -n "$NAMESPACE" get pvc "$TARGET_PVC" \
                 -o jsonpath='{.spec.volumeMode}' 2>/dev/null); then
    [[ "$vol_mode" == "Block" ]] || die "target PVC $TARGET_PVC volumeMode=$vol_mode; need Block"
    return 0
  fi

  [[ "$CREATE_PVC" == "1" ]] \
    || die "target PVC $NAMESPACE/$TARGET_PVC not found and --no-create-pvc was set"

  local sc="${TARGET_STORAGE_CLASS:-$STORAGE_CLASS}"
  if [[ -z "$sc" ]]; then
    sc=$(default_storage_class)
    [[ -n "$sc" ]] || die "target PVC $NAMESPACE/$TARGET_PVC not found, no --target-storage-class given, and this cluster has no default StorageClass"
    echo "--- no --target-storage-class; using the cluster default StorageClass $sc"
  fi

  local size="$TARGET_SIZE"
  if [[ -z "$size" ]]; then
    echo "--- target PVC $TARGET_PVC not found; reading the source capacity from the $BACKUP_SET manifest"
    size=$(inspect_capacity) \
      || die "could not read volumeCapacityBytes for backup set $BACKUP_SET; pass --target-size to create the PVC anyway"
    echo "--- manifest reports a ${size}-byte source volume"
  fi

  echo "--- creating target PVC $NAMESPACE/$TARGET_PVC (Block, $size, $TARGET_ACCESS_MODE, sc=$sc)"
  "${KUBECTL[@]}" apply -f - <<YAML
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: ${TARGET_PVC}
  namespace: ${NAMESPACE}
  labels:
    app.kubernetes.io/managed-by: cbt-qcow2-backup
    cbt.purestorage.com/restore-of: ${BACKUP_SET}
spec:
  storageClassName: ${sc}
  volumeMode: Block
  accessModes:
    - ${TARGET_ACCESS_MODE}
  resources:
    requests:
      storage: "${size}"
YAML

  # A WaitForFirstConsumer class binds only once the restore pod is scheduled,
  # so waiting for Bound here would deadlock. Only wait on immediate binding,
  # where a provisioning failure is worth catching before the Job goes out.
  local bind
  bind=$("${KUBECTL[@]}" get storageclass "$sc" -o jsonpath='{.volumeBindingMode}' 2>/dev/null || true)
  if [[ "$bind" != "WaitForFirstConsumer" ]]; then
    echo "--- waiting for $TARGET_PVC to bind"
    "${KUBECTL[@]}" -n "$NAMESPACE" wait --for=jsonpath='{.status.phase}'=Bound \
      "pvc/$TARGET_PVC" --timeout="$TIMEOUT"
  fi
}

# ---------------------------------------------------------------------------
# do_backup
# ---------------------------------------------------------------------------
do_backup() {
  [[ -n "$PVC"            ]] || die "--pvc required for backup"
  [[ -n "$BACKUP_SET"     ]] || die "--backup-set required for backup"
  [[ -n "$SNAPSHOT_CLASS" ]] || die "--snapshot-class required for backup"
  [[ -n "$STORAGE_CLASS"  ]] || die "--storage-class required for backup"

  local vol_mode vol_size
  vol_mode=$("${KUBECTL[@]}" -n "$NAMESPACE" get pvc "$PVC" -o jsonpath='{.spec.volumeMode}')
  vol_size=$("${KUBECTL[@]}" -n "$NAMESPACE" get pvc "$PVC" -o jsonpath='{.status.capacity.storage}')
  [[ "$vol_mode" == "Block" ]] || die "PVC $PVC volumeMode=$vol_mode; need Block"
  [[ -n "$vol_size"        ]] || die "could not read capacity of pvc/$PVC"

  ensure_rbac "$NAMESPACE"
  [[ "$STORE" == "s3" ]] && ensure_s3_secret "$NAMESPACE"

  local stamp
  stamp=$(date -u +%Y%m%d-%H%M%S)
  local SNAPSHOT_NAME="cbt-${BACKUP_SET}-${stamp}"
  local TEMP_PVC="cbt-temp-${BACKUP_SET}-${stamp}"

  echo "--- creating snapshot $SNAPSHOT_NAME and temp PVC $TEMP_PVC ($vol_size)"
  NAMESPACE="$NAMESPACE" SNAPSHOT_NAME="$SNAPSHOT_NAME" SOURCE_PVC="$PVC" \
    SNAPSHOT_CLASS="$SNAPSHOT_CLASS" TEMP_PVC="$TEMP_PVC" \
    STORAGE_CLASS="$STORAGE_CLASS" VOLUME_SIZE="$vol_size" \
    envsubst < "$DIR/10-snapshot-and-temp-pvc.yaml" | "${KUBECTL[@]}" apply -f -

  echo "--- waiting for snapshot to be ready"
  "${KUBECTL[@]}" -n "$NAMESPACE" wait --for=jsonpath='{.status.readyToUse}'=true \
    "volumesnapshot/$SNAPSHOT_NAME" --timeout="$TIMEOUT"

  local tmpl
  if [[ "$STORE" == "nfs" ]]; then
    tmpl=$(require_template 31-backup-job-nfs.yaml)
  else
    tmpl=$(require_template 30-backup-job.yaml)
  fi

  # envsubst first, then patch
  local rendered
  rendered=$(NAMESPACE="$NAMESPACE" SNAPSHOT_NAME="$SNAPSHOT_NAME" \
             SOURCE_PVC="$PVC" TEMP_PVC="$TEMP_PVC" \
             BACKUP_SET="$BACKUP_SET" IMAGE="$IMAGE" \
             NFS_SERVER="$NFS_SERVER" NFS_PATH="$NFS_PATH" \
             S3_ENDPOINT="$S3_ENDPOINT" S3_BUCKET="$S3_BUCKET" \
             S3_INSECURE="$S3_INSECURE" \
             COMPRESS="$COMPRESS" \
             envsubst < <(printf '%s\n' "$tmpl"))
  rendered=$(patch_job "$rendered")
  # inject --full into args if requested (matches run-backup-nfs.sh)
  if [[ -n "$FULL" ]]; then
    rendered=$(printf '%s\n' "$rendered" | sed "s|- --backup-set=|- $FULL\n            - --backup-set=|")
  fi

  echo "--- launching backup job (store=$STORE format=$FORMAT compress=$COMPRESS pull=$PULL)"
  printf '%s\n' "$rendered" | "${KUBECTL[@]}" apply -f -

  local job="cbt-backup-${SNAPSHOT_NAME}"
  local rc=0
  wait_for_job "$NAMESPACE" "$job" || rc=$?

  # Snapshot is retained on purpose (next CBT base); temp PVC is not.
  "${KUBECTL[@]}" -n "$NAMESPACE" delete pvc "$TEMP_PVC" \
    --ignore-not-found --wait=false >/dev/null 2>&1 || true

  if [[ "$rc" != "0" ]]; then
    echo "cbt: backup FAILED; snapshot $SNAPSHOT_NAME retained for investigation" >&2
    exit 1
  fi
  echo "--- backup complete"
}

# ---------------------------------------------------------------------------
# do_restore
# ---------------------------------------------------------------------------
do_restore() {
  [[ -n "$TARGET_PVC" ]] || die "--target-pvc required for restore"
  [[ -n "$BACKUP_SET" ]] || die "--backup-set required for restore"

  # RBAC and the S3 Secret come first: the inspect Job that sizes a
  # to-be-created target PVC runs under the same ServiceAccount and creds.
  ensure_rbac "$NAMESPACE"
  [[ "$STORE" == "s3" ]] && ensure_s3_secret "$NAMESPACE"

  ensure_target_pvc

  local tmpl
  if [[ "$STORE" == "nfs" ]]; then
    tmpl=$(require_template 41-restore-job-nfs.yaml)
  else
    tmpl=$(require_template 40-restore-job.yaml)
  fi

  local rendered
  rendered=$(NAMESPACE="$NAMESPACE" TARGET_PVC="$TARGET_PVC" \
             BACKUP_SET="$BACKUP_SET" INDEX="$INDEX" IMAGE="$IMAGE" \
             NFS_SERVER="$NFS_SERVER" NFS_PATH="$NFS_PATH" \
             S3_ENDPOINT="$S3_ENDPOINT" S3_BUCKET="$S3_BUCKET" \
             S3_INSECURE="$S3_INSECURE" \
             envsubst < <(printf '%s\n' "$tmpl"))
  # pull policy + seccomp strip (restore has no --format, so no CAS env work).
  rendered=$(patch_pod "$rendered")

  echo "--- launching restore job (store=$STORE pull=$PULL) → $NAMESPACE/$TARGET_PVC"
  printf '%s\n' "$rendered" | "${KUBECTL[@]}" apply -f -

  local job="cbt-restore-${BACKUP_SET}"
  local rc=0
  wait_for_job "$NAMESPACE" "$job" || rc=$?
  if [[ "$rc" != "0" ]]; then
    echo "cbt: restore FAILED" >&2
    exit 1
  fi
  echo "--- restore complete"
}

# ---------------------------------------------------------------------------
# Dispatch
# ---------------------------------------------------------------------------
case "$VERB" in
  backup)  do_backup ;;
  restore) do_restore ;;
esac
