// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package csidriver //nolint:testpackage // it tests internal functions

import (
	"context"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/volume"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

// The start of the md array marks Missing this node's partition u1 it left
// out: the bump marks a mounted one, the start itself one marked for
// replacement. RequestVolumePartitions carries each local entry's state
// forward from the msvol it is handed, so it must be handed one read after
// the start, or it writes u1's old state back over the mark.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestNodeStage_RequestKeepsTheStartsMissingMark(t *testing.T) {
	for _, stateBefore := range []string{k8s.StateWantReplacement, k8s.StateSynced} {
		t.Run(stateBefore, func(t *testing.T) {
			pinStageUUIDPrefixes(t)
			local := stageLocalSlot(stagePartUUID, 1, stateBefore)
			local.UpdatedAt = &metav1.Time{Time: time.Now().Add(-time.Hour)}
			volumeCR := stageZeroingCR(local, stageRemoteSlot(2, k8s.StateSynced, time.Hour))
			volumeCR.Spec.FormattedAt = &metav1.Time{Time: time.Now().Add(-time.Hour)}
			partition := stageLocalPartition("nvme0n1p1", stagePartUUID, stageLinuxRAIDType)
			_, zeroingCalls := patchStageZeroing(t, []*meshstorv1.MeshStorVolume{volumeCR}, []blkid.DeviceInfo{partition})
			patchStageRemoteCopies(t, zeroingCalls, volumeCR)
			var requestCR *meshstorv1.MeshStorVolume

			patches := gomonkey.ApplyFunc(volume.AssembleMDDevice,
				func(_ context.Context, _ *k8s.Client, _ string, _ string, _ string, _ string, _ []blkid.DeviceInfo, _ []blkid.DeviceInfo) (string, error) {
					volumeCR.Status.Partitions[0].State = k8s.StateMissing
					volumeCR.Status.Partitions[0].UpdatedAt = &metav1.Time{Time: time.Now()}

					return stageRemoteMDDevice, nil
				})
			patches.ApplyMethodFunc(&k8s.Client{}, "RequestVolumePartitions",
				func(_ context.Context, handed *meshstorv1.MeshStorVolume, _ string, _ []string, _ []blkid.DeviceInfo, _ int, _ int) (int, error) {
					requestCR = handed

					return 0, nil
				})
			t.Cleanup(patches.Reset)

			server := &nodeServer{k8sClient: &k8s.Client{}, nodeID: stageNodeID}
			_, err := server.NodeStageVolume(context.Background(), stageZeroingRequest(t, "1"))
			if err != nil {
				t.Fatalf("stage failed: %v", err)
			}
			if requestCR == nil {
				t.Fatal("RequestVolumePartitions was not called")
			}
			entry := requestCR.Status.Partitions[0]
			if entry.PartitionUUID != stagePartUUID || entry.State != k8s.StateMissing {
				t.Fatalf("RequestVolumePartitions was handed u1's entry as %s (%s), want Missing: the start's mark", entry.State, entry.PartitionUUID)
			}
		})
	}
}
