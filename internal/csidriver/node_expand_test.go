// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package csidriver //nolint:testpackage // it tests internal functions

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/apimachinery/pkg/api/resource"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/internal/volume"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/goparted"
)

var errStopAfterExpandLocal = errors.New("stop after ExpandLocalPartitions")

// TestNodeExpandVolume_LostExpandingPhase: kubelet calls NodeExpandVolume
// because a resize is owed, but another writer replaced PhaseExpanding (here
// Requested, as NodeStage's request writer did live). Whether the expansion
// is done is read from the live array: below target, the phase is
// re-asserted and the pipeline runs; at target, the idempotent finish runs
// and the phase is set Synced. Before, both returned the new capacity with
// md and XFS never grown.
func TestNodeExpandVolume_LostExpandingPhase(t *testing.T) { //nolint:funlen,paralleltest // the rows share one fixture; gomonkey patches package-level funcs
	tests := []struct {
		name          string
		stripeWidth   int
		ready         bool
		wantPhase     string // phase written, "" = none
		wantFinish    bool
		wantExpanding bool // reached the expansion pipeline
	}{
		{name: "members below target", stripeWidth: 1, ready: false, wantPhase: k8s.PhaseExpanding, wantExpanding: true},
		{name: "members at target", stripeWidth: 1, ready: true, wantPhase: k8s.PhaseSynced, wantFinish: true},
		{name: "striped, members below target", stripeWidth: 2, ready: false, wantPhase: k8s.PhaseExpanding, wantExpanding: true},
		{name: "striped, members at target", stripeWidth: 2, ready: true, wantPhase: k8s.PhaseSynced, wantFinish: true},
	}
	for _, tt := range tests { //nolint:paralleltest // gomonkey patches package-level funcs
		t.Run(tt.name, func(t *testing.T) {
			volumeCR := &meshstorv1.MeshStorVolume{}
			volumeCR.Name = "pvc-lost-phase"
			volumeCR.Spec.StripeWidth = tt.stripeWidth
			volumeCR.Spec.ReplicaCount = 2
			volumeCR.Spec.Capacity = *resource.NewQuantity(2<<30, resource.BinarySI)
			volumeCR.Status.Phase = k8s.PhaseRequested

			patches := gomonkey.NewPatches()
			t.Cleanup(patches.Reset)
			patches.ApplyMethodFunc(&k8s.Client{}, "GetVolume", func(_ context.Context, _ string) (*meshstorv1.MeshStorVolume, error) {
				return volumeCR.DeepCopy(), nil
			})
			patches.ApplyFunc(volume.AllMDMembersExpanded, func(_ context.Context, _ *meshstorv1.MeshStorVolume, _ uint64) (bool, error) {
				return tt.ready, nil
			})
			finished := false
			patches.ApplyFunc(volume.FinishExpansion, func(_ context.Context, _ *meshstorv1.MeshStorVolume, targetSize uint64, _ string) error {
				finished = true
				wantSize, err := k8s.GetPartitionCapacityBytes(volumeCR)
				if err != nil || targetSize != wantSize {
					t.Errorf("FinishExpansion checks for %d bytes, want the partition size %d (error %v)", targetSize, wantSize, err)
				}

				return nil
			})
			patches.ApplyFunc(volume.FindMDDeviceByVolumeID, func(_ context.Context, _ string) (*blkid.DeviceInfo, error) {
				return &blkid.DeviceInfo{Name: "md5"}, nil
			})
			patches.ApplyMethodFunc(&k8s.Client{}, "BumpObservedGenerations", func(_ context.Context, _ string, _ string, _ string, _ bool) error { return nil })
			phase := ""
			patches.ApplyMethodFunc(&k8s.Client{}, "UpdateVolumePhase", func(_ context.Context, _ string, p string) error {
				phase = p

				return nil
			})
			patches.ApplyFunc(nodeinfo.GetLocalNode, func(_ context.Context, _ *k8s.Client, nodeID string) (nodeinfo.NodeInfo, error) {
				return nodeinfo.NodeInfo{NodeID: nodeID}, nil
			})
			expanding := false
			patches.ApplyFunc(volume.ExpandLocalPartitions, func(_ context.Context, _ *k8s.Client, _ *meshstorv1.MeshStorVolume, _ nodeinfo.NodeInfo, _ uint64) error {
				expanding = true

				return errStopAfterExpandLocal
			})

			server := &nodeServer{k8sClient: &k8s.Client{}, nodeID: "owner-node"}
			_, err := server.NodeExpandVolume(context.Background(), &csi.NodeExpandVolumeRequest{VolumeId: volumeCR.Name, VolumePath: "/mnt/x"})
			t.Logf("err=%v phase=%q finished=%v expanding=%v", err, phase, finished, expanding)
			if phase != tt.wantPhase || finished != tt.wantFinish || expanding != tt.wantExpanding {
				t.Fatalf("phase=%q finished=%v expanding=%v, want phase=%q finished=%v expanding=%v",
					phase, finished, expanding, tt.wantPhase, tt.wantFinish, tt.wantExpanding)
			}
		})
	}
}

// One replica, two columns: part-A1 sits in slot 1 after an earlier move, so
// slot 0 of column 1 is free. While NodeExpandVolume does not hold the volume
// lock, the reconciler pins the blank part-C1 there. A grow now would make md
// copy part-C1 over part-A1, the only complete partition of the column.
//
// If it joins before the check that ends the wait, the call waits on; after it,
// the call fails. The check must not answer from the older device scan.
//
//nolint:paralleltest,funlen // gomonkey patches package-level funcs; one fixture for both windows
func TestNodeExpandVolume_DoesNotGrowOverAPartitionThatJustJoined(t *testing.T) {
	const (
		volumeName = "pvc-aaaaaaaa-bbbb-44a4-9b2a-07d927c803a7"
		capacity   = 2 << 30
	)
	const beforeTheCheck, afterTheCheck = "the msvol read of a retried call", "the time between the check and the lock"
	for joinsDuring, wantCode := range map[string]codes.Code{beforeTheCheck: codes.DeadlineExceeded, afterTheCheck: codes.Internal} { //nolint:paralleltest // gomonkey
		t.Run(joinsDuring, func(t *testing.T) {
			volumeCR := &meshstorv1.MeshStorVolume{}
			volumeCR.Name = volumeName
			volumeCR.Spec.StripeWidth, volumeCR.Spec.ReplicaCount = 2, 1
			volumeCR.Spec.Capacity = *resource.NewQuantity(capacity, resource.BinarySI)
			volumeCR.Status.Phase = k8s.PhaseExpanding
			partitionSize, err := k8s.GetPartitionCapacityBytes(volumeCR)
			if err != nil {
				t.Fatal(err)
			}
			server := &nodeServer{k8sClient: &k8s.Client{}, nodeID: "node-c"}
			members := map[string]string{"nvme1n1": "in_sync", "nvme1n2": "in_sync"}
			join := func() {
				err := server.volumeLock.Lock(volumeName)
				if err != nil {
					t.Fatalf("the volume lock was not free: %v", err)
				}
				members = map[string]string{"nvme1n1": "in_sync", "nvme1n2": "in_sync", "nvme0n1p1": "spare"}
				server.volumeLock.Unlock(volumeName)
			}

			patches := gomonkey.NewPatches()
			t.Cleanup(patches.Reset)
			patches.ApplyFunc(blkid.ProcessAllDevices, func(_ context.Context) ([]blkid.DeviceInfo, error) {
				devices := make([]blkid.DeviceInfo, 0, len(members)+1)
				devices = append(devices, blkid.DeviceInfo{
					Name: "md5", DeviceType: "raid10", MDUUID: volumeid.GetMDDeviceUUID(volumeName), MDRaidDisks: 4, MDCopies: 2, MDState: "clean", MDAction: "idle",
					MDMembers: members, MDMemberSlots: map[string]int{"nvme1n1": 1, "nvme1n2": 2},
				})
				for name, state := range members {
					devices = append(devices, blkid.DeviceInfo{Name: name, Size: partitionSize, MDState: state})
				}

				return devices, nil
			})
			patches.ApplyFunc(blkid.GetDeviceSize, func(_ string) uint64 { return partitionSize })
			patches.ApplyFunc(blkid.MDDeviceMembersFromDir, func(_ string) (map[string]string, map[string]int) {
				membersNow := members
				if joinsDuring == afterTheCheck && len(members) == 2 {
					join()
				}

				return membersNow, map[string]int{}
			})
			scanned := false
			patches.ApplyFunc(volume.ExpandLocalPartitions, func(ctx context.Context, _ *k8s.Client, _ *meshstorv1.MeshStorVolume, _ nodeinfo.NodeInfo, _ uint64) error {
				scanned = true
				_, err := devicecache.GetDevices(ctx)

				return err
			})
			patches.ApplyMethodFunc(&k8s.Client{}, "GetVolume", func(_ context.Context, _ string) (*meshstorv1.MeshStorVolume, error) {
				if scanned && joinsDuring == beforeTheCheck {
					join()
				}

				return volumeCR.DeepCopy(), nil
			})
			patches.ApplyFunc(nodeinfo.GetLocalNode, func(_ context.Context, _ *k8s.Client, nodeID string) (nodeinfo.NodeInfo, error) {
				return nodeinfo.NodeInfo{NodeID: nodeID}, nil
			})
			patches.ApplyFunc(mdraid.Grow, func(_ context.Context, _ string) error {
				t.Error("mdadm --grow ran while a blank partition was being rebuilt")

				return nil
			})
			patches.ApplyFunc(goparted.GrowXFS, func(_ context.Context, _ string) error { return nil })
			patches.ApplyMethodFunc(&k8s.Client{}, "UpdateVolumePhase", func(_ context.Context, _ string, phase string) error {
				t.Errorf("the phase was set to %s", phase)

				return nil
			})

			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			t.Cleanup(cancel)
			_, err = server.NodeExpandVolume(devicecache.NewContext(ctx), &csi.NodeExpandVolumeRequest{VolumeId: volumeName, VolumePath: "/mnt/x"})
			if status.Code(err) != wantCode {
				t.Fatalf("want %s, so that the kubelet calls again, got %v", wantCode, err)
			}
			if len(members) != 3 {
				t.Fatal("the partition never joined: the test did not reach its window")
			}
		})
	}
}
