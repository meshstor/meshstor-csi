/*
Copyright 2025 Mykola Marzhan.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package csi //nolint:testpackage // it patch internal functions

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/kubernetes-csi/csi-test/v5/pkg/sanity"
	"k8s.io/apimachinery/pkg/runtime"
	k8sscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

const (
	testNodeID    = "test-node-id"
	testDeviceEnv = "TEST_DEVICE"
)

//nolint:paralleltest,funlen // I don't see a way to simplify this test
func TestSanity(t *testing.T) {
	deviceEnv := os.Getenv(testDeviceEnv)
	if deviceEnv == "" {
		t.Skipf("set %s to a block device name or path (e.g. /dev/loop777) to run this test", testDeviceEnv)
	}
	patches := gomonkey.NewPatches()

	// force only one copy of the volume
	patches.ApplyFunc(parseVolumeContextValue, func(map[string]string, string) (int, error) { return 1, nil })
	// run updateNodeDeviceStats to update node device stats before getAvailableCapacityBytesFromNodeDevices
	patches.ApplyFunc(getAvailableCapacityBytesFromNodeDevices, func(ctx context.Context, k8sClient client.Client, numberOfCopies int, drivesPerCopy int) (int64, int64, error) {
		volumeResources, err := listVolumeCRs(ctx, k8sClient)
		if err != nil {
			return 0, 0, err
		}
		err = updateNodeDeviceStats(ctx, k8sClient, testNodeID, volumeResources)
		if err != nil {
			return 0, 0, err
		}

		var availableCapacity int64
		var maximumVolumeSize int64
		var capacityError error
		patches.Origin(func() {
			availableCapacity, maximumVolumeSize, capacityError = getAvailableCapacityBytesFromNodeDevices(ctx, k8sClient, numberOfCopies, drivesPerCopy)
		})

		return availableCapacity, maximumVolumeSize, capacityError
	})
	// Allow only loop devices for sanity test
	allowedDeviceTypes = []string{blkid.TypeLoop}
	patches.ApplyFunc(getMeshStorNodes, func(context.Context, client.Client, string) (map[string][]string, map[string]string, map[string]string, error) {
		return map[string][]string{
				testNodeID: {"loop777"},
			}, map[string]string{
				testNodeID: "127.0.0.1",
			}, map[string]string{}, nil
	})
	// force md777 device path
	patches.ApplyFunc(calculateMDDeviceName, func() string { return "md777" })
	// force valid volume ID
	patches.ApplyFunc(isValidVolumeID, func(volumeID string) bool { return true }) //nolint:revive // volumeID is not used, but we need to keep signature same
	// force valid volume ID suffix
	patches.ApplyFunc(getVolumeIDSuffix, func(volumeID string, offset int, end int) string {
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
	patches.ApplyFunc(getVolumeCapacityBytes, func(*meshstorv1.MeshStorVolume) (uint64, error) { return uint64(512 * 1024 * 1024), nil })
	t.Cleanup(patches.Reset)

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

	driver.k8sClient = fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&meshstorv1.MeshStorVolume{}).
		WithStatusSubresource(&meshstorv1.MeshStorNodeDevice{}).
		Build()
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
