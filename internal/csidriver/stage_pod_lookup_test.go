// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package csidriver //nolint:testpackage // it tests internal functions

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/internal/volume"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

var errPodLookup = errors.New("fake pod lookup failure")

// The pod's controller matters only on a node without a full set of local
// partitions: there a lost network breaks the md array, and the driver frees it
// by evicting the pod. A node with a full set stages whatever the lookup says.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestStageLooksUpThePodOnlyWithoutAFullLocalSet(t *testing.T) {
	localPartition := blkid.DeviceInfo{Name: "nvme0n1p1", DeviceType: blkid.TypePartition, PartitionUUID: stagePartUUID}
	tests := []struct {
		name            string
		stripeWidth     int
		localPartitions []blkid.DeviceInfo
		lookupErr       error
		wantCode        codes.Code
		wantMessage     string
	}{
		{"full set, the lookup fails", 1, []blkid.DeviceInfo{localPartition}, errPodLookup, codes.OK, ""},
		{"full set, the pod has no controller", 1, []blkid.DeviceInfo{localPartition}, nil, codes.OK, ""},
		{"no local partition, the lookup fails", 1, nil, errPodLookup, codes.Unavailable, "fake pod lookup failure"},
		{"no local partition, the pod has no controller", 1, nil, nil, codes.Unavailable, "the pod has no managing controller"},
		{"one of two columns, the pod has no controller", 2, []blkid.DeviceInfo{localPartition}, nil, codes.Unavailable, "the pod has no managing controller"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			patchStageCreatePath(t, func(volumeCR *meshstorv1.MeshStorVolume) error {
				volumeCR.Status.Partitions[0].Column = stageColumn(1)

				return nil
			})
			server := &nodeServer{k8sClient: &k8s.Client{}, nodeID: stageNodeID}
			volumeCR, err := server.k8sClient.GetVolume(context.Background(), stageVolumeID)
			if err != nil {
				t.Fatalf("read the stubbed volume CR: %v", err)
			}
			volumeCR.Spec.StripeWidth = test.stripeWidth
			patches := gomonkey.ApplyMethodFunc(&k8s.Client{}, "IsPodManagedByVolumeID",
				func(_ context.Context, _ string, _ string) (bool, error) { return false, test.lookupErr })
			patches.ApplyFunc(volumeid.FindPartitionsByVolumeID,
				func(_ context.Context, _ string) ([]blkid.DeviceInfo, error) { return test.localPartitions, nil })
			patches.ApplyFunc(volume.CreateLocalPartitions,
				func(_ context.Context, _ *meshstorv1.MeshStorVolume, _ nodeinfo.NodeInfo, localPartitions []blkid.DeviceInfo) ([]blkid.DeviceInfo, error) {
					return localPartitions, nil
				})
			t.Cleanup(patches.Reset)

			_, err = server.NodeStageVolume(context.Background(), stageRequest(t))

			if status.Code(err) != test.wantCode {
				t.Fatalf("code = %v (err %v), want %v", status.Code(err), err, test.wantCode)
			}
			if !strings.Contains(status.Convert(err).Message(), test.wantMessage) {
				t.Fatalf("message = %q, want it to hold %q", status.Convert(err).Message(), test.wantMessage)
			}
		})
	}
}
