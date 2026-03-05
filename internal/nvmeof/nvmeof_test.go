// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package nvmeof_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meshstor/meshstor-csi/internal/nvmeof"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

func TestParseRemoteNodeIDFromNQN(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name     string
		nqn      string
		expected string
	}{
		{
			name:     "valid_nqn",
			nqn:      "nqn.2025-12.io.meshstor:tcp:source-node:target-node",
			expected: "source-node",
		},
		{
			name:     "too_few_parts",
			nqn:      "nqn.2025-12.io.meshstor:tcp:only-one",
			expected: "",
		},
		{
			name:     "too_many_parts",
			nqn:      "nqn.2025-12.io.meshstor:tcp:source:target:extra",
			expected: "",
		},
		{
			name:     "empty",
			nqn:      "",
			expected: "",
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			actual := nvmeof.ParseRemoteNodeIDFromNQN(testCase.nqn)
			if actual != testCase.expected {
				t.Fatalf("ParseRemoteNodeIDFromNQN=%q, want %q", actual, testCase.expected)
			}
		})
	}
}

//nolint:gosec,paralleltest // paralleltest is flaky because of changing sysfs
func TestListConnectedSubsystems(t *testing.T) {
	// Create temporary directory for sysfs
	tmpDir := t.TempDir()

	// Override SysfsClassNVMEPath
	originalPath := nvmeof.SysfsClassNVMEPath
	nvmeof.SysfsClassNVMEPath = tmpDir
	defer func() { nvmeof.SysfsClassNVMEPath = originalPath }()

	// Create valid subsystem directory
	nvme0Dir := filepath.Join(tmpDir, "nvme0")
	err := os.Mkdir(nvme0Dir, 0o755)
	require.NoError(t, err)
	err = os.WriteFile(filepath.Join(nvme0Dir, "subsysnqn"), []byte(blkid.NVMEoFSubsystemPrefix+":test-subsystem\n"), 0o644)
	require.NoError(t, err)

	// Create unrelated subsystem directory
	nvme1Dir := filepath.Join(tmpDir, "nvme1")
	err = os.Mkdir(nvme1Dir, 0o755)
	require.NoError(t, err)
	err = os.WriteFile(filepath.Join(nvme1Dir, "subsysnqn"), []byte("nqn.2014-08.org.nvmexpress:uuid:ffffffff-ffff-ffff-ffff-ffffffffffff\n"), 0o644)
	require.NoError(t, err)

	// Test listing
	connected, err := nvmeof.ListConnectedSubsystems()
	require.NoError(t, err)
	assert.Len(t, connected, 1)
	assert.Equal(t, "nvme0", connected[blkid.NVMEoFSubsystemPrefix+":test-subsystem"])
}

//nolint:gosec,paralleltest // paralleltest is flaky because of changing sysfs
func TestRescanSubsystem(t *testing.T) {
	// Create temporary directory for sysfs
	tmpDir := t.TempDir()

	// Override SysfsClassNVMEPath
	originalPath := nvmeof.SysfsClassNVMEPath
	nvmeof.SysfsClassNVMEPath = tmpDir
	defer func() { nvmeof.SysfsClassNVMEPath = originalPath }()

	// Create device directory
	deviceName := "nvme0"
	deviceDir := filepath.Join(tmpDir, deviceName)
	err := os.Mkdir(deviceDir, 0o755)
	require.NoError(t, err)

	rescanPath := filepath.Join(deviceDir, "rescan_controller")

	err = nvmeof.RescanSubsystem(deviceName)
	require.NoError(t, err)

	// Verify content
	content, err := os.ReadFile(rescanPath)
	require.NoError(t, err)
	assert.Equal(t, "1", string(content))
}
