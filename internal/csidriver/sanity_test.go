// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package csidriver //nolint:testpackage // it patch internal functions

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/kubernetes-csi/csi-test/v5/pkg/sanity"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8sscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

const (
	testNodeID    = "test-node-id"
	testDeviceEnv = "TEST_DEVICE"
)

//nolint:paralleltest,funlen // I don't see a way to simplify this test
func TestSanity(t *testing.T) {
	// Prepare constants to avoid interference with real workload
	nodeinfo.AllowedDeviceTypes = []string{blkid.TypeLoop}
	volumeid.PartitionPrefix = "87777770-"
	volumeid.MDPrefix = "87777771-"
	volumeid.FSPrefix = "87777772-"

	patches := gomonkey.NewPatches()
	// force only one copy of the volume
	patches.ApplyFunc(k8s.ParseVolumeContextValue, func(map[string]string, string) (int, error) { return 1, nil })
	// force md777 device path
	patches.ApplyFunc(mdraid.CalculateNextDeviceName, func() string { return "md777" })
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
	// make loop777 device smaller
	patches.ApplyFunc(k8s.GetPartitionCapacityBytes, func(*meshstorv1.MeshStorVolume) (uint64, error) { return uint64(512 * 1024 * 1024), nil })
	// force pod to be managed
	patches.ApplyFunc(k8s.IsPodManaged, func(*corev1.Pod) bool { return true })
	patches.ApplyMethodFunc(&k8s.Client{}, "IsPodManagedByVolumeID", func(context.Context, string, string) (bool, error) { return true, nil })
	t.Cleanup(patches.Reset)

	// Prepare K8s objects
	deviceEnv := filepath.Base(os.Getenv(testDeviceEnv))
	if deviceEnv == "" {
		t.Skipf("set %s to a block device name or path (e.g. /dev/loop777) to run this test", testDeviceEnv)
	}
	nodeDeviceCR := &meshstorv1.MeshStorNodeDevice{
		ObjectMeta: metav1.ObjectMeta{
			Name: testNodeID + "-" + deviceEnv,
		},
		Spec: meshstorv1.MeshStorNodeDeviceSpec{
			Device: deviceEnv,
			Node:   testNodeID,
		},
		Status: meshstorv1.MeshStorNodeDeviceStatus{
			BiggestUsableFreeSpace: "10Gi",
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

	// Start the driver
	driver := NewDriver(endpoint, testNodeID, "controller")
	scheme := runtime.NewScheme()
	_ = k8sscheme.AddToScheme(scheme)
	_ = meshstorv1.AddToScheme(scheme)
	driver.k8sClient = k8s.NewClient(fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&meshstorv1.MeshStorVolume{}).
		WithStatusSubresource(&meshstorv1.MeshStorNodeDevice{}).
		WithObjects(nodeCR, nodeDeviceCR).
		Build())
	go func() {
		err := driver.Run()
		if err != nil {
			t.Logf("Driver stopped: %v", err)
		}
	}()
	defer driver.Stop()

	// Configure sanity tests
	config := sanity.NewTestConfig()
	config.Address = endpoint

	// Run sanity tests
	sanity.Test(t, config)
}
