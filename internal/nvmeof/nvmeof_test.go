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

func TestHostQualifiedName(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		nodeID   string
		expected string
	}{
		{"normal_node", "worker-1", blkid.NVMEoFSubsystemPrefix + ":worker-1"},
		{"empty_node", "", ""},
		{"complex_name", "node-with.dots-and_underscores", blkid.NVMEoFSubsystemPrefix + ":node-with.dots-and_underscores"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := nvmeof.HostQualifiedName(tt.nodeID)
			if got != tt.expected {
				t.Fatalf("HostQualifiedName(%q) = %q, want %q", tt.nodeID, got, tt.expected)
			}
		})
	}
}

func TestSubsystemQualifiedName(t *testing.T) {
	t.Parallel()

	got := nvmeof.SubsystemQualifiedName("tcp", "source-node", "target-node")
	expected := blkid.NVMEoFSubsystemPrefix + ":tcp:source-node:target-node"
	if got != expected {
		t.Fatalf("SubsystemQualifiedName() = %q, want %q", got, expected)
	}
}

func TestNicePartitionName(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		partition   blkid.DeviceInfo
		localNodeID string
		expected    string
	}{
		{
			name: "valid_nvmeof_partition",
			partition: blkid.DeviceInfo{
				PartitionUUID:       "abcd-1234",
				NVMEoFQualifiedName: blkid.NVMEoFSubsystemPrefix + ":tcp:remote-node:local-node",
			},
			localNodeID: "local-node",
			expected:    "abcd-1234@remote-node",
		},
		{
			name: "no_nqn_falls_back_to_local",
			partition: blkid.DeviceInfo{
				PartitionUUID: "abcd-1234",
			},
			localNodeID: "local-node",
			expected:    "abcd-1234@local-node",
		},
		{
			name: "invalid_nqn_falls_back_to_local",
			partition: blkid.DeviceInfo{
				PartitionUUID:       "abcd-1234",
				NVMEoFQualifiedName: "invalid:nqn",
			},
			localNodeID: "local-node",
			expected:    "abcd-1234@local-node",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := nvmeof.NicePartitionName(tt.partition, tt.localNodeID)
			if got != tt.expected {
				t.Fatalf("NicePartitionName() = %q, want %q", got, tt.expected)
			}
		})
	}
}

func TestNiceNVMEoFPartitionName(t *testing.T) {
	t.Parallel()

	partition := nvmeof.Partition{
		PartitionUUID: "uuid-1234",
		RemoteNodeID:  "remote-node",
	}
	got := nvmeof.NiceNVMEoFPartitionName(partition)
	if got != "uuid-1234@remote-node" {
		t.Fatalf("NiceNVMEoFPartitionName() = %q, want %q", got, "uuid-1234@remote-node")
	}
}

func TestPortForTransport(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		transport string
		expected  string
	}{
		{"rdma", "rdma", nvmeof.RDMAPort},
		{"tcp", "tcp", nvmeof.TCPPort},
		{"unknown_defaults_to_tcp", "ib", nvmeof.TCPPort},
		{"empty_defaults_to_tcp", "", nvmeof.TCPPort},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := nvmeof.PortForTransport(tt.transport)
			if got != tt.expected {
				t.Fatalf("PortForTransport(%q) = %q, want %q", tt.transport, got, tt.expected)
			}
		})
	}
}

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

//nolint:paralleltest // test modify SysfsClassNVMEPath global
func TestListConnectedSubsystemsWithSymlinks(t *testing.T) {
	// Create temporary directory structure that mirrors real sysfs where
	// /sys/class/nvme/ entries are symlinks to device directories.
	tmpDir := t.TempDir()

	// Override SysfsClassNVMEPath
	originalPath := nvmeof.SysfsClassNVMEPath
	nvmeof.SysfsClassNVMEPath = tmpDir
	defer func() { nvmeof.SysfsClassNVMEPath = originalPath }()

	// Create actual device directories outside the sysfs class path
	// (simulating /sys/devices/.../nvme/nvme0, separate from /sys/class/nvme/)
	devicesDir := t.TempDir()

	deviceDir := filepath.Join(devicesDir, "nvme0")
	err := os.Mkdir(deviceDir, 0o755) //nolint:gosec // test file
	require.NoError(t, err)
	err = os.WriteFile(filepath.Join(deviceDir, "subsysnqn"), []byte(blkid.NVMEoFSubsystemPrefix+":tcp:remote-node:local-node\n"), 0o644) //nolint:gosec // test file
	require.NoError(t, err)

	// Create symlink (simulating /sys/class/nvme/nvme0 -> ../../devices/nvme0)
	err = os.Symlink(deviceDir, filepath.Join(tmpDir, "nvme0"))
	require.NoError(t, err)

	// Create unrelated device directory with symlink
	unrelatedDeviceDir := filepath.Join(devicesDir, "nvme1")
	err = os.Mkdir(unrelatedDeviceDir, 0o755) //nolint:gosec // test file
	require.NoError(t, err)
	err = os.WriteFile(filepath.Join(unrelatedDeviceDir, "subsysnqn"), []byte("nqn.2014-08.org.nvmexpress:uuid:aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee\n"), 0o644) //nolint:gosec // test file
	require.NoError(t, err)
	err = os.Symlink(unrelatedDeviceDir, filepath.Join(tmpDir, "nvme1"))
	require.NoError(t, err)

	// Test listing — symlinks must be followed correctly
	connected, err := nvmeof.ListConnectedSubsystems()
	require.NoError(t, err)
	assert.Len(t, connected, 1)
	assert.Equal(t, "nvme0", connected[blkid.NVMEoFSubsystemPrefix+":tcp:remote-node:local-node"])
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
