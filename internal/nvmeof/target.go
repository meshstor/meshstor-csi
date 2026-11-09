// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package nvmeof

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/meshstor/meshstor-csi/internal/network"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

var (
	ErrCreatePortPath           = errors.New("create port path")
	ErrAddressFamilyNotFound    = errors.New("address family not found")
	ErrPartitionUUIDEmpty       = errors.New("partition UUID is empty")
	ErrRemoteNodeIDEmpty        = errors.New("remote node ID is empty")
	ErrCreateSubsystemPath      = errors.New("create subsystem path")
	ErrCreateNamespacePath      = errors.New("create namespace path")
	ErrCreateHostPath           = errors.New("create host path")
	ErrCreateSubsystemHostsPath = errors.New("create subsystem hosts path")
	ErrCreatePortSubsystemPath  = errors.New("create port subsystem path")
	ErrWriteConfigValue         = errors.New("write config value")
	ErrCreateSymlink            = errors.New("create symlink")
	ErrRemoveExistingSymlink    = errors.New("remove existing symlink")
	ErrReadSymlink              = errors.New("read symlink")
	ErrPathIsNotASymlink        = errors.New("path is not a symlink")
	ErrStatSymlink              = errors.New("stat symlink")
	ErrGetCurrentWorkingDir     = errors.New("get current working directory")
	ErrChangeWorkingDir         = errors.New("change working directory")
	ErrNetworkAddressesNotFound = errors.New("network addresses not found")

	ErrTargetAuthenticationUnsupported = errors.New("kernel lacks NVMe-oF target authentication (CONFIG_NVME_TARGET_AUTH): host entry has no dhchap_key attribute")
	ErrHostEntryKeyless                = errors.New("host entry dhchap_key is empty")
)

const (
	// AuthenticationKeyAttributePermission keeps the key attributes of a host
	// entry readable by root only: configfs creates them 0644 and reading one
	// prints the secret.
	AuthenticationKeyAttributePermission = 0o600

	hostKeyAttribute            = "dhchap_key"
	controllerKeyAttribute      = "dhchap_ctrl_key"
	hashAttribute               = "dhchap_hash"
	diffieHellmanGroupAttribute = "dhchap_dhgroup"
)

// ReadConfigValue reads and trims a sysfs config file value.
func ReadConfigValue(path string) (string, error) {
	data, err := os.ReadFile(path) //nolint:gosec // it is ok to read file to compare the content
	if err != nil {
		return "", err
	}

	return strings.TrimSpace(string(data)), nil
}

// WriteConfigValue writes a value to a sysfs config file if it differs from
// the current content. Returns true if the value was changed.
func WriteConfigValue(path string, value string) (bool, error) {
	newData := []byte(value + "\n")
	existingData, err := os.ReadFile(path) //nolint:gosec // it is ok to read file to compare the content
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, fmt.Errorf("%w: %w", ErrWriteConfigValue, err)
	}

	if err == nil && bytes.Equal(existingData, newData) {
		return false, nil
	}

	err = os.WriteFile(path, newData, ConfigFilePermission)
	if err != nil {
		return false, fmt.Errorf("%w: %w", ErrWriteConfigValue, err)
	}

	return true, nil
}

// EnsureSymlink ensures a symlink at targetPath points to sourcePath.
// Creates or replaces the symlink as needed. Returns true if changed.
//
//nolint:nestif // it is readable code
func EnsureSymlink(sourcePath string, targetPath string) (bool, error) {
	linkInfo, err := os.Lstat(targetPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, fmt.Errorf("%w: %w", ErrStatSymlink, err)
	}

	if err == nil {
		if linkInfo.Mode()&os.ModeSymlink == 0 {
			return false, fmt.Errorf("%w: %s", ErrPathIsNotASymlink, targetPath)
		}

		existingTarget, err := os.Readlink(targetPath)
		if err != nil {
			return false, fmt.Errorf("%w: %w", ErrReadSymlink, err)
		}
		if !filepath.IsAbs(existingTarget) {
			existingTarget, err = filepath.Abs(filepath.Join(filepath.Dir(targetPath), existingTarget))
			if err != nil {
				return false, fmt.Errorf("%w: %w", ErrReadSymlink, err)
			}
		}
		if existingTarget == sourcePath {
			return false, nil
		}

		err = os.Remove(targetPath)
		if err != nil {
			return false, fmt.Errorf("%w: %w", ErrRemoveExistingSymlink, err)
		}
	}

	err = os.Symlink(sourcePath, targetPath)
	if err != nil {
		return false, fmt.Errorf("%w: %w", ErrCreateSymlink, err)
	}

	return true, nil
}

// ConfigureNamespace creates and configures an NVMe target namespace with the
// given partition UUID and namespace ID. Returns the namespace path and whether
// any config values were changed.
func ConfigureNamespace(subsystemPath string, partitionUUID string, nvmeofNamespaceID uint32) (string, bool, error) {
	nvmeNamespaceID := strconv.FormatUint(uint64(nvmeofNamespaceID), 10)
	namespacePath := filepath.Join(subsystemPath, "namespaces", nvmeNamespaceID)
	err := os.MkdirAll(namespacePath, ConfigDirectoryPermission)
	if err != nil {
		return "", false, fmt.Errorf("%w: %w", ErrCreateNamespacePath, err)
	}

	devicePath := filepath.Join("/dev/disk/by-partuuid", partitionUUID)
	changedDevicePath, err := WriteConfigValue(filepath.Join(namespacePath, "device_path"), devicePath)
	if err != nil {
		return "", false, err
	}

	changedDeviceNGUID, err := WriteConfigValue(filepath.Join(namespacePath, "device_nguid"), partitionUUID)
	if err != nil {
		return "", false, err
	}

	changedEnable, err := WriteConfigValue(filepath.Join(namespacePath, "enable"), "1")
	if err != nil {
		return "", false, err
	}

	return namespacePath, changedDevicePath || changedDeviceNGUID || changedEnable, nil
}

// ConfigureHostAccess admits one host to a subsystem. The host entry is keyed
// before it is linked into allowed_hosts, so the host is never admitted
// without authentication: the target authenticates only a host whose entry
// holds a key. Returns true if any config changed.
func ConfigureHostAccess(subsystemPath string, hostIdentifier string, keys AuthenticationKeys) (bool, error) {
	if keys == (AuthenticationKeys{}) {
		return false, ErrAuthenticationKeysRequired
	}

	// The kernel refuses an allowed_hosts link while any host is allowed.
	changedAllowAnyHost, err := WriteConfigValue(filepath.Join(subsystemPath, "attr_allow_any_host"), "0")
	if err != nil {
		return false, err
	}

	hostQualifiedName := HostQualifiedName(hostIdentifier)
	rootHostsPath := filepath.Join(TargetRootPath, "hosts", hostQualifiedName)
	err = os.MkdirAll(rootHostsPath, ConfigDirectoryPermission)
	if err != nil {
		return false, fmt.Errorf("%w: %w", ErrCreateHostPath, err)
	}

	changedHostEntry, err := configureHostEntry(rootHostsPath, keys)
	if err != nil {
		return false, err
	}

	hostLinkPath := filepath.Join(subsystemPath, "allowed_hosts", hostQualifiedName)
	changedSymlink, err := EnsureSymlink(rootHostsPath, hostLinkPath)
	if err != nil {
		return false, err
	}

	return changedAllowAnyHost || changedHostEntry || changedSymlink, nil
}

// RekeyHostEntries applies the keys, hash and DH group to every nvmet host
// entry on the node, not only those of the current export set: the subsystem
// of an unexported partition keeps its allowed_hosts link and may stay linked
// to a port, so an idle entry with a stale key would stay connectable. The
// driver already owns nvmet on its nodes (it prunes every namespace and port
// it did not configure), so forcing the hash and DH group on every entry is
// consistent, not a takeover. Every entry is attempted; the per-entry errors
// come back joined. Returns how many entries changed.
func RekeyHostEntries(keys AuthenticationKeys) (int, error) {
	// An empty key write clears the entry's key, which opens it to any host.
	if keys == (AuthenticationKeys{}) {
		return 0, ErrAuthenticationKeysRequired
	}

	hostPaths, err := filepath.Glob(filepath.Join(TargetRootPath, "hosts", "*"))
	if err != nil {
		return 0, err
	}

	changedCount := 0
	entryErrors := make([]error, 0)
	for _, hostPath := range hostPaths {
		changed, err := configureHostEntry(hostPath, keys)
		if err != nil {
			entryErrors = append(entryErrors, err)

			continue
		}
		if changed {
			changedCount++
		}
	}

	return changedCount, errors.Join(entryErrors...)
}

// configureHostEntry gives one nvmet host entry the keys, hash and DH group,
// with key attributes readable by root only. A missing dhchap_key attribute
// means the kernel cannot authenticate at all, so it fails instead of leaving
// the entry open. Returns true if anything changed.
func configureHostEntry(hostPath string, keys AuthenticationKeys) (bool, error) {
	hostKeyPath := filepath.Join(hostPath, hostKeyAttribute)
	_, err := os.Stat(hostKeyPath)
	if errors.Is(err, os.ErrNotExist) {
		return false, fmt.Errorf("%w: %s", ErrTargetAuthenticationUnsupported, hostKeyPath)
	}
	if err != nil {
		return false, err
	}

	changedPermission := false
	for _, attributePath := range []string{hostKeyPath, filepath.Join(hostPath, controllerKeyAttribute)} {
		attributeInfo, err := os.Stat(attributePath)
		if err != nil {
			return false, err
		}
		if attributeInfo.Mode().Perm() == AuthenticationKeyAttributePermission {
			continue
		}
		err = os.Chmod(attributePath, AuthenticationKeyAttributePermission)
		if err != nil {
			return false, err
		}
		changedPermission = true
	}

	changedHash, err := WriteConfigValue(filepath.Join(hostPath, hashAttribute), AuthenticationHash)
	if err != nil {
		return false, err
	}

	changedDiffieHellmanGroup, err := WriteConfigValue(filepath.Join(hostPath, diffieHellmanGroupAttribute), AuthenticationDiffieHellmanGroup)
	if err != nil {
		return false, err
	}

	changedHostKey, err := WriteConfigValue(hostKeyPath, keys.HostKey)
	if err != nil {
		return false, err
	}

	changedControllerKey, err := WriteConfigValue(filepath.Join(hostPath, controllerKeyAttribute), keys.ControllerKey)
	if err != nil {
		return false, err
	}

	return changedPermission || changedHash || changedDiffieHellmanGroup || changedHostKey || changedControllerKey, nil
}

// EnsurePortConfigured creates and configures an NVMe target port with the
// given address and transport. Returns true if any config values were changed.
func EnsurePortConfigured(portID string, localAddress string, nvmeTransport string) (bool, error) {
	portPath := filepath.Join(TargetRootPath, "ports", portID)
	err := os.MkdirAll(portPath, ConfigDirectoryPermission)
	if err != nil {
		return false, fmt.Errorf("%w: %w", ErrCreatePortPath, err)
	}

	addressFamily := network.GetAddressFamily(localAddress)
	if addressFamily == "" {
		return false, fmt.Errorf("%w: %s", ErrAddressFamilyNotFound, localAddress)
	}

	changedAddressFamily, err := WriteConfigValue(filepath.Join(portPath, "addr_adrfam"), addressFamily)
	if err != nil {
		return false, err
	}

	changedTraddr, err := WriteConfigValue(filepath.Join(portPath, "addr_traddr"), localAddress)
	if err != nil {
		return false, err
	}

	changedTrtype, err := WriteConfigValue(filepath.Join(portPath, "addr_trtype"), nvmeTransport)
	if err != nil {
		return false, err
	}

	nvmePort := PortForTransport(nvmeTransport)
	changedTrsvcid, err := WriteConfigValue(filepath.Join(portPath, "addr_trsvcid"), nvmePort)
	if err != nil {
		return false, err
	}

	changedTreq, err := WriteConfigValue(filepath.Join(portPath, "addr_treq"), "not required")
	if err != nil {
		return false, err
	}

	return changedAddressFamily || changedTraddr || changedTrtype || changedTrsvcid || changedTreq, nil
}

// GetConfiguredPortsMap reads existing NVMe target port configurations from
// sysfs. Returns a map of "address:port" -> portID and the max port ID seen.
func GetConfiguredPortsMap() (map[string]string, int, error) {
	maxPortID := 7000
	portsMap := make(map[string]string)
	ports, err := os.ReadDir(filepath.Join(TargetRootPath, "ports"))
	if err != nil {
		return nil, maxPortID, err
	}
	for _, port := range ports {
		portPath := filepath.Join(TargetRootPath, "ports", port.Name())
		portNumber, err := ReadConfigValue(filepath.Join(portPath, "addr_trsvcid"))
		if err != nil {
			return nil, maxPortID, err
		}
		address, err := ReadConfigValue(filepath.Join(portPath, "addr_traddr"))
		if err != nil {
			return nil, maxPortID, err
		}
		portsMap[address+":"+portNumber] = port.Name()
		maxPortID, err = strconv.Atoi(port.Name()) // ReadDir is sorted by filename
		if err != nil {
			return nil, maxPortID, err
		}
	}

	return portsMap, maxPortID, nil
}

// ConfigurePartitionExport configures a single partition for NVMe-oF export:
// creates subsystem, host access, namespace, and port symlinks. The namespace
// is enabled and the subsystem linked to a port only once the importer's host
// entry reads back a key: a controller created against a keyless entry stays
// unauthenticated for its lifetime.
// Returns the namespace path and whether any config changed.
func ConfigurePartitionExport(partition Partition, portIDs []string, localNodeID string, keys AuthenticationKeys) (string, bool, error) {
	partitionUUID := partition.PartitionUUID
	if partitionUUID == "" {
		return "", false, ErrPartitionUUIDEmpty
	}

	remoteNodeID := partition.RemoteNodeID
	if remoteNodeID == "" {
		return "", false, ErrRemoteNodeIDEmpty
	}

	if keys == (AuthenticationKeys{}) {
		return "", false, ErrAuthenticationKeysRequired
	}

	subsystemQualifiedName := fmt.Sprintf("%s:%s:%s:%s", blkid.NVMEoFSubsystemPrefix, partition.NVMEoFTransport, localNodeID, remoteNodeID)
	subsystemPath := filepath.Join(TargetRootPath, "subsystems", subsystemQualifiedName)
	err := os.MkdirAll(subsystemPath, ConfigDirectoryPermission)
	if err != nil {
		return "", false, fmt.Errorf("%w: %w", ErrCreateSubsystemPath, err)
	}

	changedHostAccess, err := ConfigureHostAccess(subsystemPath, remoteNodeID, keys)
	if err != nil {
		return "", false, err
	}

	hostKeyPath := filepath.Join(TargetRootPath, "hosts", HostQualifiedName(remoteNodeID), hostKeyAttribute)
	hostKey, err := ReadConfigValue(hostKeyPath)
	if err != nil {
		return "", false, err
	}
	if hostKey == "" {
		return "", false, fmt.Errorf("%w: %s", ErrHostEntryKeyless, hostKeyPath)
	}

	namespacePath, changedNamespace, err := ConfigureNamespace(subsystemPath, partitionUUID, partition.NVMEoFNamespaceID)
	if err != nil {
		return "", false, err
	}

	changedPorts := false
	for _, portID := range portIDs {
		portSubsystemPath := filepath.Join(TargetRootPath, "ports", portID, "subsystems", subsystemQualifiedName)
		changedPort, err := EnsureSymlink(subsystemPath, portSubsystemPath)
		if err != nil {
			return "", false, err
		}
		changedPorts = changedPorts || changedPort
	}

	changed := changedNamespace || changedHostAccess || changedPorts

	return namespacePath, changed, nil
}

// PartitionNamespacePath returns the nvmet namespace directory that exports
// the partition from the local node to its importer.
func PartitionNamespacePath(partition Partition, localNodeID string) string {
	subsystemQualifiedName := SubsystemQualifiedName(partition.NVMEoFTransport, localNodeID, partition.RemoteNodeID)
	namespaceID := strconv.FormatUint(uint64(partition.NVMEoFNamespaceID), 10)

	return filepath.Join(TargetRootPath, "subsystems", subsystemQualifiedName, "namespaces", namespaceID)
}

// RemoveNamespaceByPartitionUUID removes the nvmet namespace whose
// device_path references the given partition UUID. Returns true if a
// matching namespace was found and removed. The subsystem directory is
// left in place; the periodic reconciler pass cleans up empty subsystems.
//
// A missing subsystems directory (no nvmet kernel module loaded, e.g.
// during unit tests) is treated as "nothing to do" and returns
// (false, nil).
func RemoveNamespaceByPartitionUUID(partitionUUID string) (bool, error) {
	if partitionUUID == "" {
		return false, ErrPartitionUUIDEmpty
	}

	pattern := filepath.Join(TargetRootPath, "subsystems", "*", "namespaces", "*")
	candidates, err := filepath.Glob(pattern)
	if err != nil {
		return false, err
	}

	removed := false
	for _, namespacePath := range candidates {
		devicePath, err := ReadConfigValue(filepath.Join(namespacePath, "device_path"))
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}

			return removed, err
		}
		if filepath.Base(devicePath) != partitionUUID {
			continue
		}

		err = os.RemoveAll(namespacePath)
		if err != nil {
			return removed, err
		}
		removed = true
	}

	return removed, nil
}

// IsPartitionExported reports whether an nvmet namespace has a device_path
// that references the given partition UUID, so a caller can refuse to
// destroy a partition a remote node may still be reading. Unknown counts as
// exported: every error, including an unreadable subsystems or namespaces
// directory, is returned with true, so a caller that checks only the bool
// still fails closed. The tree is walked with os.ReadDir because
// filepath.Glob silently skips directories it cannot read.
//
// A missing subsystems directory (no nvmet kernel module loaded, e.g.
// during unit tests) means nothing is exported and returns (false, nil).
func IsPartitionExported(partitionUUID string) (bool, error) {
	if partitionUUID == "" {
		return true, ErrPartitionUUIDEmpty
	}

	subsystemsPath := filepath.Join(TargetRootPath, "subsystems")
	subsystems, err := os.ReadDir(subsystemsPath)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return true, err
	}

	for _, subsystem := range subsystems {
		namespacesPath := filepath.Join(subsystemsPath, subsystem.Name(), "namespaces")
		namespaces, err := os.ReadDir(namespacesPath)
		if err != nil {
			return true, err
		}

		for _, namespace := range namespaces {
			devicePath, err := ReadConfigValue(filepath.Join(namespacesPath, namespace.Name(), "device_path"))
			// a namespace removed after the ReadDir no longer serves anything
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return true, err
			}
			// A UUID is case-insensitive; an exact match would fail open on a case mismatch.
			if strings.EqualFold(filepath.Base(devicePath), partitionUUID) {
				return true, nil
			}
		}
	}

	return false, nil
}

// RevalidatePartitionExportSize makes the target re-read the size of the
// device behind an NVMe-oF namespace and announce a change to the connected
// host. This is needed after growing a partition: nvmet reads the device
// size when the namespace is enabled and keeps it. The namespace stays
// enabled throughout; disabling it to force the re-read fails every command
// the host has in flight, and MD drops a member whose write failed.
//
// A namespace that is not enabled is left alone: enabling it reads the
// current size.
func RevalidatePartitionExportSize(partition Partition, localNodeID string) error {
	namespacePath := PartitionNamespacePath(partition, localNodeID)

	enabled, err := ReadConfigValue(filepath.Join(namespacePath, "enable"))
	if err != nil {
		return fmt.Errorf("failed to read the namespace enable state: %w", err)
	}
	if enabled != "1" {
		return nil
	}

	err = os.WriteFile(filepath.Join(namespacePath, "revalidate_size"), []byte("1\n"), ConfigFilePermission)
	if err != nil {
		return fmt.Errorf("%w: revalidate_size: %w", ErrWriteConfigValue, err)
	}

	return nil
}
