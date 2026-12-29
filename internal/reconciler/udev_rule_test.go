// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package reconciler //nolint:testpackage // redirects the unexported udevDataPath

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/internal/nvmeof"
	"github.com/meshstor/meshstor-csi/internal/volume"
	"github.com/meshstor/meshstor-csi/internal/volumelock"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/csilog"
)

// Records as systemd-udevd 255 and 259 write them, cut to the lines that matter.
const (
	udevTestMember = "S:disk/by-diskseq/29\nI:934382\nE:ID_FS_TYPE=linux_raid_member\nE:ID_FS_USAGE=raid\nG:systemd\nV:1\n"
	udevTestRule   = "E:ANACONDA=1\n"
	udevTestEmpty  = "S:disk/by-diskseq/29-part1\nI:934382\nE:ID_PART_ENTRY_SCHEME=gpt\nG:systemd\nV:1\n"

	udevTestPartitionUUID = "77777701-1a2b-495f-ba1e-14a844a4b810"
	udevTestForeignUUID   = "3c1f9e2a-5b6d-4e7f-8a9b-0c1d2e3f4a55"
)

// udevTestPartition is a scanned partition or imported namespace; an imported
// namespace carries its nguid, the UUID of the partition behind it.
func udevTestPartition(name string, majMin string, partitionUUID string) blkid.DeviceInfo {
	return blkid.DeviceInfo{Name: name, MajMin: majMin, PartitionUUID: partitionUUID}
}

// stageUdevRecords points the check at records of its own, keyed by MAJ:MIN,
// and returns the device lists of the errors it logs.
func stageUdevRecords(t *testing.T, records map[string]string) *[][]string {
	t.Helper()

	original := udevDataPath
	udevDataPath = t.TempDir()
	for majMin, record := range records {
		require.NoError(t, os.WriteFile(filepath.Join(udevDataPath, "b"+majMin), []byte(record), 0o600))
	}

	reported := &[][]string{}
	patches := gomonkey.ApplyFunc(csilog.LogErrorS, func(_ context.Context, _ error, _ string, keysAndValues ...any) {
		require.Equal(t, "devices", keysAndValues[0])
		deviceNames, isList := keysAndValues[1].([]string)
		require.True(t, isList)
		*reported = append(*reported, deviceNames)
	})
	t.Cleanup(func() {
		patches.Reset()
		udevDataPath = original
	})

	return reported
}

// reportOnDevices runs the check in a pass of its own over the given scan.
func reportOnDevices(devices ...blkid.DeviceInfo) {
	ctx := devicecache.NewContext(context.Background())
	devicecache.Preload(ctx, devices)
	ReportMissingUdevRule(ctx)
}

//nolint:paralleltest // redirects udevDataPath and patches the logger
func TestReportMissingUdevRule(t *testing.T) {
	for name, test := range map[string]struct {
		device blkid.DeviceInfo
		record string
		want   [][]string
	}{
		"partition, rule missing": {
			udevTestPartition("nvme0n1p1", "259:1", udevTestPartitionUUID), udevTestMember, [][]string{{"nvme0n1p1"}},
		},
		"partition, rule applied": {
			udevTestPartition("nvme0n1p1", "259:1", udevTestPartitionUUID), udevTestRule + udevTestMember, [][]string{},
		},
		"imported namespace, rule missing": {
			udevTestPartition("nvme3n1", "259:1", udevTestPartitionUUID), udevTestMember, [][]string{{"nvme3n1"}},
		},
		// udev does not see the md superblock another node writes into an exported
		// partition: on a node that only exports, this is the record that stays.
		"empty partition, rule missing": {
			udevTestPartition("nvme0n1p1", "259:1", udevTestPartitionUUID), udevTestEmpty, [][]string{{"nvme0n1p1"}},
		},
		"empty partition, rule applied": {
			udevTestPartition("nvme0n1p1", "259:1", udevTestPartitionUUID), udevTestRule + udevTestEmpty, [][]string{},
		},
		"another software's md member": {
			udevTestPartition("nvme0n1p1", "259:1", udevTestForeignUUID), udevTestMember, [][]string{},
		},
		"no record for the device": {
			udevTestPartition("nvme0n1p1", "259:2", udevTestPartitionUUID), udevTestMember, [][]string{},
		},
	} {
		t.Run(name, func(t *testing.T) {
			reported := stageUdevRecords(t, map[string]string{"259:1": test.record})

			reportOnDevices(test.device)

			require.Equal(t, test.want, *reported)
		})
	}
}

// A striped volume has a partition per column on the node: one error names
// them all. Every pass repeats it until the rule applies, without a restart of
// the driver.
//
//nolint:paralleltest // redirects udevDataPath and patches the logger
func TestReportMissingUdevRule_RepeatsEveryPassUntilTheRuleApplies(t *testing.T) {
	reported := stageUdevRecords(t, map[string]string{"259:1": udevTestMember, "259:2": udevTestMember})
	columns := []blkid.DeviceInfo{
		udevTestPartition("nvme0n1p1", "259:1", udevTestPartitionUUID),
		udevTestPartition("nvme1n1p1", "259:2", "77777702-1a2b-495f-ba1e-14a844a4b810"),
	}
	unmarkedNames := []string{"nvme0n1p1", "nvme1n1p1"}

	reportOnDevices(columns...)
	reportOnDevices(columns...)
	require.Equal(t, [][]string{unmarkedNames, unmarkedNames}, *reported)

	for _, majMin := range []string{"259:1", "259:2"} {
		require.NoError(t, os.WriteFile(filepath.Join(udevDataPath, "b"+majMin), []byte(udevTestRule+udevTestMember), 0o600))
	}
	reportOnDevices(columns...)
	require.Len(t, *reported, 2)
}

//nolint:paralleltest // patches package functions
func TestReconcileNodeChecksTheUdevRule(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, meshstorv1.AddToScheme(scheme))
	k8sClient := k8s.NewClient(fake.NewClientBuilder().WithScheme(scheme).Build())

	patches := gomonkey.ApplyFunc(volume.StopMDDevices, func(context.Context, string, *k8s.Client, *volumelock.Map) error {
		return nil
	})
	defer patches.Reset()
	patches.ApplyFunc(nodeinfo.ListNodes, func(context.Context, *k8s.Client, string) (map[string]nodeinfo.NodeInfo, error) {
		return map[string]nodeinfo.NodeInfo{}, nil
	})
	patches.ApplyFunc(nodeinfo.MeasureNetworkLatency, func(context.Context, map[string]nodeinfo.NodeInfo) {})
	checks := 0
	patches.ApplyFunc(ReportMissingUdevRule, func(context.Context) { checks++ })
	// Ends the pass here: the rest of it works on the devices of the test host.
	patches.ApplyMethodFunc(k8sClient, "GetNVMeoFAuthenticationKeys",
		func(context.Context, types.NamespacedName) (nvmeof.AuthenticationKeys, error) {
			panic("end of the pass")
		})

	require.PanicsWithValue(t, "end of the pass", func() {
		ReconcileNode(context.Background(), k8sClient, "node-a", &volumelock.Map{}, types.NamespacedName{})
	})
	require.Equal(t, 1, checks)
}
