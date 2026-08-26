// Package k8s resolves VolumeSnapshot objects to the CSI handles and driver
// names the CBT API needs.
package k8s

import (
	"context"
	"fmt"
	"time"

	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	snapclient "github.com/kubernetes-csi/external-snapshotter/client/v8/clientset/versioned"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
)

// SnapshotRef is everything downstream needs about one VolumeSnapshot.
type SnapshotRef struct {
	Namespace string
	Name      string
	// Handle is VolumeSnapshotContent.status.snapshotHandle -- the value passed
	// as base_snapshot_id when this snapshot becomes the base of a delta.
	Handle string
	// Driver is VolumeSnapshotContent.spec.driver, which selects the
	// SnapshotMetadataService CR.
	Driver string
	// RestoreSizeBytes is the snapshot's restore size, if the driver reports it.
	RestoreSizeBytes int64
}

// ResolveSnapshot walks VolumeSnapshot -> VolumeSnapshotContent to extract the
// CSI handle and driver name.
//
// The snapshot must be readyToUse: an unbound or still-creating snapshot has no
// content object, and a content object without status.snapshotHandle cannot be
// used as a CBT base.
func ResolveSnapshot(ctx context.Context, c snapclient.Interface, ns, name string) (*SnapshotRef, error) {
	vs, err := c.SnapshotV1().VolumeSnapshots(ns).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("k8s: get VolumeSnapshot %s/%s: %w", ns, name, err)
	}
	if vs.Status == nil || vs.Status.ReadyToUse == nil || !*vs.Status.ReadyToUse {
		return nil, fmt.Errorf("k8s: VolumeSnapshot %s/%s is not readyToUse", ns, name)
	}
	if vs.Status.BoundVolumeSnapshotContentName == nil || *vs.Status.BoundVolumeSnapshotContentName == "" {
		return nil, fmt.Errorf("k8s: VolumeSnapshot %s/%s has no bound content", ns, name)
	}

	contentName := *vs.Status.BoundVolumeSnapshotContentName
	vsc, err := c.SnapshotV1().VolumeSnapshotContents().Get(ctx, contentName, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("k8s: get VolumeSnapshotContent %s: %w", contentName, err)
	}
	if vsc.Status == nil || vsc.Status.SnapshotHandle == nil || *vsc.Status.SnapshotHandle == "" {
		return nil, fmt.Errorf("k8s: VolumeSnapshotContent %s has no status.snapshotHandle", contentName)
	}

	ref := &SnapshotRef{
		Namespace: ns,
		Name:      name,
		Handle:    *vsc.Status.SnapshotHandle,
		Driver:    vsc.Spec.Driver,
	}
	if vsc.Status.RestoreSize != nil {
		ref.RestoreSizeBytes = *vsc.Status.RestoreSize
	}
	return ref, nil
}

// CreateSnapshot creates a VolumeSnapshot of pvcName and waits for readiness.
func CreateSnapshot(ctx context.Context, c snapclient.Interface, ns, name, pvcName, className string, timeout time.Duration) (*SnapshotRef, error) {
	vs := &snapshotv1.VolumeSnapshot{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: ns,
			Labels: map[string]string{
				"app.kubernetes.io/managed-by":   "cbt-qcow2-backup",
				"cbt.purestorage.com/source-pvc": pvcName,
			},
		},
		Spec: snapshotv1.VolumeSnapshotSpec{
			Source: snapshotv1.VolumeSnapshotSource{
				PersistentVolumeClaimName: &pvcName,
			},
		},
	}
	if className != "" {
		vs.Spec.VolumeSnapshotClassName = &className
	}

	if _, err := c.SnapshotV1().VolumeSnapshots(ns).Create(ctx, vs, metav1.CreateOptions{}); err != nil {
		return nil, fmt.Errorf("k8s: create VolumeSnapshot %s/%s: %w", ns, name, err)
	}

	if err := WaitSnapshotReady(ctx, c, ns, name, timeout); err != nil {
		return nil, err
	}
	return ResolveSnapshot(ctx, c, ns, name)
}

// WaitSnapshotReady polls until status.readyToUse is true.
func WaitSnapshotReady(ctx context.Context, c snapclient.Interface, ns, name string, timeout time.Duration) error {
	err := wait.PollUntilContextTimeout(ctx, 2*time.Second, timeout, true,
		func(ctx context.Context) (bool, error) {
			vs, err := c.SnapshotV1().VolumeSnapshots(ns).Get(ctx, name, metav1.GetOptions{})
			if err != nil {
				return false, err
			}
			if vs.Status == nil {
				return false, nil
			}
			// A terminal error from the snapshotter is worth failing fast on
			// rather than waiting out the whole timeout.
			if vs.Status.Error != nil && vs.Status.Error.Message != nil {
				return false, fmt.Errorf("k8s: VolumeSnapshot %s/%s failed: %s", ns, name, *vs.Status.Error.Message)
			}
			return vs.Status.ReadyToUse != nil && *vs.Status.ReadyToUse, nil
		})
	if err != nil {
		return fmt.Errorf("k8s: waiting for VolumeSnapshot %s/%s: %w", ns, name, err)
	}
	return nil
}

// DeleteSnapshot removes a VolumeSnapshot.
//
// Retention is a chain-level property: a snapshot referenced as
// baseSnapshotHandle by a live chain entry must not be deleted, because most
// drivers require the base snapshot to exist to compute the next delta.
// See research.md R7.
func DeleteSnapshot(ctx context.Context, c snapclient.Interface, ns, name string) error {
	if err := c.SnapshotV1().VolumeSnapshots(ns).Delete(ctx, name, metav1.DeleteOptions{}); err != nil {
		return fmt.Errorf("k8s: delete VolumeSnapshot %s/%s: %w", ns, name, err)
	}
	return nil
}
