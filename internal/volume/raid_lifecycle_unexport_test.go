// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume //nolint:testpackage // patches unexported collaborators

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/internal/nvmeof"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

const uuidOtherVolume = "77777701-aaaa-4111-8222-000000000001"

var errNamespaceStays = errors.New("configfs: rmdir refused")

// exportToPreviousOwner builds an nvmet tree in which this node exports the
// partitions to the previous owner, and returns a function that lists the
// partitions the tree exports now.
func exportToPreviousOwner(t *testing.T, partitionUUIDs ...string) func() []string {
	t.Helper()
	savedRoot := nvmeof.TargetRootPath
	nvmeof.TargetRootPath = t.TempDir()
	t.Cleanup(func() { nvmeof.TargetRootPath = savedRoot })
	for _, partitionUUID := range partitionUUIDs {
		namespacePath := filepath.Join(nvmeof.TargetRootPath, "subsystems", "nqn.2025-12.io.meshstor:tcp:node-this:node-previous", "namespaces", partitionUUID)
		err := os.MkdirAll(namespacePath, 0o750)
		if err != nil {
			t.Fatal(err)
		}
		err = os.WriteFile(filepath.Join(namespacePath, "device_path"), []byte("/dev/disk/by-partuuid/"+partitionUUID+"\n"), 0o600)
		if err != nil {
			t.Fatal(err)
		}
	}

	return func() []string {
		exported := []string{}
		for _, partitionUUID := range partitionUUIDs {
			found, err := nvmeof.IsPartitionExported(partitionUUID)
			if err != nil {
				t.Fatal(err)
			}
			if found {
				exported = append(exported, partitionUUID)
			}
		}

		return exported
	}
}

// NodePublishVolume can take a volume over from a node that still writes, and
// it owns the volume already when kubelet repeats the call. Either way none of
// this node's partitions may still be exported when its md array starts, also
// not one the assembly leaves out: the add right after it takes that one. The
// exports of other volumes stay.
//
//nolint:paralleltest,funlen // gomonkey rewrites process-global symbols; a table of three starts
func TestReassembleMDDevice_UnexportsLocalPartitionsBeforeTheAssembly(t *testing.T) {
	first := candidateWithUUID(uuidA)
	second := candidateWithUUID(uuidC)
	second.Name = testPartition1n1
	remote := candidateWithUUID(uuidB)
	remote.Name = "nvme2n1"
	cutCopy := activeMember(1, 1)
	cutCopy.RecoveryOffset = true
	cases := []struct {
		name            string
		stripeWidth     int
		localPartitions []blkid.DeviceInfo
		connected       []blkid.DeviceInfo
		firstReading    blkid.MDSuperblock
		wantArgv        []string
	}{
		{
			name: "stripeWidth 1", stripeWidth: 1, localPartitions: []blkid.DeviceInfo{first},
			firstReading: activeMember(1, 1), wantArgv: []string{"/dev/nvme0n1p1"},
		},
		{
			name: "stripeWidth 2", stripeWidth: 2, localPartitions: []blkid.DeviceInfo{first, second},
			firstReading: activeMember(1, 2), wantArgv: []string{"/dev/nvme0n1p1", "/dev/nvme1n1p1"},
		},
		{
			name: "left out of the assembly", stripeWidth: 1, localPartitions: []blkid.DeviceInfo{first}, connected: []blkid.DeviceInfo{remote},
			firstReading: cutCopy, wantArgv: []string{"/dev/nvme2n1"},
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			volumeCR := gateVolumeCR(1, 1)
			volumeCR.Spec.StripeWidth = testCase.stripeWidth
			if testCase.stripeWidth > 1 {
				volumeCR.Status.Partitions[1] = meshstorv1.MeshStorVolumePartition{
					NodeID: "node-this", NVMEoFNamespaceID: 2, State: k8s.StateSynced,
					PartitionUUID: uuidC, Column: ptrInt(2), Generation: ptr64(1),
				}
			}
			record := patchChokepoint(t, volumeCR, nil, nil)
			record.readings[uuidA] = testCase.firstReading
			record.readings[uuidB] = activeMember(1, 1)
			record.readings[uuidC] = activeMember(2, 2)
			exported := []string{uuidOtherVolume}
			for _, partition := range testCase.localPartitions {
				exported = append(exported, partition.PartitionUUID)
			}
			exportedNow := exportToPreviousOwner(t, exported...)

			var argv, exportedAtStart []string
			patches := patchSelfHealScan(testCase.localPartitions, testCase.connected)
			patches.ApplyFunc(mdraid.Assemble, func(_ context.Context, _ string, paths []string, _ bool) error {
				argv, exportedAtStart = slices.Clone(paths), exportedNow()

				return nil
			})
			t.Cleanup(patches.Reset)

			_, err := ReassembleMDDevice(context.Background(), &k8s.Client{}, "node-this", volumeCR.Name, testAuthenticationSecret, PartitionConnectionTimeout)
			if err != nil {
				t.Fatalf("self-heal errored: %v", err)
			}
			if !slices.Equal(argv, testCase.wantArgv) {
				t.Fatalf("assemble argv = %v, want %v", argv, testCase.wantArgv)
			}
			if !slices.Equal(exportedAtStart, []string{uuidOtherVolume}) {
				t.Fatalf("exported when the md array started = %v, want only %s of the other volume: the previous owner can still write this node's partitions", exportedAtStart, uuidOtherVolume)
			}
		})
	}
}

// An export that cannot be removed may still carry the previous owner's
// writes: the self-heal starts nothing and answers Unavailable, so kubelet
// repeats the call.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestReassembleMDDevice_FailsClosedWhenALocalPartitionStaysExported(t *testing.T) {
	volumeCR := gateVolumeCR(1, 1)
	record := patchChokepoint(t, volumeCR, nil, nil)
	patches := patchSelfHealScan([]blkid.DeviceInfo{candidateWithUUID(uuidA)}, nil)
	patches.ApplyFunc(nvmeof.RemoveNamespaceByPartitionUUID, func(string) (bool, error) { return false, errNamespaceStays })
	t.Cleanup(patches.Reset)

	_, err := ReassembleMDDevice(context.Background(), &k8s.Client{}, "node-this", volumeCR.Name, testAuthenticationSecret, PartitionConnectionTimeout)
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("err = %v, want codes.Unavailable", err)
	}
	if record.assembled {
		t.Fatal("the md array was started on a partition that is still exported")
	}
}

// patchSelfHealScan stubs what the self-heal finds: this node's partitions of
// the volume and the remote ones that connect.
func patchSelfHealScan(localPartitions []blkid.DeviceInfo, connected []blkid.DeviceInfo) *gomonkey.Patches {
	patches := gomonkey.ApplyFunc(nodeinfo.ListNodes,
		func(_ context.Context, _ *k8s.Client, _ string) (map[string]nodeinfo.NodeInfo, error) {
			return map[string]nodeinfo.NodeInfo{}, nil
		})
	patches.ApplyFunc(ConnectRemotePartitions,
		func(_ context.Context, _ []meshstorv1.MeshStorVolume, _ string, _ map[string]nodeinfo.NodeInfo, _ nvmeof.AuthenticationKeys) ([]blkid.DeviceInfo, []blkid.DeviceInfo, error) {
			return nil, connected, nil
		})
	patches.ApplyFunc(volumeid.FindPartitionsByVolumeID,
		func(_ context.Context, _ string) ([]blkid.DeviceInfo, error) {
			return slices.Clone(localPartitions), nil
		})
	patches.ApplyFunc(time.Sleep, func(_ time.Duration) {})

	return patches
}
