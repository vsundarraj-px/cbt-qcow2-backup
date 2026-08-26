# Contract — RBAC surface

The backup ServiceAccount is `cbt-backup` in the workload namespace. The
`external-snapshot-metadata` sidecar independently authorizes each request with `TokenReview`
plus `SubjectAccessReview`, so holding a valid audience token is necessary but not sufficient
— the SA must also be RBAC-authorized for the snapshot objects it names.

## Namespaced (Role)

| Verbs | API group | Resource | Why |
|---|---|---|---|
| `create` | `""` | `serviceaccounts/token` (resourceName: `cbt-backup`) | mint the audience-scoped token |
| `get`, `list`, `watch`, `create`, `delete` | `snapshot.storage.k8s.io` | `volumesnapshots` | create the snapshot, wait for readiness, prune |
| `get`, `list`, `watch`, `create`, `delete` | `""` | `persistentvolumeclaims` | temp block PVC lifecycle |
| `get`, `list` | `""` | `persistentvolumeclaims/status` | wait for Bound |
| `create`, `patch` | `""` | `events` | operator-visible progress |

## Cluster-scoped (ClusterRole)

| Verbs | API group | Resource | Why |
|---|---|---|---|
| `get`, `list`, `watch` | `snapshot.storage.k8s.io` | `volumesnapshotcontents` | resolve `status.snapshotHandle` and `spec.driver` |
| `get`, `list`, `watch` | `cbt.storage.k8s.io` | `snapshotmetadataservices` | discover the sidecar address, CA cert and audience |

## Deliberately not granted

- `create` on `selfsubjectreviews.authentication.k8s.io` — avoided by setting
  `Args.SAName` and `Args.SANamespace` explicitly from the downward API. Grant it only if
  you want the library to auto-discover the pod's identity.
- Any verb on `secrets` — S3 credentials arrive as env vars from a Secret reference, which
  the kubelet resolves; the pod never reads the Secret through the API.
- Any node-level or `persistentvolumes` access. The temp PVC is enough.

## Pod security

```yaml
securityContext:
  runAsUser: 0            # required: kubelet creates block device nodes owned by root
  runAsNonRoot: false
  allowPrivilegeEscalation: false
  privileged: false
  readOnlyRootFilesystem: true
  capabilities:
    drop: ["ALL"]
  seccompProfile:
    type: RuntimeDefault
```

`runAsUser: 0` is the one concession. `fsGroup` does not apply to block volumes, so a
non-root UID cannot open the device node the kubelet creates. Everything else — privilege
escalation, capabilities, the `nbd` kernel module, host paths — is unnecessary because
`qemu-nbd` serves on a unix socket rather than binding `/dev/nbdX`.
