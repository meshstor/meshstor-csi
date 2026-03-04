// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package csi

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/meshstor/meshstor-csi/internal/network"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

const (
	nvmeTargetRootPath        = "/sys/kernel/config/nvmet"
	nvmeTCPPort               = "4420"
	nvmeRDMAPort              = "4421"
	configDirectoryPermission = 0o755
	configFilePermission      = 0o644
)

var (
	ErrNetworkAddressesNotFound = errors.New("network addresses not found")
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
)

func exportPartitions(
	ctx context.Context,
	partitionsForExporting []NVMEoFPartition,
	localNode NodeInfo,
) error {
	portTCPIDs, portRDMAIDs, err := configureExportPorts(ctx, localNode)
	if err != nil {
		return err
	}

	namespacePaths := make([]string, 0, len(partitionsForExporting))
	for _, partition := range partitionsForExporting {
		portIDs := portTCPIDs
		if partition.NVMEoFTransport == network.TransportRDMA {
			portIDs = portRDMAIDs
		}
		namespacePath, err := configurePartitionExport(ctx, partition, portIDs, localNode.NodeID)
		if err != nil {
			return err
		}
		namespacePaths = append(namespacePaths, namespacePath)
	}

	filesForDeletion, _ := filepath.Glob(filepath.Join(nvmeTargetRootPath, "subsystems", "*", "namespaces", "*"))
	for _, namespacePath := range filesForDeletion {
		if !slices.Contains(namespacePaths, namespacePath) {
			err := os.RemoveAll(namespacePath)
			if err != nil {
				return err
			}
			logInfoS(ctx, "deleted nvmeof subsystem namespace", "namespacePath", namespacePath)
		}
	}

	return nil
}

//nolint:funlen // it is long, but still readable
func configureExportPorts(
	ctx context.Context,
	localNode NodeInfo,
) ([]string, []string, error) {
	localTCPAddresses := localNode.TCPAddresses
	localRDMAAddresses := localNode.RDMAAddresses
	existingPortIDsByAddress, maxPortID, err := getConfiguredPortsMap(ctx)
	if err != nil {
		return nil, nil, err
	}
	maxPortID++

	portTCPIDs := make([]string, 0, strings.Count(localTCPAddresses, ","))
	for localAddress := range strings.SplitSeq(localTCPAddresses, ",") {
		if strings.Contains(localAddress, "/") {
			localAddress = strings.Split(localAddress, "/")[0]
		}
		if localAddress == "" {
			continue
		}
		if existingPortIDsByAddress[localAddress+":"+nvmeTCPPort] != "" {
			portTCPIDs = append(portTCPIDs, existingPortIDsByAddress[localAddress+":"+nvmeTCPPort])
			delete(existingPortIDsByAddress, localAddress+":"+nvmeTCPPort)

			continue
		}
		err := ensurePortConfigured(ctx, strconv.Itoa(maxPortID), localAddress, network.TransportTCP)
		if err != nil {
			logErrorS(ctx, err, "failed to configure TCP address", "localAddress", localAddress, "localTCPAddresses", localTCPAddresses)
			continue
		}
		portTCPIDs = append(portTCPIDs, strconv.Itoa(maxPortID))
		maxPortID++
	}

	portRDMAIDs := make([]string, 0, strings.Count(localRDMAAddresses, ","))
	for localAddress := range strings.SplitSeq(localRDMAAddresses, ",") {
		if strings.Contains(localAddress, "/") {
			localAddress = strings.Split(localAddress, "/")[0]
		}
		if localAddress == "" {
			continue
		}
		if existingPortIDsByAddress[localAddress+":"+nvmeRDMAPort] != "" {
			portRDMAIDs = append(portRDMAIDs, existingPortIDsByAddress[localAddress+":"+nvmeRDMAPort])
			delete(existingPortIDsByAddress, localAddress+":"+nvmeRDMAPort)

			continue
		}
		err := ensurePortConfigured(ctx, strconv.Itoa(maxPortID), localAddress, network.TransportRDMA)
		if err != nil {
			logErrorS(ctx, err, "failed to configure RDMA address", "localAddress", localAddress, "localRDMAAddresses", localRDMAAddresses)
			continue
		}
		portRDMAIDs = append(portRDMAIDs, strconv.Itoa(maxPortID))
		maxPortID++
	}

	for address := range existingPortIDsByAddress {
		portID := existingPortIDsByAddress[address]
		err := os.RemoveAll(filepath.Join(nvmeTargetRootPath, "ports", portID))
		if err != nil {
			return nil, nil, err
		}
		logInfoS(ctx, "deleted nvmeof port", "portID", portID)
	}

	return portTCPIDs, portRDMAIDs, nil
}

func getConfiguredPortsMap(ctx context.Context) (map[string]string, int, error) {
	maxPortID := 7000
	portsMap := make(map[string]string)
	ports, err := os.ReadDir(filepath.Join(nvmeTargetRootPath, "ports"))
	if err != nil {
		return nil, maxPortID, err
	}
	for _, port := range ports {
		portPath := filepath.Join(nvmeTargetRootPath, "ports", port.Name())
		portNumber, err := readConfigValue(filepath.Join(portPath, "addr_trsvcid"))
		if err != nil {
			return nil, maxPortID, err
		}
		address, err := readConfigValue(filepath.Join(portPath, "addr_traddr"))
		if err != nil {
			return nil, maxPortID, err
		}
		_, exists := portsMap[address+":"+portNumber]
		if exists {
			logWarningS(ctx, "port duplicate found", "portDir", port.Name(), "address", address, "portNumber", portNumber)
		}
		portsMap[address+":"+portNumber] = port.Name()
		maxPortID, err = strconv.Atoi(port.Name()) // ReadDir is sorted by filename
		if err != nil {
			return nil, maxPortID, err
		}
	}

	return portsMap, maxPortID, nil
}

func ensurePortConfigured(ctx context.Context, portID string, localAddress string, nvmeTransport string) error {
	portPath := filepath.Join(nvmeTargetRootPath, "ports", portID)
	err := os.MkdirAll(portPath, configDirectoryPermission)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrCreatePortPath, err)
	}

	addressFamily := network.GetAddressFamily(localAddress)
	if addressFamily == "" {
		return fmt.Errorf("%w: %s", ErrAddressFamilyNotFound, localAddress)
	}

	changedAddressFamily, err := writeConfigValue(filepath.Join(portPath, "addr_adrfam"), addressFamily)
	if err != nil {
		return err
	}

	changedTraddr, err := writeConfigValue(filepath.Join(portPath, "addr_traddr"), localAddress)
	if err != nil {
		return err
	}

	changedTrtype, err := writeConfigValue(filepath.Join(portPath, "addr_trtype"), nvmeTransport)
	if err != nil {
		return err
	}

	nvmePort := nvmeTCPPort
	if nvmeTransport == network.TransportRDMA {
		nvmePort = nvmeRDMAPort
	}

	changedTrsvcid, err := writeConfigValue(filepath.Join(portPath, "addr_trsvcid"), nvmePort)
	if err != nil {
		return err
	}

	changedTreq, err := writeConfigValue(filepath.Join(portPath, "addr_treq"), "not required")
	if err != nil {
		return err
	}

	if changedAddressFamily || changedTraddr || changedTrtype || changedTrsvcid || changedTreq {
		logInfoS(ctx, "configured port", "nvmeTransport", nvmeTransport, "localAddress", localAddress, "portID", portID)
	}

	return nil
}

func configurePartitionExport(ctx context.Context, partition NVMEoFPartition, portIDs []string, localNodeID string) (string, error) {
	partitionUUID := partition.PartitionUUID
	if partitionUUID == "" {
		return "", ErrPartitionUUIDEmpty
	}

	remoteNodeID := partition.RemoteNodeID
	if remoteNodeID == "" {
		return "", ErrRemoteNodeIDEmpty
	}

	subsystemQualifiedName := fmt.Sprintf("%s:%s:%s:%s", blkid.NVMEoFSubsystemPrefix, partition.NVMEoFTransport, localNodeID, remoteNodeID)
	subsystemPath := filepath.Join(nvmeTargetRootPath, "subsystems", subsystemQualifiedName)
	err := os.MkdirAll(subsystemPath, configDirectoryPermission)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrCreateSubsystemPath, err)
	}

	namespacePath, changedNamespace, err := configureNamespace(subsystemPath, partitionUUID, partition.NVMEoFNamespaceID)
	if err != nil {
		return "", err
	}

	changedHostAccess, err := configureHostAccess(subsystemPath, remoteNodeID)
	if err != nil {
		return "", err
	}

	changedPorts := false
	for _, portID := range portIDs {
		portSubsystemPath := filepath.Join(nvmeTargetRootPath, "ports", portID, "subsystems", subsystemQualifiedName)
		changedPort, err := ensureSymlink(subsystemPath, portSubsystemPath)
		if err != nil {
			return "", err
		}
		changedPorts = changedPorts || changedPort
	}

	if changedNamespace || changedHostAccess || changedPorts {
		logInfoS(ctx, "exported partition", "partitionUUID", partitionUUID, "remoteNodeID", remoteNodeID, "transport", partition.NVMEoFTransport)
	}

	return namespacePath, nil
}

func configureNamespace(subsystemPath string, partitionUUID string, nvmeofNamespaceID uint16) (string, bool, error) {
	nvmeNamespaceID := strconv.FormatInt(int64(nvmeofNamespaceID), 10)
	namespacePath := filepath.Join(subsystemPath, "namespaces", nvmeNamespaceID)
	err := os.MkdirAll(namespacePath, configDirectoryPermission)
	if err != nil {
		return "", false, fmt.Errorf("%w: %w", ErrCreateNamespacePath, err)
	}

	devicePath := filepath.Join("/dev/disk/by-partuuid", partitionUUID)
	changedDevicePath, err := writeConfigValue(filepath.Join(namespacePath, "device_path"), devicePath)
	if err != nil {
		return "", false, err
	}

	changedDeviceNGUID, err := writeConfigValue(filepath.Join(namespacePath, "device_nguid"), partitionUUID)
	if err != nil {
		return "", false, err
	}

	changedEnable, err := writeConfigValue(filepath.Join(namespacePath, "enable"), "1")
	if err != nil {
		return "", false, err
	}

	return namespacePath, changedDevicePath || changedDeviceNGUID || changedEnable, nil
}

func configureHostAccess(subsystemPath string, hostIdentifier string) (bool, error) {
	hostQualifiedName := getHostQualifiedName(hostIdentifier)
	rootHostsPath := filepath.Join(nvmeTargetRootPath, "hosts", hostQualifiedName)
	err := os.MkdirAll(rootHostsPath, configDirectoryPermission)
	if err != nil {
		return false, fmt.Errorf("%w: %w", ErrCreateHostPath, err)
	}

	hostLinkPath := filepath.Join(subsystemPath, "allowed_hosts", hostQualifiedName)
	changedSymlink, err := ensureSymlink(rootHostsPath, hostLinkPath)
	if err != nil {
		return false, err
	}

	changedAllowAnyHost, err := writeConfigValue(filepath.Join(subsystemPath, "attr_allow_any_host"), "0")
	if err != nil {
		return false, err
	}

	return changedSymlink || changedAllowAnyHost, nil
}

func ensureSymlink(sourcePath string, targetPath string) (bool, error) {
	linkInfo, err := os.Lstat(targetPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, fmt.Errorf("%w: %w", ErrStatSymlink, err)
	}

	//nolint:nestif // it is readable code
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

func readConfigValue(path string) (string, error) {
	data, err := os.ReadFile(path) //nolint:gosec // it is ok to read file to compare the content
	if err != nil {
		return "", err
	}

	return strings.TrimSpace(string(data)), nil
}

func writeConfigValue(path string, value string) (bool, error) {
	newData := []byte(value + "\n")
	existingData, err := os.ReadFile(path) //nolint:gosec // it is ok to read file to compare the content
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, fmt.Errorf("%w: %w", ErrWriteConfigValue, err)
	}

	if err == nil && bytes.Equal(existingData, newData) {
		return false, nil
	}

	err = os.WriteFile(path, newData, configFilePermission)
	if err != nil {
		return false, fmt.Errorf("%w: %w", ErrWriteConfigValue, err)
	}

	return true, nil
}
