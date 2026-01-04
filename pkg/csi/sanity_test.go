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
	"os"
	"path/filepath"
	"testing"

	"bou.ke/monkey"
	"github.com/kubernetes-csi/csi-test/v5/pkg/sanity"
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

	// Force volume ID helpers to accept and map our precreated losetup volume.
	monkey.Patch(isValidVolumeID, func(string) bool { return true })
	monkey.Patch(getFilesystemUUID, func(string) string { return "77777777-0000-0000-0000-000000000001" })
	monkey.Patch(getPartitionUUID, func(string) string { return "77777777-1111-0000-0000-000000000001" })
	monkey.Patch(getMDUUID, func(string) string { return "77777777:00000000:00000000:00000000" })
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
