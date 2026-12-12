// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package csidriver //nolint:testpackage // it patch internal functions

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/kubernetes-csi/csi-test/v5/pkg/sanity"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/internal/volume"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/test/testdevice"
	"github.com/meshstor/meshstor-csi/test/testenv"
)

const (
	testNodeID    = "test-node-id"
	testDeviceEnv = "TEST_DEVICE"
)

//nolint:paralleltest,funlen // I don't see a way to simplify this test
func TestSanity(t *testing.T) {
	// Fast-skip if no loop device — avoids spinning up envtest for nothing.
	if os.Getenv(testDeviceEnv) == "" {
		t.Skipf("set %s to a block device name or path (e.g. /dev/loop777) to run this test", testDeviceEnv)
	}
	deviceEnv := filepath.Base(os.Getenv(testDeviceEnv))
	testdevice.LockDevice(t, deviceEnv)
	mdDeviceName := testdevice.MDDeviceName(t, "md")

	// Prepare constants to avoid interference with real workload
	nodeinfo.AllowedDeviceTypes = []string{blkid.TypeLoop}
	volumeid.PartitionPrefix = "887777"
	volumeid.MDPrefix = "88777801-"
	volumeid.FSPrefix = "88777901-"

	patches := gomonkey.NewPatches()
	// force only one replica of the volume
	patches.ApplyFunc(k8s.ParseVolumeContextValue, func(map[string]string, string) (int, error) { return 1, nil })
	// force the volume sector size to match the loop device's logical_block_size
	// so the strict sector-size selection filter keeps it. Without this the
	// default (4096) would exclude a 512-sector loop device, leaving NodeStage
	// with no local partition ("not enough nodes to request partitions").
	loopSectorSize := blkid.GetDeviceLogicalSectorSize(deviceEnv)
	patches.ApplyFunc(k8s.ParseSectorSize, func(map[string]string) (uint16, error) { return loopSectorSize, nil })
	// turn the option on: a stable_writes the real md array refuses fails the stage
	patches.ApplyFunc(k8s.ParseStableWrites, func(map[string]string) (bool, error) { return true, nil })
	// force the test's own md array name; the matching ResolveSubsystem patch
	// below keeps the mdadm --subsys flag consistent with the md prefix even on
	// dev machines where /proc/msstat is present (ms kernel module loaded).
	patches.ApplyFunc(mdraid.CalculateNextDeviceName, func(string) string { return mdDeviceName })
	patches.ApplyFunc(mdraid.ResolveSubsystem, func(string, string) (string, error) { return "md", nil })
	// force valid volume ID
	patches.ApplyFunc(volumeid.IsValidVolumeID, func(volumeID string) bool { return true }) //nolint:revive // volumeID is not used, but we need to keep signature same
	// force valid volume ID suffix
	patches.ApplyFunc(volumeid.GetVolumeIDSuffix, func(volumeID string, offset int, end int) string {
		hash := fmt.Sprintf("%x", sha256.Sum256([]byte(volumeID)))
		newVolumeID := "pvc-" +
			hash[0:8] + "-" +
			hash[8:12] + "-" +
			hash[12:16] + "-" +
			hash[16:20] + "-" +
			hash[20:32]

		return newVolumeID[offset:end]
	})
	// make the partitions smaller
	patches.ApplyFunc(k8s.GetPartitionCapacityBytes, func(*meshstorv1.MeshStorVolume) (uint64, error) { return uint64(512 * 1024 * 1024), nil })
	// force pod to be managed
	patches.ApplyFunc(k8s.IsPodManaged, func(*corev1.Pod) bool { return true })
	patches.ApplyMethodFunc(&k8s.Client{}, "IsPodManagedByVolumeID", func(context.Context, string, string) (bool, error) { return true, nil })
	// csi-test generates volume names with uppercase hex via PseudoUUID.
	// The real apiserver enforces RFC 1123 subdomain (lowercase only) for
	// CR names, so lowercase sanity-generated names before they reach the
	// driver. In production, PVC names are always lowercase, so this path
	// is never exercised; it's test-only. The names carry the test device:
	// the driver finds a volume's partitions on every disk of the host, so a
	// checkout testing on another TEST_DEVICE at the same time must not make
	// partitions of the same volume names.
	patches.ApplyFunc(sanity.UniqueString, func(prefix string) string {
		return strings.ToLower(prefix + "-" + deviceEnv + "-12345678")
	})
	patches.ApplyFunc(sanity.UniqueStringWithLength, func(prefix string, length int) string {
		str := strings.ToLower(prefix + "-" + deviceEnv + "-12345678")
		if len(str) > length {
			return str[:length]
		}

		return str + strings.Repeat("a", length-len(str))
	})
	t.Cleanup(patches.Reset)

	// Prepare K8s objects
	nodeDeviceCR := &meshstorv1.MeshStorNodeDevice{
		ObjectMeta: metav1.ObjectMeta{
			Name: testNodeID + "-" + deviceEnv,
		},
		Spec: meshstorv1.MeshStorNodeDeviceSpec{
			Device:     deviceEnv,
			Node:       testNodeID,
			SectorSize: loopSectorSize,
		},
		Status: meshstorv1.MeshStorNodeDeviceStatus{
			BiggestUsableFreeSpace: resource.MustParse("11Gi"),
		},
	}
	nodeCR := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: testNodeID,
			Labels: map[string]string{
				k8s.SelectedBlockDevicesLabelKey: deviceEnv,
			},
			Annotations: map[string]string{
				k8s.AddressTCPLabelKey: "127.0.0.1",
			},
		},
		Status: corev1.NodeStatus{
			Conditions: []corev1.NodeCondition{
				{
					Type:   corev1.NodeReady,
					Status: corev1.ConditionTrue,
				},
			},
		},
	}

	// Create a temporary directory for the socket
	tempDirAbsolutePath, err := filepath.Abs(t.TempDir())
	if err != nil {
		t.Fatalf("failed to get absolute temp directory path: %v", err)
	}
	socketPath := filepath.Join(tempDirAbsolutePath, "csi.sock")
	endpoint := "unix://" + socketPath

	// Boot envtest so sanity exercises real apiserver semantics
	// (SSA field managers, list-map merges, CRD validation).
	cli := testenv.Start(t)

	// Controller-only sanity never stages a volume, so its CRs carry no
	// partitions and DeleteVolume deletes them directly in one call. Should a
	// partitioned CR ever reach the cascade, production marks the partitions
	// Deleting and waits for the per-node reconciler; sanity has no reconciler,
	// so we patch the cascade to remove the partitions and the CR synchronously.
	patches.ApplyMethodFunc(&k8s.Client{}, "RequestVolumeAllPartitionsDeletion", func(ctx context.Context, volumeCR *meshstorv1.MeshStorVolume) error {
		localPartitions, err := volumeid.FindPartitionsByVolumeID(ctx, volumeCR.Name)
		if err != nil {
			return err
		}
		for index := range localPartitions {
			err := volume.RemoveLocalPartition(ctx, &localPartitions[index], "", volumeCR)
			if err != nil {
				return err
			}
		}

		return cli.Delete(ctx, volumeCR)
	})

	err = cli.Create(context.Background(), nodeCR)
	if err != nil {
		t.Fatalf("create node CR: %v", err)
	}
	err = cli.Create(context.Background(), nodeDeviceCR)
	if err != nil {
		t.Fatalf("create node device CR: %v", err)
	}
	// Status is stripped on Create; populate BiggestUsableFreeSpace explicitly.
	nodeDeviceCR.Status.BiggestUsableFreeSpace = resource.MustParse("11Gi")
	err = cli.Status().Update(context.Background(), nodeDeviceCR)
	if err != nil {
		t.Fatalf("set node device status: %v", err)
	}

	// Start the driver
	// The envtest apiserver has only its system namespaces, so the Probe's Secret ensure targets "default".
	authenticationSecret := types.NamespacedName{Namespace: metav1.NamespaceDefault, Name: "test-nvmeof-auth"}
	driver := NewDriver(endpoint, testNodeID, "controller", authenticationSecret)
	driver.k8sClient = k8s.NewClient(cli)
	_, err = driver.k8sClient.EnsureNVMeoFAuthenticationSecret(context.Background(), authenticationSecret)
	if err != nil {
		t.Fatalf("ensure the NVMe-oF authentication Secret: %v", err)
	}
	go func() {
		err := driver.Run()
		if err != nil {
			t.Logf("Driver stopped: %v", err)
		}
	}()
	defer driver.Stop()

	// Configure sanity tests: mount under this test's own directory, not
	// csi-sanity's fixed /tmp/csi-mount and /tmp/csi-staging, which a run on
	// another TEST_DEVICE at the same time would share.
	config := sanity.NewTestConfig()
	config.Address = endpoint
	config.TargetPath = filepath.Join(tempDirAbsolutePath, "csi-mount")
	config.StagingPath = filepath.Join(tempDirAbsolutePath, "csi-staging")

	// Run sanity tests
	sanity.Test(t, config)
}
