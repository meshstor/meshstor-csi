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

	"bou.ke/monkey"
	"github.com/kubernetes-csi/csi-test/v5/pkg/sanity"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/meshstor/meshstor-csi/pkg/blkidprobe"
)

const testNodeID = "test-node-id"

func TestSanity(t *testing.T) { //nolint:paralleltest // it is only 1sec
	// Allow only loop devices for sanity test
	allowedDeviceTypes = []string{blkidprobe.TypeLoop}
	monkey.Patch(getMeshStorNodes, func(context.Context, dynamic.Interface) (map[string][]string, error) {
		return map[string][]string{testNodeID: {"loop777"}}, nil
	})
	// force valid volume ID
	monkey.Patch(isValidVolumeID, func(volumeID string) bool { return true })
	// force valid volume ID suffix
	monkey.Patch(getVolumeIDSuffix, func(volumeID string, offset int, end int) string {
		hash := fmt.Sprintf("%x", sha256.Sum256([]byte(volumeID)))
		newVolumeID := "pvc-" +
			hash[0:8] + "-" +
			hash[8:12] + "-" +
			hash[12:16] + "-" +
			hash[16:20] + "-" +
			hash[20:32]

		return newVolumeID[offset:end]
	})
	monkey.Patch(getVolumeCapacityBytes, func(*unstructured.Unstructured) (uint64, error) { return uint64(1024 * 1024 * 1024), nil })
	t.Cleanup(monkey.UnpatchAll)

	// Create a temporary directory for the socket
	tmpDir := os.TempDir()
	socketPath := filepath.Join(tmpDir, "csi.sock")
	endpoint := "unix://" + socketPath

	// Start the driver
	drv := NewDriver(endpoint, testNodeID)
	drv.kubeClient = dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(),
		map[schema.GroupVersionResource]string{
			meshStorVolumeGVR: "MeshStorVolumeList", // custom CR list kind
			{
				Group:    "",
				Version:  "v1",
				Resource: "nodes",
			}: "NodeList",
		},
	)
	go func() {
		err := drv.Run()
		if err != nil {
			t.Logf("Driver stopped: %v", err)
		}
	}()
	defer drv.Stop()

	// Configure sanity tests
	config := sanity.NewTestConfig()
	config.Address = endpoint

	// Run sanity tests
	sanity.Test(t, config)
}
