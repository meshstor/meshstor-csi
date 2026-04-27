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

// ConfigureHostAccess configures NVMe target host access for a subsystem,
// creating the host directory and symlink. Returns true if any config changed.
func ConfigureHostAccess(subsystemPath string, hostIdentifier string) (bool, error) {
	hostQualifiedName := HostQualifiedName(hostIdentifier)
	rootHostsPath := filepath.Join(TargetRootPath, "hosts", hostQualifiedName)
	err := os.MkdirAll(rootHostsPath, ConfigDirectoryPermission)
	if err != nil {
		return false, fmt.Errorf("%w: %w", ErrCreateHostPath, err)
	}

	hostLinkPath := filepath.Join(subsystemPath, "allowed_hosts", hostQualifiedName)
	changedSymlink, err := EnsureSymlink(rootHostsPath, hostLinkPath)
	if err != nil {
		return false, err
	}

	changedAllowAnyHost, err := WriteConfigValue(filepath.Join(subsystemPath, "attr_allow_any_host"), "0")
	if err != nil {
		return false, err
	}

	return changedSymlink || changedAllowAnyHost, nil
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
// creates subsystem, namespace, host access, and port symlinks.
// Returns the namespace path and whether any config changed.
func ConfigurePartitionExport(partition Partition, portIDs []string, localNodeID string) (string, bool, error) {
	partitionUUID := partition.PartitionUUID
	if partitionUUID == "" {
		return "", false, ErrPartitionUUIDEmpty
	}

	remoteNodeID := partition.RemoteNodeID
	if remoteNodeID == "" {
		return "", false, ErrRemoteNodeIDEmpty
	}

	subsystemQualifiedName := fmt.Sprintf("%s:%s:%s:%s", blkid.NVMEoFSubsystemPrefix, partition.NVMEoFTransport, localNodeID, remoteNodeID)
	subsystemPath := filepath.Join(TargetRootPath, "subsystems", subsystemQualifiedName)
	err := os.MkdirAll(subsystemPath, ConfigDirectoryPermission)
	if err != nil {
		return "", false, fmt.Errorf("%w: %w", ErrCreateSubsystemPath, err)
	}

	namespacePath, changedNamespace, err := ConfigureNamespace(subsystemPath, partitionUUID, partition.NVMEoFNamespaceID)
	if err != nil {
		return "", false, err
	}

	changedHostAccess, err := ConfigureHostAccess(subsystemPath, remoteNodeID)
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

// ReenablePartitionExport disables and re-enables an NVMe-oF namespace to
// force the target to re-read the backing device size. This is needed after
// growing a partition — nvmet caches device geometry at enable time.
func ReenablePartitionExport(partition Partition, localNodeID string) error {
	subsystemNQN := SubsystemQualifiedName(partition.NVMEoFTransport, localNodeID, partition.RemoteNodeID)
	nsID := strconv.FormatUint(uint64(partition.NVMEoFNamespaceID), 10)
	enablePath := filepath.Join(TargetRootPath, "subsystems", subsystemNQN, "namespaces", nsID, "enable")

	err := os.WriteFile(enablePath, []byte("0\n"), ConfigFilePermission)
	if err != nil {
		return fmt.Errorf("%w: disable: %w", ErrWriteConfigValue, err)
	}

	err = os.WriteFile(enablePath, []byte("1\n"), ConfigFilePermission)
	if err != nil {
		return fmt.Errorf("%w: enable: %w", ErrWriteConfigValue, err)
	}

	return nil
}
