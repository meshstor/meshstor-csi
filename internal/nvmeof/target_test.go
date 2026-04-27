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

func setTargetRootPath(t *testing.T, path string) {
	t.Helper()
	original := nvmeof.TargetRootPath
	nvmeof.TargetRootPath = path
	t.Cleanup(func() { nvmeof.TargetRootPath = original })
}

func TestReadConfigValue(t *testing.T) {
	t.Parallel()

	t.Run("reads_and_trims_value", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		path := filepath.Join(dir, "config")
		err := os.WriteFile(path, []byte("  hello world \n"), 0o600)
		require.NoError(t, err)

		val, err := nvmeof.ReadConfigValue(path)
		require.NoError(t, err)
		assert.Equal(t, "hello world", val)
	})

	t.Run("reads_plain_value", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		path := filepath.Join(dir, "config")
		err := os.WriteFile(path, []byte("value"), 0o600)
		require.NoError(t, err)

		val, err := nvmeof.ReadConfigValue(path)
		require.NoError(t, err)
		assert.Equal(t, "value", val)
	})

	t.Run("nonexistent_file_returns_error", func(t *testing.T) {
		t.Parallel()

		_, err := nvmeof.ReadConfigValue("/nonexistent/path")
		assert.Error(t, err)
	})
}

func TestWriteConfigValue(t *testing.T) {
	t.Parallel()

	t.Run("creates_new_file", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		path := filepath.Join(dir, "new_config")

		changed, err := nvmeof.WriteConfigValue(path, "new_value")
		require.NoError(t, err)
		assert.True(t, changed)

		data, err := os.ReadFile(path) //nolint:gosec // test file
		require.NoError(t, err)
		assert.Equal(t, "new_value\n", string(data))
	})

	t.Run("no_change_when_same_value", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		path := filepath.Join(dir, "config")
		err := os.WriteFile(path, []byte("existing\n"), 0o600)
		require.NoError(t, err)

		changed, err := nvmeof.WriteConfigValue(path, "existing")
		require.NoError(t, err)
		assert.False(t, changed)
	})

	t.Run("overwrites_different_value", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		path := filepath.Join(dir, "config")
		err := os.WriteFile(path, []byte("old_value\n"), 0o600)
		require.NoError(t, err)

		changed, err := nvmeof.WriteConfigValue(path, "new_value")
		require.NoError(t, err)
		assert.True(t, changed)

		data, err := os.ReadFile(path) //nolint:gosec // test file
		require.NoError(t, err)
		assert.Equal(t, "new_value\n", string(data))
	})
}

//nolint:funlen // table-driven test with multiple scenarios
func TestEnsureSymlink(t *testing.T) {
	t.Parallel()

	t.Run("creates_new_symlink", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		source := filepath.Join(dir, "source")
		err := os.Mkdir(source, 0o750)
		require.NoError(t, err)

		target := filepath.Join(dir, "link")
		changed, err := nvmeof.EnsureSymlink(source, target)
		require.NoError(t, err)
		assert.True(t, changed)

		dest, err := os.Readlink(target)
		require.NoError(t, err)
		assert.Equal(t, source, dest)
	})

	t.Run("no_change_when_same_target", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		source := filepath.Join(dir, "source")
		err := os.Mkdir(source, 0o750)
		require.NoError(t, err)

		target := filepath.Join(dir, "link")
		err = os.Symlink(source, target)
		require.NoError(t, err)

		changed, err := nvmeof.EnsureSymlink(source, target)
		require.NoError(t, err)
		assert.False(t, changed)
	})

	t.Run("replaces_different_symlink", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		oldSource := filepath.Join(dir, "old_source")
		newSource := filepath.Join(dir, "new_source")
		err := os.Mkdir(oldSource, 0o750)
		require.NoError(t, err)
		err = os.Mkdir(newSource, 0o750)
		require.NoError(t, err)

		target := filepath.Join(dir, "link")
		err = os.Symlink(oldSource, target)
		require.NoError(t, err)

		changed, err := nvmeof.EnsureSymlink(newSource, target)
		require.NoError(t, err)
		assert.True(t, changed)

		dest, err := os.Readlink(target)
		require.NoError(t, err)
		assert.Equal(t, newSource, dest)
	})

	t.Run("error_when_path_is_not_symlink", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		source := filepath.Join(dir, "source")
		err := os.Mkdir(source, 0o750)
		require.NoError(t, err)

		target := filepath.Join(dir, "regular_file")
		err = os.WriteFile(target, []byte("data"), 0o600)
		require.NoError(t, err)

		_, err = nvmeof.EnsureSymlink(source, target)
		assert.ErrorIs(t, err, nvmeof.ErrPathIsNotASymlink)
	})
}

//nolint:paralleltest // tests modify TargetRootPath global
func TestConfigureNamespace(t *testing.T) {
	dir := t.TempDir()
	subsystemPath := filepath.Join(dir, "subsystems", "test-subsystem")
	err := os.MkdirAll(subsystemPath, 0o750)
	require.NoError(t, err)

	partitionUUID := "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	var namespaceID uint32 = 1

	namespacePath, changed, err := nvmeof.ConfigureNamespace(subsystemPath, partitionUUID, namespaceID)
	require.NoError(t, err)
	assert.True(t, changed)
	assert.Contains(t, namespacePath, "namespaces/1")

	// Verify config files
	devicePath, err := nvmeof.ReadConfigValue(filepath.Join(namespacePath, "device_path"))
	require.NoError(t, err)
	assert.Equal(t, "/dev/disk/by-partuuid/"+partitionUUID, devicePath)

	nguid, err := nvmeof.ReadConfigValue(filepath.Join(namespacePath, "device_nguid"))
	require.NoError(t, err)
	assert.Equal(t, partitionUUID, nguid)

	enable, err := nvmeof.ReadConfigValue(filepath.Join(namespacePath, "enable"))
	require.NoError(t, err)
	assert.Equal(t, "1", enable)

	// Second call should be idempotent
	_, changed, err = nvmeof.ConfigureNamespace(subsystemPath, partitionUUID, namespaceID)
	require.NoError(t, err)
	assert.False(t, changed)
}

//nolint:paralleltest // tests modify TargetRootPath global
func TestConfigureHostAccess(t *testing.T) {
	dir := t.TempDir()
	setTargetRootPath(t, dir)

	subsystemPath := filepath.Join(dir, "subsystems", "test-subsystem")
	err := os.MkdirAll(filepath.Join(subsystemPath, "allowed_hosts"), 0o750)
	require.NoError(t, err)

	changed, err := nvmeof.ConfigureHostAccess(subsystemPath, "remote-node")
	require.NoError(t, err)
	assert.True(t, changed)

	// Verify host directory was created
	hostDir := filepath.Join(dir, "hosts", nvmeof.HostQualifiedName("remote-node"))
	_, err = os.Stat(hostDir)
	require.NoError(t, err)

	// Verify attr_allow_any_host
	val, err := nvmeof.ReadConfigValue(filepath.Join(subsystemPath, "attr_allow_any_host"))
	require.NoError(t, err)
	assert.Equal(t, "0", val)

	// Second call should be idempotent
	changed, err = nvmeof.ConfigureHostAccess(subsystemPath, "remote-node")
	require.NoError(t, err)
	assert.False(t, changed)
}

//nolint:paralleltest,funlen // tests modify TargetRootPath global; table-driven test
func TestEnsurePortConfigured(t *testing.T) {
	t.Run("ipv4_tcp", func(t *testing.T) {
		dir := t.TempDir()
		setTargetRootPath(t, dir)

		changed, err := nvmeof.EnsurePortConfigured("1", "192.168.1.100", "tcp")
		require.NoError(t, err)
		assert.True(t, changed)

		portPath := filepath.Join(dir, "ports", "1")

		family, err := nvmeof.ReadConfigValue(filepath.Join(portPath, "addr_adrfam"))
		require.NoError(t, err)
		assert.Equal(t, "ipv4", family)

		addr, err := nvmeof.ReadConfigValue(filepath.Join(portPath, "addr_traddr"))
		require.NoError(t, err)
		assert.Equal(t, "192.168.1.100", addr)

		trtype, err := nvmeof.ReadConfigValue(filepath.Join(portPath, "addr_trtype"))
		require.NoError(t, err)
		assert.Equal(t, "tcp", trtype)

		port, err := nvmeof.ReadConfigValue(filepath.Join(portPath, "addr_trsvcid"))
		require.NoError(t, err)
		assert.Equal(t, nvmeof.TCPPort, port)
	})

	t.Run("ipv6_rdma", func(t *testing.T) {
		dir := t.TempDir()
		setTargetRootPath(t, dir)

		changed, err := nvmeof.EnsurePortConfigured("2", "fe80::1", "rdma")
		require.NoError(t, err)
		assert.True(t, changed)

		portPath := filepath.Join(dir, "ports", "2")

		family, err := nvmeof.ReadConfigValue(filepath.Join(portPath, "addr_adrfam"))
		require.NoError(t, err)
		assert.Equal(t, "ipv6", family)

		port, err := nvmeof.ReadConfigValue(filepath.Join(portPath, "addr_trsvcid"))
		require.NoError(t, err)
		assert.Equal(t, nvmeof.RDMAPort, port)
	})

	t.Run("invalid_address", func(t *testing.T) {
		dir := t.TempDir()
		setTargetRootPath(t, dir)

		_, err := nvmeof.EnsurePortConfigured("3", "not-an-ip", "tcp")
		assert.ErrorIs(t, err, nvmeof.ErrAddressFamilyNotFound)
	})

	t.Run("idempotent", func(t *testing.T) {
		dir := t.TempDir()
		setTargetRootPath(t, dir)

		_, err := nvmeof.EnsurePortConfigured("1", "10.0.0.1", "tcp")
		require.NoError(t, err)

		changed, err := nvmeof.EnsurePortConfigured("1", "10.0.0.1", "tcp")
		require.NoError(t, err)
		assert.False(t, changed)
	})
}

//nolint:paralleltest // tests modify TargetRootPath global
func TestGetConfiguredPortsMap(t *testing.T) {
	t.Run("empty_ports_dir", func(t *testing.T) {
		dir := t.TempDir()
		setTargetRootPath(t, dir)

		portsDir := filepath.Join(dir, "ports")
		err := os.MkdirAll(portsDir, 0o750)
		require.NoError(t, err)

		portsMap, maxPort, err := nvmeof.GetConfiguredPortsMap()
		require.NoError(t, err)
		assert.Empty(t, portsMap)
		assert.Equal(t, 7000, maxPort)
	})

	t.Run("multiple_ports", func(t *testing.T) {
		dir := t.TempDir()
		setTargetRootPath(t, dir)

		// Create port 7001
		port1Path := filepath.Join(dir, "ports", "7001")
		err := os.MkdirAll(port1Path, 0o750)
		require.NoError(t, err)
		err = os.WriteFile(filepath.Join(port1Path, "addr_trsvcid"), []byte("4420\n"), 0o600)
		require.NoError(t, err)
		err = os.WriteFile(filepath.Join(port1Path, "addr_traddr"), []byte("10.0.0.1\n"), 0o600)
		require.NoError(t, err)

		// Create port 7002
		port2Path := filepath.Join(dir, "ports", "7002")
		err = os.MkdirAll(port2Path, 0o750)
		require.NoError(t, err)
		err = os.WriteFile(filepath.Join(port2Path, "addr_trsvcid"), []byte("4421\n"), 0o600)
		require.NoError(t, err)
		err = os.WriteFile(filepath.Join(port2Path, "addr_traddr"), []byte("10.0.0.2\n"), 0o600)
		require.NoError(t, err)

		portsMap, maxPort, err := nvmeof.GetConfiguredPortsMap()
		require.NoError(t, err)

		assert.Equal(t, "7001", portsMap["10.0.0.1:4420"])
		assert.Equal(t, "7002", portsMap["10.0.0.2:4421"])
		assert.Equal(t, 7002, maxPort)
	})
}

//nolint:paralleltest // tests modify TargetRootPath global
func TestConfigurePartitionExport(t *testing.T) {
	t.Run("empty_partition_uuid", func(t *testing.T) {
		partition := nvmeof.Partition{PartitionUUID: "", RemoteNodeID: "node"}
		_, _, err := nvmeof.ConfigurePartitionExport(partition, nil, "local")
		assert.ErrorIs(t, err, nvmeof.ErrPartitionUUIDEmpty)
	})

	t.Run("empty_remote_node_id", func(t *testing.T) {
		partition := nvmeof.Partition{PartitionUUID: "uuid", RemoteNodeID: ""}
		_, _, err := nvmeof.ConfigurePartitionExport(partition, nil, "local")
		assert.ErrorIs(t, err, nvmeof.ErrRemoteNodeIDEmpty)
	})

	t.Run("full_export_configuration", func(t *testing.T) {
		dir := t.TempDir()
		setTargetRootPath(t, dir)

		// Pre-create port directories with subsystems subdirs
		port1Path := filepath.Join(dir, "ports", "7001", "subsystems")
		err := os.MkdirAll(port1Path, 0o750)
		require.NoError(t, err)

		// Pre-create allowed_hosts directory in the subsystem path.
		// In real configfs, the kernel creates this automatically when
		// the subsystem directory is created.
		subsystemNQN := blkid.NVMEoFSubsystemPrefix + ":tcp:local-node:remote-node"
		subsystemPath := filepath.Join(dir, "subsystems", subsystemNQN)
		err = os.MkdirAll(filepath.Join(subsystemPath, "allowed_hosts"), 0o750)
		require.NoError(t, err)

		partition := nvmeof.Partition{
			PartitionUUID:     "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee",
			RemoteNodeID:      "remote-node",
			NVMEoFNamespaceID: 1,
			NVMEoFTransport:   "tcp",
		}

		namespacePath, changed, err := nvmeof.ConfigurePartitionExport(partition, []string{"7001"}, "local-node")
		require.NoError(t, err)
		assert.True(t, changed)
		assert.NotEmpty(t, namespacePath)

		// Second call should be idempotent
		_, changed, err = nvmeof.ConfigurePartitionExport(partition, []string{"7001"}, "local-node")
		require.NoError(t, err)
		assert.False(t, changed)
	})
}

//nolint:paralleltest // tests modify TargetRootPath global
func TestReenablePartitionExport(t *testing.T) {
	t.Run("reenables_namespace", func(t *testing.T) {
		dir := t.TempDir()
		setTargetRootPath(t, dir)

		partition := nvmeof.Partition{
			PartitionUUID:     "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee",
			RemoteNodeID:      "remote-node",
			NVMEoFNamespaceID: 1,
			NVMEoFTransport:   "tcp",
		}

		// Pre-create the namespace directory with enable file set to "1"
		subsystemNQN := blkid.NVMEoFSubsystemPrefix + ":tcp:local-node:remote-node"
		namespacePath := filepath.Join(dir, "subsystems", subsystemNQN, "namespaces", "1")
		err := os.MkdirAll(namespacePath, 0o750)
		require.NoError(t, err)
		err = os.WriteFile(filepath.Join(namespacePath, "enable"), []byte("1\n"), 0o600)
		require.NoError(t, err)

		err = nvmeof.ReenablePartitionExport(partition, "local-node")
		require.NoError(t, err)

		// Verify final state is enabled
		val, err := nvmeof.ReadConfigValue(filepath.Join(namespacePath, "enable"))
		require.NoError(t, err)
		assert.Equal(t, "1", val)
	})

	t.Run("namespace_not_found", func(t *testing.T) {
		dir := t.TempDir()
		setTargetRootPath(t, dir)

		partition := nvmeof.Partition{
			PartitionUUID:     "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee",
			RemoteNodeID:      "remote-node",
			NVMEoFNamespaceID: 1,
			NVMEoFTransport:   "tcp",
		}

		err := nvmeof.ReenablePartitionExport(partition, "local-node")
		assert.ErrorIs(t, err, nvmeof.ErrWriteConfigValue)
	})
}

//nolint:paralleltest // tests modify TargetRootPath global
func TestRemoveNamespaceByPartitionUUID(t *testing.T) {
	t.Run("removes_matching_namespace", func(t *testing.T) {
		tmpDir := t.TempDir()
		setTargetRootPath(t, tmpDir)

		const seedUUID = "77777770-aaaa-bbbb-cccc-deadbeef0000"
		nsPath := filepath.Join(tmpDir, "subsystems", "test-subsys", "namespaces", "1")
		require.NoError(t, os.MkdirAll(nsPath, 0o750))
		require.NoError(t, os.WriteFile(
			filepath.Join(nsPath, "device_path"),
			[]byte("/dev/disk/by-partuuid/"+seedUUID+"\n"),
			0o600,
		))

		removed, err := nvmeof.RemoveNamespaceByPartitionUUID(seedUUID)
		require.NoError(t, err)
		assert.True(t, removed, "expected matching namespace to be removed")

		_, statErr := os.Stat(nsPath)
		assert.True(t, os.IsNotExist(statErr), "namespace dir should be gone, statErr=%v", statErr)
	})

	t.Run("noop_for_unknown_uuid", func(t *testing.T) {
		tmpDir := t.TempDir()
		setTargetRootPath(t, tmpDir)

		const seedUUID = "77777770-aaaa-bbbb-cccc-deadbeef0000"
		nsPath := filepath.Join(tmpDir, "subsystems", "test-subsys", "namespaces", "1")
		require.NoError(t, os.MkdirAll(nsPath, 0o750))
		require.NoError(t, os.WriteFile(
			filepath.Join(nsPath, "device_path"),
			[]byte("/dev/disk/by-partuuid/"+seedUUID+"\n"),
			0o600,
		))

		removed, err := nvmeof.RemoveNamespaceByPartitionUUID("00000000-0000-0000-0000-000000000000")
		require.NoError(t, err)
		assert.False(t, removed, "no namespace should be removed for unknown UUID")

		_, statErr := os.Stat(nsPath)
		assert.NoError(t, statErr, "untouched namespace dir must still exist")
	})

	t.Run("missing_subsystems_dir_is_noop", func(t *testing.T) {
		tmpDir := t.TempDir()
		setTargetRootPath(t, filepath.Join(tmpDir, "does-not-exist"))

		removed, err := nvmeof.RemoveNamespaceByPartitionUUID("77777770-aaaa-bbbb-cccc-deadbeef0000")
		require.NoError(t, err)
		assert.False(t, removed)
	})

	t.Run("empty_uuid_is_error", func(t *testing.T) {
		removed, err := nvmeof.RemoveNamespaceByPartitionUUID("")
		assert.False(t, removed)
		assert.ErrorIs(t, err, nvmeof.ErrPartitionUUIDEmpty)
	})
}
