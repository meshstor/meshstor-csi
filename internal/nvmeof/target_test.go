// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package nvmeof_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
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

// validKeys returns a fresh key pair, as the authentication Secret holds it.
func validKeys(t *testing.T) nvmeof.AuthenticationKeys {
	t.Helper()

	return nvmeof.AuthenticationKeys{HostKey: generateAuthenticationKey(t), ControllerKey: generateAuthenticationKey(t)}
}

// fakeHostEntry creates hosts/<hostNQN> with its four DH-HMAC-CHAP attributes
// as configfs creates them, empty and mode 0644: configfs grows them on mkdir
// when the kernel has CONFIG_NVME_TARGET_AUTH, a temp dir does not.
func fakeHostEntry(t *testing.T, root string, hostNQN string) string {
	t.Helper()
	hostPath := filepath.Join(root, "hosts", hostNQN)
	require.NoError(t, os.MkdirAll(hostPath, 0o750))
	for _, attribute := range []string{"dhchap_key", "dhchap_ctrl_key", "dhchap_hash", "dhchap_dhgroup"} {
		attributePath := filepath.Join(hostPath, attribute)
		require.NoError(t, os.WriteFile(attributePath, nil, 0o600))
		// Set the mode explicitly: the umask may have narrowed the create mode.
		require.NoError(t, os.Chmod(attributePath, 0o644)) //nolint:gosec // the configfs default the driver must narrow
	}

	return hostPath
}

// makeHostEntryStale gives a host entry what a previous rotation or a manual
// edit leaves behind: other keys, another hash and DH group, and key
// attributes readable by every user.
func makeHostEntryStale(t *testing.T, hostPath string) {
	t.Helper()
	staleKeys := validKeys(t)
	staleValues := map[string]string{
		"dhchap_key":      staleKeys.HostKey,
		"dhchap_ctrl_key": staleKeys.ControllerKey,
		"dhchap_hash":     "hmac(sha512)",
		"dhchap_dhgroup":  "null",
	}
	for attribute, value := range staleValues {
		attributePath := filepath.Join(hostPath, attribute)
		require.NoError(t, os.WriteFile(attributePath, []byte(value+"\n"), 0o600))
		require.NoError(t, os.Chmod(attributePath, 0o644)) //nolint:gosec // the configfs default the driver must narrow
	}
}

// assertConfigValue fails the test unless the config file at path reads back want.
func assertConfigValue(t *testing.T, path string, want string) {
	t.Helper()
	value, err := nvmeof.ReadConfigValue(path)
	require.NoError(t, err)
	assert.Equal(t, want, value, path)
}

// assertKeyedHostEntry fails the test unless the host entry holds the keys,
// the required hash and DH group, and key attributes readable by root only.
func assertKeyedHostEntry(t *testing.T, hostPath string, keys nvmeof.AuthenticationKeys) {
	t.Helper()
	assertConfigValue(t, filepath.Join(hostPath, "dhchap_hash"), "hmac(sha256)")
	assertConfigValue(t, filepath.Join(hostPath, "dhchap_dhgroup"), "ffdhe3072")
	assertConfigValue(t, filepath.Join(hostPath, "dhchap_key"), keys.HostKey)
	assertConfigValue(t, filepath.Join(hostPath, "dhchap_ctrl_key"), keys.ControllerKey)
	for _, attribute := range []string{"dhchap_key", "dhchap_ctrl_key"} {
		info, err := os.Stat(filepath.Join(hostPath, attribute))
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm(), attribute)
	}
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

//nolint:paralleltest,funlen // tests modify TargetRootPath global; one scenario per subtest
func TestConfigureHostAccess(t *testing.T) {
	dir := t.TempDir()
	setTargetRootPath(t, dir)
	keys := validKeys(t)
	hostNQN := nvmeof.HostQualifiedName("remote-node")

	subsystemPath := filepath.Join(dir, "subsystems", "test-subsystem")
	err := os.MkdirAll(filepath.Join(subsystemPath, "allowed_hosts"), 0o750)
	require.NoError(t, err)
	hostPath := fakeHostEntry(t, dir, hostNQN)

	changed, err := nvmeof.ConfigureHostAccess(subsystemPath, "remote-node", keys)
	require.NoError(t, err)
	assert.True(t, changed)

	assertConfigValue(t, filepath.Join(subsystemPath, "attr_allow_any_host"), "0")
	assertKeyedHostEntry(t, hostPath, keys)
	linkTarget, err := os.Readlink(filepath.Join(subsystemPath, "allowed_hosts", hostNQN))
	require.NoError(t, err)
	assert.Equal(t, hostPath, linkTarget)

	// Second call should be idempotent
	changed, err = nvmeof.ConfigureHostAccess(subsystemPath, "remote-node", keys)
	require.NoError(t, err)
	assert.False(t, changed)

	t.Run("zero keys", func(t *testing.T) {
		dir := t.TempDir()
		setTargetRootPath(t, dir)
		subsystemPath := filepath.Join(dir, "subsystems", "test-subsystem")
		require.NoError(t, os.MkdirAll(filepath.Join(subsystemPath, "allowed_hosts"), 0o750))
		fakeHostEntry(t, dir, hostNQN)

		_, err := nvmeof.ConfigureHostAccess(subsystemPath, "remote-node", nvmeof.AuthenticationKeys{})
		require.ErrorIs(t, err, nvmeof.ErrAuthenticationKeysRequired)
		assert.NoFileExists(t, filepath.Join(subsystemPath, "allowed_hosts", hostNQN))
		assert.NoFileExists(t, filepath.Join(subsystemPath, "attr_allow_any_host"))
	})

	t.Run("kernel without target auth", func(t *testing.T) {
		dir := t.TempDir()
		setTargetRootPath(t, dir)
		subsystemPath := filepath.Join(dir, "subsystems", "test-subsystem")
		require.NoError(t, os.MkdirAll(filepath.Join(subsystemPath, "allowed_hosts"), 0o750))

		_, err := nvmeof.ConfigureHostAccess(subsystemPath, "remote-node", keys)
		require.ErrorIs(t, err, nvmeof.ErrTargetAuthenticationUnsupported)
		assert.NoFileExists(t, filepath.Join(subsystemPath, "allowed_hosts", hostNQN))
	})

	t.Run("keys land before the link", func(t *testing.T) {
		dir := t.TempDir()
		setTargetRootPath(t, dir)
		// No allowed_hosts directory, so linking the host entry fails.
		subsystemPath := filepath.Join(dir, "subsystems", "test-subsystem")
		require.NoError(t, os.MkdirAll(subsystemPath, 0o750))
		hostPath := fakeHostEntry(t, dir, hostNQN)

		_, err := nvmeof.ConfigureHostAccess(subsystemPath, "remote-node", keys)
		require.ErrorIs(t, err, nvmeof.ErrCreateSymlink)
		assertKeyedHostEntry(t, hostPath, keys)
	})
}

// Every host entry gets the tick's keys, not only those of the current export
// set: an idle entry with a stale key would stay connectable through a
// subsystem that is still linked to a port.
//
//nolint:paralleltest // tests modify TargetRootPath global
func TestRekeyHostEntries(t *testing.T) {
	dir := t.TempDir()
	setTargetRootPath(t, dir)
	keys := validKeys(t)
	firstHostPath := fakeHostEntry(t, dir, nvmeof.HostQualifiedName("node-a"))
	makeHostEntryStale(t, firstHostPath)
	secondHostPath := fakeHostEntry(t, dir, nvmeof.HostQualifiedName("node-b"))
	makeHostEntryStale(t, secondHostPath)

	count, err := nvmeof.RekeyHostEntries(keys)
	require.NoError(t, err)
	assert.Equal(t, 2, count)
	assertKeyedHostEntry(t, firstHostPath, keys)
	assertKeyedHostEntry(t, secondHostPath, keys)

	count, err = nvmeof.RekeyHostEntries(keys)
	require.NoError(t, err)
	assert.Equal(t, 0, count)

	t.Run("zero keys leave every entry keyed", func(t *testing.T) {
		count, err := nvmeof.RekeyHostEntries(nvmeof.AuthenticationKeys{})
		require.ErrorIs(t, err, nvmeof.ErrAuthenticationKeysRequired)
		assert.Equal(t, 0, count)
		assertKeyedHostEntry(t, firstHostPath, keys)
		assertKeyedHostEntry(t, secondHostPath, keys)
	})

	t.Run("no hosts directory", func(t *testing.T) {
		setTargetRootPath(t, t.TempDir())

		count, err := nvmeof.RekeyHostEntries(keys)
		require.NoError(t, err)
		assert.Equal(t, 0, count)
	})

	t.Run("a failing entry does not stop the others", func(t *testing.T) {
		// Sorts before node-a, so the pass meets the failure first.
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "hosts", nvmeof.HostQualifiedName("node-0-without-auth")), 0o750))
		makeHostEntryStale(t, firstHostPath)

		count, err := nvmeof.RekeyHostEntries(keys)
		require.ErrorIs(t, err, nvmeof.ErrTargetAuthenticationUnsupported)
		assert.Equal(t, 1, count)
		assertKeyedHostEntry(t, firstHostPath, keys)
		assertKeyedHostEntry(t, secondHostPath, keys)
	})
}

//nolint:paralleltest // reads the TargetRootPath global other tests modify
func TestPartitionNamespacePath(t *testing.T) {
	partition := nvmeof.Partition{NVMEoFTransport: "tcp", RemoteNodeID: "r", NVMEoFNamespaceID: 7}

	got := nvmeof.PartitionNamespacePath(partition, "l")
	assert.Equal(t, nvmeof.TargetRootPath+"/subsystems/nqn.2025-12.io.meshstor:tcp:l:r/namespaces/7", got)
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

//nolint:paralleltest,funlen // tests modify TargetRootPath global; one scenario per subtest
func TestConfigurePartitionExport(t *testing.T) {
	keys := validKeys(t)
	partition := nvmeof.Partition{
		PartitionUUID:     "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee",
		RemoteNodeID:      "remote-node",
		NVMEoFNamespaceID: 1,
		NVMEoFTransport:   "tcp",
	}
	subsystemNQN := blkid.NVMEoFSubsystemPrefix + ":tcp:local-node:remote-node"

	// fakeExportTree pre-creates what the kernel provides in real configfs:
	// the port's subsystems directory, the subsystem's allowed_hosts
	// directory and the importer's host entry attributes.
	fakeExportTree := func(t *testing.T) string {
		t.Helper()
		dir := t.TempDir()
		setTargetRootPath(t, dir)
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "ports", "7001", "subsystems"), 0o750))
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "subsystems", subsystemNQN, "allowed_hosts"), 0o750))
		fakeHostEntry(t, dir, nvmeof.HostQualifiedName("remote-node"))

		return dir
	}

	t.Run("empty_partition_uuid", func(t *testing.T) {
		partition := nvmeof.Partition{PartitionUUID: "", RemoteNodeID: "node"}
		_, _, err := nvmeof.ConfigurePartitionExport(partition, nil, "local", keys)
		assert.ErrorIs(t, err, nvmeof.ErrPartitionUUIDEmpty)
	})

	t.Run("empty_remote_node_id", func(t *testing.T) {
		partition := nvmeof.Partition{PartitionUUID: "uuid", RemoteNodeID: ""}
		_, _, err := nvmeof.ConfigurePartitionExport(partition, nil, "local", keys)
		assert.ErrorIs(t, err, nvmeof.ErrRemoteNodeIDEmpty)
	})

	t.Run("zero_keys", func(t *testing.T) {
		dir := t.TempDir()
		setTargetRootPath(t, dir)

		_, _, err := nvmeof.ConfigurePartitionExport(partition, []string{"7001"}, "local-node", nvmeof.AuthenticationKeys{})
		require.ErrorIs(t, err, nvmeof.ErrAuthenticationKeysRequired)
		assert.NoDirExists(t, filepath.Join(dir, "subsystems"))
	})

	t.Run("full_export_configuration", func(t *testing.T) {
		dir := fakeExportTree(t)

		namespacePath, changed, err := nvmeof.ConfigurePartitionExport(partition, []string{"7001"}, "local-node", keys)
		require.NoError(t, err)
		assert.True(t, changed)
		assert.Equal(t, nvmeof.PartitionNamespacePath(partition, "local-node"), namespacePath)
		assertKeyedHostEntry(t, filepath.Join(dir, "hosts", nvmeof.HostQualifiedName("remote-node")), keys)
		assertConfigValue(t, filepath.Join(namespacePath, "enable"), "1")
		portLinkTarget, err := os.Readlink(filepath.Join(dir, "ports", "7001", "subsystems", subsystemNQN))
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(dir, "subsystems", subsystemNQN), portLinkTarget)

		// Second call should be idempotent
		_, changed, err = nvmeof.ConfigurePartitionExport(partition, []string{"7001"}, "local-node", keys)
		require.NoError(t, err)
		assert.False(t, changed)
	})

	t.Run("keyless_entry_gate", func(t *testing.T) {
		dir := fakeExportTree(t)
		// The importer's entry reads back without a key, whatever left it so.
		patches := gomonkey.ApplyFunc(nvmeof.ReadConfigValue, func(path string) (string, error) {
			if strings.HasSuffix(path, "/dhchap_key") {
				return "", nil
			}
			data, err := os.ReadFile(path) //nolint:gosec // test file

			return strings.TrimSpace(string(data)), err
		})
		t.Cleanup(patches.Reset)

		_, _, err := nvmeof.ConfigurePartitionExport(partition, []string{"7001"}, "local-node", keys)
		require.ErrorIs(t, err, nvmeof.ErrHostEntryKeyless)
		assert.NoFileExists(t, filepath.Join(nvmeof.PartitionNamespacePath(partition, "local-node"), "enable"))
		_, err = os.Lstat(filepath.Join(dir, "ports", "7001", "subsystems", subsystemNQN))
		assert.ErrorIs(t, err, os.ErrNotExist, "the subsystem was linked to a port")
	})
}

//nolint:paralleltest // tests modify TargetRootPath global
func TestRevalidatePartitionExportSize(t *testing.T) {
	partition := nvmeof.Partition{
		PartitionUUID:     "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee",
		RemoteNodeID:      "remote-node",
		NVMEoFNamespaceID: 1,
		NVMEoFTransport:   "tcp",
	}

	// the enable file is read-only: a write to it fails the test's call
	createNamespace := func(t *testing.T, enable string) string {
		t.Helper()
		setTargetRootPath(t, t.TempDir())

		namespacePath := nvmeof.PartitionNamespacePath(partition, "local-node")
		err := os.MkdirAll(namespacePath, 0o750)
		require.NoError(t, err)
		err = os.WriteFile(filepath.Join(namespacePath, "enable"), []byte(enable+"\n"), 0o400)
		require.NoError(t, err)

		return namespacePath
	}

	t.Run("revalidates_enabled_namespace_without_disabling_it", func(t *testing.T) {
		namespacePath := createNamespace(t, "1")

		err := nvmeof.RevalidatePartitionExportSize(partition, "local-node")
		require.NoError(t, err)

		val, err := nvmeof.ReadConfigValue(filepath.Join(namespacePath, "revalidate_size"))
		require.NoError(t, err)
		assert.Equal(t, "1", val)

		val, err = nvmeof.ReadConfigValue(filepath.Join(namespacePath, "enable"))
		require.NoError(t, err)
		assert.Equal(t, "1", val)
	})

	t.Run("leaves_disabled_namespace_alone", func(t *testing.T) {
		namespacePath := createNamespace(t, "0")

		err := nvmeof.RevalidatePartitionExportSize(partition, "local-node")
		require.NoError(t, err)

		assert.NoFileExists(t, filepath.Join(namespacePath, "revalidate_size"))

		val, err := nvmeof.ReadConfigValue(filepath.Join(namespacePath, "enable"))
		require.NoError(t, err)
		assert.Equal(t, "0", val)
	})

	t.Run("namespace_not_found", func(t *testing.T) {
		setTargetRootPath(t, t.TempDir())

		err := nvmeof.RevalidatePartitionExportSize(partition, "local-node")
		assert.ErrorIs(t, err, os.ErrNotExist)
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

//nolint:paralleltest,funlen // tests modify TargetRootPath global; table-driven test
func TestIsPartitionExported(t *testing.T) {
	const exportedUUID = "77777770-aaaa-bbbb-cccc-deadbeef0000"

	namespacePath := func(root string) string {
		return filepath.Join(root, "subsystems", "test-subsys", "namespaces", "1")
	}
	writeExportedNamespace := func(t *testing.T, root string) {
		t.Helper()
		require.NoError(t, os.MkdirAll(namespacePath(root), 0o750))
		require.NoError(t, os.WriteFile(
			filepath.Join(namespacePath(root), "device_path"),
			[]byte("/dev/disk/by-partuuid/"+exportedUUID+"\n"),
			0o600,
		))
	}

	cases := []struct {
		name          string
		partitionUUID string
		setup         func(t *testing.T, root string)
		wantExported  bool
		wantErr       bool
		wantErrIs     error
	}{
		{
			name:          "namespace_serves_partition",
			partitionUUID: exportedUUID,
			setup:         writeExportedNamespace,
			wantExported:  true,
		},
		{
			// a UUID is case-insensitive: a case mismatch must not open this destructive gate
			name:          "namespace_serves_partition_in_other_case",
			partitionUUID: "77777770-AAAA-BBBB-CCCC-DEADBEEF0000",
			setup:         writeExportedNamespace,
			wantExported:  true,
		},
		{
			name:          "namespace_serves_other_partition",
			partitionUUID: "00000000-0000-0000-0000-000000000000",
			setup:         writeExportedNamespace,
			wantExported:  false,
		},
		{
			name:          "no_subsystems_dir",
			partitionUUID: exportedUUID,
			setup:         func(*testing.T, string) {},
			wantExported:  false,
		},
		{
			// unknown counts as exported: an unreadable namespace may serve the partition
			name:          "unreadable_device_path_counts_as_exported",
			partitionUUID: exportedUUID,
			setup: func(t *testing.T, root string) {
				t.Helper()
				require.NoError(t, os.MkdirAll(filepath.Join(namespacePath(root), "device_path"), 0o750))
			},
			wantExported: true,
			wantErr:      true,
		},
		{
			// a regular file makes ReadDir fail with ENOTDIR, even as root
			name:          "unreadable_subsystems_dir_counts_as_exported",
			partitionUUID: exportedUUID,
			setup: func(t *testing.T, root string) {
				t.Helper()
				require.NoError(t, os.WriteFile(filepath.Join(root, "subsystems"), nil, 0o600))
			},
			wantExported: true,
			wantErr:      true,
		},
		{
			// a regular file makes ReadDir fail with ENOTDIR, even as root
			name:          "unreadable_namespaces_dir_counts_as_exported",
			partitionUUID: exportedUUID,
			setup: func(t *testing.T, root string) {
				t.Helper()
				subsystemPath := filepath.Join(root, "subsystems", "test-subsys")
				require.NoError(t, os.MkdirAll(subsystemPath, 0o750))
				require.NoError(t, os.WriteFile(filepath.Join(subsystemPath, "namespaces"), nil, 0o600))
			},
			wantExported: true,
			wantErr:      true,
		},
		{
			name:          "empty_uuid",
			partitionUUID: "",
			setup:         writeExportedNamespace,
			wantExported:  true,
			wantErr:       true,
			wantErrIs:     nvmeof.ErrPartitionUUIDEmpty,
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			root := t.TempDir()
			setTargetRootPath(t, root)
			testCase.setup(t, root)

			exported, err := nvmeof.IsPartitionExported(testCase.partitionUUID)
			assert.Equal(t, testCase.wantErr, err != nil, "err=%v", err)
			if testCase.wantErrIs != nil {
				require.ErrorIs(t, err, testCase.wantErrIs)
			}
			assert.Equal(t, testCase.wantExported, exported)
		})
	}
}
