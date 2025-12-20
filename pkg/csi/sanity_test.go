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

package csi //nolint:testpackage // it is proper package name

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/kubernetes-csi/csi-test/v5/pkg/sanity"
)

func TestSanity(t *testing.T) { //nolint:paralleltest // it is only 1sec
	// Create a temporary directory for the socket
	tmpDir := os.TempDir()
	socketPath := filepath.Join(tmpDir, "csi.sock")
	endpoint := "unix://" + socketPath

	// Start the driver
	drv := NewDriver(endpoint, "test-node-id")
	go func() { //nolint:wsl_v5
		err := drv.Run()
		if err != nil {
			t.Logf("Driver stopped: %v", err)
		}
	}()
	defer drv.Stop() //nolint:wsl_v5

	// Configure sanity tests
	config := sanity.NewTestConfig()
	config.Address = endpoint
	config.TargetPath = filepath.Join(tmpDir, "target")
	config.StagingPath = filepath.Join(tmpDir, "staging")

	// Run sanity tests
	sanity.Test(t, config)
}
