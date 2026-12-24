// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package csidriver_test

import (
	"context"
	"strings"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/csidriver"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/pkg/csilog"
)

func newTestK8sClient(t *testing.T, objects ...runtime.Object) *k8s.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	err := meshstorv1.AddToScheme(scheme)
	if err != nil {
		t.Fatalf("add scheme: %v", err)
	}
	builder := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&meshstorv1.MeshStorVolume{})
	for _, obj := range objects {
		builder = builder.WithRuntimeObjects(obj)
	}

	return k8s.NewClient(builder.Build())
}

func TestDeleteVolume_NotFound_IsIdempotent(t *testing.T) {
	t.Parallel()

	driver := csidriver.NewDriverForTest(newTestK8sClient(t))
	resp, err := driver.Controller().DeleteVolume(context.Background(), &csi.DeleteVolumeRequest{VolumeId: "pvc-missing"})
	if err != nil {
		t.Fatalf("expected nil err, got %v", err)
	}
	if resp == nil {
		t.Fatal("expected non-nil response")
	}
}

func TestDeleteVolume_WithPartitions_ReturnsUnavailableAndMarksDeleting(t *testing.T) {
	t.Parallel()

	vol := &meshstorv1.MeshStorVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pvc-1"},
		Spec: meshstorv1.MeshStorVolumeSpec{
			Capacity:     *resource.NewQuantity(1<<30, resource.BinarySI),
			ReplicaCount: 2,
			StripeWidth:  1,
		},
		Status: meshstorv1.MeshStorVolumeStatus{
			Partitions: []meshstorv1.MeshStorVolumePartition{
				{NodeID: "node-a", PartitionUUID: "uuid-a", State: k8s.StateSynced},
				{NodeID: "node-b", PartitionUUID: "uuid-b", State: k8s.StateSynced},
			},
		},
	}
	cli := newTestK8sClient(t, vol)
	driver := csidriver.NewDriverForTest(cli)

	_, err := driver.Controller().DeleteVolume(context.Background(), &csi.DeleteVolumeRequest{VolumeId: "pvc-1"})
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("expected Unavailable, got %v", status.Code(err))
	}

	got, err := cli.GetVolume(context.Background(), "pvc-1")
	if err != nil {
		t.Fatalf("get after delete: %v", err)
	}
	for _, p := range got.Status.Partitions {
		if p.State != k8s.StateDeleting {
			t.Fatalf("partition %s state=%q, want %q", p.PartitionUUID, p.State, k8s.StateDeleting)
		}
	}
}

//nolint:paralleltest // gomonkey patches process-global state; must not run in parallel
func TestDeleteVolume_CascadeRemovesCR_ReturnsSuccess(t *testing.T) {
	// A partitioned CR whose per-node reconciler finishes removing every
	// partition and the CR before DeleteVolume refreshes the node labels (the
	// reconciler raced ahead; in controller-only sanity the cascade deletes the
	// CR synchronously) must still report success -- the CR is gone, so the
	// volume is deleted. Without NotFound handling, UpdateVolumeNodeLabels'
	// re-fetch returns NotFound and DeleteVolume spuriously returns Unavailable.
	vol := &meshstorv1.MeshStorVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pvc-cascade"},
		Spec: meshstorv1.MeshStorVolumeSpec{
			Capacity:     *resource.NewQuantity(1<<30, resource.BinarySI),
			ReplicaCount: 2,
			StripeWidth:  1,
		},
		Status: meshstorv1.MeshStorVolumeStatus{
			Partitions: []meshstorv1.MeshStorVolumePartition{
				{NodeID: "node-a", PartitionUUID: "uuid-a", State: k8s.StateSynced},
				{NodeID: "node-b", PartitionUUID: "uuid-b", State: k8s.StateSynced},
			},
		},
	}
	cli := newTestK8sClient(t, vol)
	driver := csidriver.NewDriverForTest(cli)

	patches := gomonkey.NewPatches()
	patches.ApplyMethodFunc(&k8s.Client{}, "RequestVolumeAllPartitionsDeletion", func(ctx context.Context, volumeCR *meshstorv1.MeshStorVolume) error {
		return cli.DeleteVolume(ctx, volumeCR.Name)
	})
	t.Cleanup(patches.Reset)

	resp, err := driver.Controller().DeleteVolume(context.Background(), &csi.DeleteVolumeRequest{VolumeId: "pvc-cascade"})
	if err != nil {
		t.Fatalf("expected nil err, got %v", err)
	}
	if resp == nil {
		t.Fatal("expected non-nil response")
	}

	_, err = cli.GetVolume(context.Background(), "pvc-cascade")
	if status.Code(err) != codes.NotFound {
		t.Fatalf("expected CR deleted (NotFound), got %v", status.Code(err))
	}
}

func TestDeleteVolume_EmptyCR_DeletesAndReturnsSuccess(t *testing.T) {
	t.Parallel()

	// A CR wedged in Deleting with no partitions (provisioned but never staged)
	// is never reached by partition-driven reconciler cleanup; DeleteVolume must
	// delete it directly and return success rather than poll forever.
	vol := &meshstorv1.MeshStorVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pvc-empty"},
		Spec: meshstorv1.MeshStorVolumeSpec{
			Capacity:     *resource.NewQuantity(1<<30, resource.BinarySI),
			ReplicaCount: 2,
			StripeWidth:  1,
		},
		Status: meshstorv1.MeshStorVolumeStatus{Phase: k8s.PhaseDeleting},
	}
	cli := newTestK8sClient(t, vol)
	driver := csidriver.NewDriverForTest(cli)

	resp, err := driver.Controller().DeleteVolume(context.Background(), &csi.DeleteVolumeRequest{VolumeId: "pvc-empty"})
	if err != nil {
		t.Fatalf("expected nil err, got %v", err)
	}
	if resp == nil {
		t.Fatal("expected non-nil response")
	}

	_, err = cli.GetVolume(context.Background(), "pvc-empty")
	if status.Code(err) != codes.NotFound {
		t.Fatalf("expected CR deleted (NotFound), got %v", status.Code(err))
	}
}

func TestCreateVolume_SectorSizeImmutable(t *testing.T) {
	t.Parallel()

	existing := &meshstorv1.MeshStorVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pvc-ss"},
		Spec: meshstorv1.MeshStorVolumeSpec{
			Capacity: *resource.NewQuantity(1<<30, resource.BinarySI), ReplicaCount: 2, StripeWidth: 1, SectorSize: 512,
		},
	}
	driver := csidriver.NewDriverForTest(newTestK8sClient(t, existing))
	_, err := driver.Controller().CreateVolume(context.Background(), &csi.CreateVolumeRequest{
		Name: "pvc-ss",
		VolumeCapabilities: []*csi.VolumeCapability{{
			AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}},
			AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER},
		}},
		CapacityRange: &csi.CapacityRange{RequiredBytes: 1 << 30},
		Parameters:    map[string]string{"replicaCount": "2", "stripeWidth": "1", "sectorSize": "4096"},
	})
	if status.Code(err) != codes.AlreadyExists {
		t.Fatalf("expected AlreadyExists for sector-size change, got %v", err)
	}
}

// A legacy/pre-field CR has SectorSize==0 (unconstrained). Re-creating it with a
// concrete sectorSize must SUCCEED idempotently (the request's sectorSize is not
// applied — there is no upgrade path — but it must not be rejected).
func TestCreateVolume_LegacyZeroSectorSizeIsCompatible(t *testing.T) {
	t.Parallel()

	existing := &meshstorv1.MeshStorVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pvc-legacy"},
		Spec: meshstorv1.MeshStorVolumeSpec{
			Capacity: *resource.NewQuantity(1<<30, resource.BinarySI), ReplicaCount: 2, StripeWidth: 1, SectorSize: 0,
		},
	}
	driver := csidriver.NewDriverForTest(newTestK8sClient(t, existing))
	resp, err := driver.Controller().CreateVolume(context.Background(), &csi.CreateVolumeRequest{
		Name: "pvc-legacy",
		VolumeCapabilities: []*csi.VolumeCapability{{
			AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}},
			AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER},
		}},
		CapacityRange: &csi.CapacityRange{RequiredBytes: 1 << 30},
		Parameters:    map[string]string{"replicaCount": "2", "stripeWidth": "1", "sectorSize": "4096"},
	})
	if err != nil {
		t.Fatalf("legacy zero-sectorSize CR must be re-attachable, got %v", err)
	}
	if resp.GetVolume().GetVolumeId() != "pvc-legacy" {
		t.Fatalf("unexpected volume id %q", resp.GetVolume().GetVolumeId())
	}
}

// bitmap=auto is not a bitmap mode: CreateVolume must refuse it instead of
// handing mdadm a choice it would make on its own.
func TestCreateVolume_RefusesAutoBitmap(t *testing.T) {
	t.Parallel()

	cli := newTestK8sClient(t)
	driver := csidriver.NewDriverForTest(cli)
	_, err := driver.Controller().CreateVolume(context.Background(), &csi.CreateVolumeRequest{
		Name: "pvc-auto-bitmap",
		VolumeCapabilities: []*csi.VolumeCapability{{
			AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}},
			AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER},
		}},
		CapacityRange: &csi.CapacityRange{RequiredBytes: 1 << 30},
		Parameters:    map[string]string{"replicaCount": "2", "stripeWidth": "1", "bitmap": "auto"},
	})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("CreateVolume with bitmap=auto: got %v, want InvalidArgument", err)
	}
	_, err = cli.GetVolume(context.Background(), "pvc-auto-bitmap")
	if status.Code(err) != codes.NotFound {
		t.Fatalf("CreateVolume with bitmap=auto left a volume CR behind: %v", err)
	}
}

// bitmap=lockless runs on the kernel's lockless bitmap (llbitmap), whose
// stability is not yet proven in production. CreateVolume must say so in the
// controller log for lockless and stay quiet for internal.
//
//nolint:paralleltest // gomonkey patches process-global state; must not run in parallel
func TestCreateVolume_WarnsOnLocklessBitmap(t *testing.T) {
	for _, test := range []struct {
		bitmap      string
		wantWarning bool
	}{
		{"lockless", true},
		{"internal", false},
	} {
		t.Run(test.bitmap, func(t *testing.T) {
			var warnings []string
			patches := gomonkey.NewPatches()
			patches.ApplyFunc(csilog.LogWarningS, func(_ context.Context, message string, _ ...any) {
				warnings = append(warnings, message)
			})
			t.Cleanup(patches.Reset)

			existing := &meshstorv1.MeshStorVolume{
				ObjectMeta: metav1.ObjectMeta{Name: "pvc-bitmap"},
				Spec: meshstorv1.MeshStorVolumeSpec{
					Capacity: *resource.NewQuantity(1<<30, resource.BinarySI), ReplicaCount: 2, StripeWidth: 1, SectorSize: 4096, Bitmap: test.bitmap,
				},
			}
			driver := csidriver.NewDriverForTest(newTestK8sClient(t, existing))
			_, err := driver.Controller().CreateVolume(context.Background(), &csi.CreateVolumeRequest{
				Name: "pvc-bitmap",
				VolumeCapabilities: []*csi.VolumeCapability{{
					AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}},
					AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER},
				}},
				CapacityRange: &csi.CapacityRange{RequiredBytes: 1 << 30},
				Parameters:    map[string]string{"replicaCount": "2", "stripeWidth": "1", "sectorSize": "4096", "bitmap": test.bitmap},
			})
			if err != nil {
				t.Fatalf("CreateVolume with bitmap=%s: %v", test.bitmap, err)
			}

			var locklessWarnings []string
			for _, warning := range warnings {
				if strings.Contains(warning, "lockless") {
					locklessWarnings = append(locklessWarnings, warning)
				}
			}
			if !test.wantWarning {
				if len(locklessWarnings) != 0 {
					t.Fatalf("bitmap=%s logged a lockless warning: %q", test.bitmap, locklessWarnings)
				}

				return
			}
			if len(locklessWarnings) != 1 {
				t.Fatalf("bitmap=lockless logged %d lockless warnings, want 1: %q", len(locklessWarnings), warnings)
			}
			for phrase, wantPresent := range map[string]bool{"not recommended": true, "not yet proven": true, "real production environments": true, "bitmap=internal": true, "data loss": false} {
				if strings.Contains(locklessWarnings[0], phrase) != wantPresent {
					t.Errorf("lockless warning %q: contains %q = %v, want %v", locklessWarnings[0], phrase, !wantPresent, wantPresent)
				}
			}
		})
	}
}
