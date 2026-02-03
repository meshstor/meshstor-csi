package csi

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

const (
	nvmeTargetRootPath        = "/sys/kernel/config/nvmet"
	nvmeTCPPort               = "4420"
	nvmeRDMAPort              = "4421"
	configDirectoryPermission = 0o755
	configFilePermission      = 0o644
	nvmeTransportTCP          = "tcp"
	nvmeTransportRDMA         = "rdma"
)

type NVMEoFPartition struct {
	NVMEoFNamespaceID uint16 `json:"nvmeofNamespaceID"` //nolint:tagliatelle // NVME tools consistently uses "nsid" as field name
	PartitionUUID     string `json:"partitionUUID"`     //nolint:tagliatelle // Kubernetes core API consistently preserves "UUID" as uppercase at the end of field names
	RemoteNodeID      string `json:"remoteNodeID"`      //nolint:tagliatelle // Kubernetes core API consistently preserves "ID" as uppercase at the end of field names
	RemoteAddress     string `json:"remoteAddress"`
	LocalAddress      string `json:"localAddress"`
	NVMEoFTransport   string `json:"nvmeofTransport"`
}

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
	localNodeID string,
	networkTCPAddresses map[string]string,
	networkRDMAAddresses map[string]string,
) error {
	portTCPIDs, portRDMAIDs, err := configureExportPorts(ctx, localNodeID, networkTCPAddresses, networkRDMAAddresses)
	if err != nil {
		return err
	}

	namespacePaths := make([]string, 0, len(partitionsForExporting))
	for _, partition := range partitionsForExporting {
		portIDs := portTCPIDs
		if partition.NVMEoFTransport == nvmeTransportRDMA {
			portIDs = portRDMAIDs
		}
		namespacePath, err := configurePartitionExport(ctx, partition, portIDs, localNodeID)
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

func configureExportPorts(
	ctx context.Context,
	localNodeID string,
	networkTCPAddresses map[string]string,
	networkRDMAAddresses map[string]string,
) ([]string, []string, error) {
	localTCPAddresses := networkTCPAddresses[localNodeID]
	localRDMAAddresses := networkRDMAAddresses[localNodeID]
	existingPortIDsByAddress, maxPortID, err := getConfiguredPortsMap(ctx)
	if err != nil {
		return nil, nil, err
	}
	maxPortID++

	var portTCPIDs []string
	for localAddress := range strings.SplitSeq(localTCPAddresses, ",") {
		if strings.Contains(localAddress, "/") {
			localAddress = strings.Split(localAddress, "/")[0]
		}
		if localAddress == "" || existingPortIDsByAddress[localAddress+":"+nvmeTCPPort] != "" { // in case if localTCPAddresses is empty or port is already configured
			delete(existingPortIDsByAddress, localAddress+":"+nvmeTCPPort)
			continue
		}
		err := ensurePortConfigured(strconv.Itoa(maxPortID), localAddress, nvmeTransportTCP)
		if err != nil {
			logErrorS(ctx, err, "failed to configure TCP address", "localAddress", localAddress, "localTCPAddresses", localTCPAddresses)
			continue
		}
		portTCPIDs = append(portTCPIDs, strconv.Itoa(maxPortID))
		maxPortID++
	}

	var portRDMAIDs []string
	for localAddress := range strings.SplitSeq(localRDMAAddresses, ",") {
		if strings.Contains(localAddress, "/") {
			localAddress = strings.Split(localAddress, "/")[0]
		}
		if localAddress == "" || existingPortIDsByAddress[localAddress+":"+nvmeRDMAPort] != "" { // in case if localRDMAAddresses is empty or port is already configured
			delete(existingPortIDsByAddress, localAddress+":"+nvmeRDMAPort)
			continue
		}
		err := ensurePortConfigured(strconv.Itoa(maxPortID), localAddress, nvmeTransportRDMA)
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

func ensurePortConfigured(portID string, localAddress string, nvmeTransport string) error {
	portPath := filepath.Join(nvmeTargetRootPath, "ports", portID)
	err := os.MkdirAll(portPath, configDirectoryPermission)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrCreatePortPath, err)
	}

	addressFamily := getAddressFamily(localAddress)
	if addressFamily == "" {
		return fmt.Errorf("%w: %s", ErrAddressFamilyNotFound, localAddress)
	}

	err = writeConfigValue(filepath.Join(portPath, "addr_adrfam"), addressFamily)
	if err != nil {
		return err
	}

	err = writeConfigValue(filepath.Join(portPath, "addr_traddr"), localAddress)
	if err != nil {
		return err
	}

	err = writeConfigValue(filepath.Join(portPath, "addr_trtype"), nvmeTransport)
	if err != nil {
		return err
	}

	nvmePort := nvmeTCPPort
	if nvmeTransport == nvmeTransportRDMA {
		nvmePort = nvmeRDMAPort
	}

	err = writeConfigValue(filepath.Join(portPath, "addr_trsvcid"), nvmePort)
	if err != nil {
		return err
	}

	err = writeConfigValue(filepath.Join(portPath, "addr_treq"), "not required")
	if err != nil {
		return err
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

	namespacePath, err := configureNamespace(subsystemPath, partitionUUID, partition.NVMEoFNamespaceID)
	if err != nil {
		return "", err
	}

	err = configureHostAccess(subsystemPath, remoteNodeID)
	if err != nil {
		return "", err
	}

	for _, portID := range portIDs {
		portSubsystemPath := filepath.Join(nvmeTargetRootPath, "ports", portID, "subsystems", subsystemQualifiedName)
		err = ensureSymlink(subsystemPath, portSubsystemPath)
		if err != nil {
			return "", err
		}
	}

	logInfoS(ctx, "exported partition", "partitionUUID", partitionUUID, "remoteNodeID", remoteNodeID, "transport", partition.NVMEoFTransport)

	return namespacePath, nil
}

func configureNamespace(subsystemPath string, partitionUUID string, nvmeofNamespaceID uint16) (string, error) {
	nvmeNamespaceID := strconv.FormatInt(int64(nvmeofNamespaceID), 10)
	namespacePath := filepath.Join(subsystemPath, "namespaces", nvmeNamespaceID)
	err := os.MkdirAll(namespacePath, configDirectoryPermission)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrCreateNamespacePath, err)
	}

	devicePath := filepath.Join("/dev/disk/by-partuuid", partitionUUID)
	err = writeConfigValue(filepath.Join(namespacePath, "device_path"), devicePath)
	if err != nil {
		return "", err
	}

	err = writeConfigValue(filepath.Join(namespacePath, "device_nguid"), partitionUUID)
	if err != nil {
		return "", err
	}

	err = writeConfigValue(filepath.Join(namespacePath, "enable"), "1")
	if err != nil {
		return "", err
	}

	return namespacePath, nil
}

func configureHostAccess(subsystemPath string, hostIdentifier string) error {
	hostQualifiedName := getHostQualifiedName(hostIdentifier)
	rootHostsPath := filepath.Join(nvmeTargetRootPath, "hosts", hostQualifiedName)
	err := os.MkdirAll(rootHostsPath, configDirectoryPermission)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrCreateHostPath, err)
	}

	hostLinkPath := filepath.Join(subsystemPath, "allowed_hosts", hostQualifiedName)
	err = ensureSymlink(rootHostsPath, hostLinkPath)
	if err != nil {
		return err
	}

	err = writeConfigValue(filepath.Join(subsystemPath, "attr_allow_any_host"), "0")
	if err != nil {
		return err
	}

	return nil
}

func ensureSymlink(sourcePath string, targetPath string) error {
	linkInfo, err := os.Lstat(targetPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%w: %w", ErrStatSymlink, err)
	}

	//nolint:nestif // it is readable code
	if err == nil {
		if linkInfo.Mode()&os.ModeSymlink == 0 {
			return fmt.Errorf("%w: %s", ErrPathIsNotASymlink, targetPath)
		}

		existingTarget, err := os.Readlink(targetPath)
		if err != nil {
			return fmt.Errorf("%w: %w", ErrReadSymlink, err)
		}
		if !filepath.IsAbs(existingTarget) {
			existingTarget, err = filepath.Abs(filepath.Join(filepath.Dir(targetPath), existingTarget))
			if err != nil {
				return fmt.Errorf("%w: %w", ErrReadSymlink, err)
			}
		}
		if existingTarget == sourcePath {
			return nil
		}

		err = os.Remove(targetPath)
		if err != nil {
			return fmt.Errorf("%w: %w", ErrRemoveExistingSymlink, err)
		}
	}

	err = os.Symlink(sourcePath, targetPath)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrCreateSymlink, err)
	}

	return nil
}

func readConfigValue(path string) (string, error) {
	data, err := os.ReadFile(path) //nolint:gosec // it is ok to read file to compare the content
	if err != nil {
		return "", err
	}

	return strings.TrimSpace(string(data)), nil
}

func writeConfigValue(path string, value string) error {
	newData := []byte(value + "\n")
	existingData, err := os.ReadFile(path) //nolint:gosec // it is ok to read file to compare the content
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%w: %w", ErrWriteConfigValue, err)
	}

	if err == nil && bytes.Equal(existingData, newData) {
		return nil
	}

	err = os.WriteFile(path, newData, configFilePermission)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrWriteConfigValue, err)
	}

	return nil
}

func getHostQualifiedName(nodeID string) string {
	if nodeID == "" {
		return ""
	}

	return fmt.Sprintf("%s:%s", blkid.NVMEoFSubsystemPrefix, nodeID)
}

func connectRemotePartitions(
	ctx context.Context,
	volumeCRs []meshstorv1.MeshStorVolume,
	nodeID string,
	networkTCPAddresses map[string]string,
	networkRDMAAddresses map[string]string,
) ([]blkid.DeviceInfo, []blkid.DeviceInfo, error) {
	var emptyPartitionNames []blkid.DeviceInfo
	var connectedPartitionNames []blkid.DeviceInfo
	err := importPartitions(ctx, volumeCRs, nodeID, networkTCPAddresses, networkRDMAAddresses)
	if err != nil {
		return emptyPartitionNames, connectedPartitionNames, err
	}

	crPartitionsByNamespaceID := make(map[uint16][]meshstorv1.MeshStorVolumePartitionStatus, 0)
	for _, volumeCR := range volumeCRs {
		for _, remotePartition := range volumeCR.Status.Partitions {
			if remotePartition.State != partitionStateCreated && remotePartition.State != partitionStateSyncing && remotePartition.State != partitionStateSynced {
				continue
			}
			crPartitionsByNamespaceID[volumeCR.Spec.NVMEoFNamespaceID] = append(crPartitionsByNamespaceID[volumeCR.Spec.NVMEoFNamespaceID], remotePartition)
		}
	}

	mountedPartitions, err := blkid.ProcessAllDevices(ctx)
	if err != nil {
		return emptyPartitionNames, connectedPartitionNames, err
	}
	for _, mountedPartition := range mountedPartitions {
		if !strings.HasPrefix(mountedPartition.NVMEoFQualifiedName, blkid.NVMEoFSubsystemPrefix) {
			continue
		}
		crPartitions, found := crPartitionsByNamespaceID[mountedPartition.NVMEoFNamespaceID]
		if !found {
			continue
		}
		if len(mountedPartition.Holders) > 0 {
			continue
		}
		remoteNodeID := parseRemoteNodeIDFromNQN(mountedPartition.NVMEoFQualifiedName)
		if remoteNodeID == "" {
			continue
		}

		found = slices.ContainsFunc(crPartitions, func(partition meshstorv1.MeshStorVolumePartitionStatus) bool {
			return partition.NodeID == remoteNodeID && partition.PartitionUUID == mountedPartition.PartitionUUID
		})
		if !found {
			continue
		}

		eventsCounter := getMDPartitionEventsCounter(ctx, mountedPartition)
		if eventsCounter == "-1" {
			emptyPartitionNames = append(emptyPartitionNames, mountedPartition)
			continue
		}

		connectedPartitionNames = append(connectedPartitionNames, mountedPartition)
	}

	return emptyPartitionNames, connectedPartitionNames, nil
}

//nolint:funlen // it is long, but still readable
func importPartitions(
	ctx context.Context,
	volumeCRs []meshstorv1.MeshStorVolume,
	nodeID string,
	networkTCPAddresses map[string]string,
	networkRDMAAddresses map[string]string,
) error {
	// Get partitions for importing
	partitionsForImporting := make([]NVMEoFPartition, 0)
	for _, volumeCR := range volumeCRs {
		if volumeCR.Status.NodeName != nodeID {
			continue
		}
		for _, remotePartition := range volumeCR.Status.Partitions {
			if remotePartition.NodeID == nodeID {
				continue
			}
			if remotePartition.State != partitionStateCreated && remotePartition.State != partitionStateSynced && remotePartition.State != partitionStateSyncing {
				continue
			}
			transport, localAddress, remoteAddress, found := getTransportAndAddresses(
				networkTCPAddresses,
				networkRDMAAddresses,
				nodeID,
				volumeCR.Status.NodeName,
			)
			if !found {
				logErrorS(
					ctx, nil, "failed to find addresses which have connectivity",
					"pvc", volumeCR.Name,
					"networkTCPAddresses", networkTCPAddresses,
					"networkRDMAAddresses", networkRDMAAddresses,
					"nodeID", nodeID,
					"remoteNodeID", volumeCR.Status.NodeName,
				)

				continue
			}
			partitionsForImporting = append(partitionsForImporting, NVMEoFPartition{
				RemoteNodeID:      remotePartition.NodeID,
				PartitionUUID:     remotePartition.PartitionUUID,
				NVMEoFNamespaceID: volumeCR.Spec.NVMEoFNamespaceID,
				NVMEoFTransport:   transport,
				RemoteAddress:     remoteAddress,
				LocalAddress:      localAddress,
			})
		}
	}

	// Get mounted partitions
	mountedPartitions, err := blkid.ProcessAllDevices(ctx)
	if err != nil {
		return err
	}

	// Extract connected node IDs from mounted partitions
	connectedNodeIDs := make([]string, 0, len(mountedPartitions))
	for _, mountedPartition := range mountedPartitions {
		if !strings.HasPrefix(mountedPartition.NVMEoFQualifiedName, blkid.NVMEoFSubsystemPrefix) {
			continue
		}
		connectedNodeID := parseRemoteNodeIDFromNQN(mountedPartition.NVMEoFQualifiedName)
		if connectedNodeID == "" {
			continue
		}
		connectedNodeIDs = append(connectedNodeIDs, connectedNodeID)
	}
	logInfoS(ctx, "connected node IDs", "connectedNodeIDs", connectedNodeIDs)

	// Get partitions to connect
	partitionsToConnect := make([]NVMEoFPartition, 0, len(partitionsForImporting))
	for _, partitionForImporting := range partitionsForImporting {
		if slices.Contains(connectedNodeIDs, partitionForImporting.RemoteNodeID) {
			continue
		}
		partitionsToConnect = append(partitionsToConnect, partitionForImporting)
	}
	if len(partitionsToConnect) == 0 {
		return nil
	}
	logInfoS(ctx, "partitions to connect", "partitionsToConnect", partitionsToConnect)

	// Connect partitions
	for _, partitionForImporting := range partitionsToConnect {
		nvmePort := nvmeTCPPort
		if partitionForImporting.NVMEoFTransport == nvmeTransportRDMA {
			nvmePort = nvmeRDMAPort
		}
		commandArgs := []string{
			"nvme", "connect",
			"--trsvcid", nvmePort,
			"--hostnqn", getHostQualifiedName(nodeID),
			"--traddr", partitionForImporting.RemoteAddress,
			"--transport", partitionForImporting.NVMEoFTransport,
			"--nqn", fmt.Sprintf("%s:%s:%s:%s", blkid.NVMEoFSubsystemPrefix, partitionForImporting.NVMEoFTransport, partitionForImporting.RemoteNodeID, nodeID),
		}
		cmd := exec.CommandContext(ctx, commandArgs[0], commandArgs[1:]...) //nolint:gosec // ignore security risk, no user input
		output, err := cmd.CombinedOutput()
		if err != nil {
			logErrorS(
				ctx,
				err,
				"failed to connect to node",
				"nodeID", partitionForImporting.RemoteNodeID,
				"output", strings.TrimSuffix(string(output), "\n"),
				"commandArgs", strings.Join(commandArgs, " "),
			)

			continue
		}
		logInfoS(ctx, "connected node", "nodeID", partitionForImporting.RemoteNodeID)
	}

	return nil
}

func parseRemoteNodeIDFromNQN(nqn string) string {
	parts := strings.Split(nqn, ":")
	// nqn.2025-12.io.meshstor:tcp:source-node-id:target-node-id
	if len(parts) != 4 { //nolint:mnd // yes, magic number
		return ""
	}

	return parts[2] // source-node-id
}
