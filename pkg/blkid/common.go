// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package blkid

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
)

var (
	ErrUnsupported          = errors.New("blkid unsupported on this platform/build")
	ErrEmptyDevicePath      = errors.New("device path is empty")
	ErrDevicePathNotExist   = errors.New("device path does not exist")
	ErrNotBlockDevice       = errors.New("not a block device")
	ErrStatDevicePathFailed = errors.New("failed to stat device path")
	ErrNoReadWriteAccess    = errors.New("no read/write access to device path")
	ErrInvalidTag           = errors.New("invalid tag")
)

// DeviceInfo contains information about a block device.
type DeviceInfo struct {
	Name                   string
	DeviceType             string
	DeviceTransport        string
	DeviceTransportAddress string
	FSUUID                 string
	MDUUID                 string
	PartitionUUID          string
	ParentName             string
	Serial                 string
	Size                   uint64
	MultiQueue             uint16
	Model                  string
	MajMin                 string
	NVMEoFNamespaceID      uint16
	NVMEoFQualifiedName    string
	mdEventsCounter        string
	MDState                string
	MDMembers              map[string]string
	MDMembersTotal         uint16
	LogicalSectorSize      uint16
	Holders                []string
}

const (
	FSUUID                 = "UUID"
	PARTUUID               = "PART_ENTRY_UUID"
	TypeDisk               = "disk"
	TypeMD                 = "md"
	TypeMD1                = "raid1"
	TypeMD10               = "raid10"
	TypeLoop               = "loop"
	TypePartition          = "part"
	TransportNVME          = "nvme"
	TransportNVMEoF        = "nvmeof"
	NVMEoFSubsystemPrefix  = "nqn.2025-12.io.meshstor"
	MDEventsCounterUnknown = "unknown"
	MDEventsCounterEmpty   = "empty"
)

// IsMDDevice returns true if the device is an MD (software RAID) device of any level.
func (di *DeviceInfo) IsMDDevice() bool {
	return di.DeviceType == TypeMD || di.DeviceType == TypeMD1 || di.DeviceType == TypeMD10
}

func (di *DeviceInfo) GetMDEventsCounter(ctx context.Context) (string, error) {
	if di.mdEventsCounter != MDEventsCounterUnknown {
		return di.mdEventsCounter, nil
	}

	devicePath := filepath.Join("/dev", filepath.Base(di.Name))
	cmd := exec.CommandContext(ctx, "mdadm", "--examine", "--export", devicePath) //nolint:gosec // it should be safe with filepath.Base
	output, err := cmd.CombinedOutput()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
			expectedMsg := fmt.Sprintf("mdadm: No md superblock detected on %s.", devicePath)
			if strings.Contains(string(output), expectedMsg) {
				// device is not an MD device, treat as empty
				di.mdEventsCounter = MDEventsCounterEmpty
				return di.mdEventsCounter, nil
			}
		}

		return MDEventsCounterUnknown, err
	}

	for line := range strings.SplitSeq(string(output), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}

		key, value, found := strings.Cut(line, "=")
		if !found {
			continue
		}

		key = strings.TrimSpace(key)
		value = strings.TrimSpace(value)
		if key == "MD_EVENTS" {
			if value == "" || value == "0" {
				// if MD_EVENTS is 0, superblock is valid, but data is never written to it
				di.mdEventsCounter = MDEventsCounterEmpty
				return di.mdEventsCounter, nil //nolint:nlreturn
			}

			// real value found
			di.mdEventsCounter = value
			return di.mdEventsCounter, nil //nolint:nlreturn
		}
	}

	// if MD_EVENTS is not found, device does not contain a valid md superblock
	di.mdEventsCounter = MDEventsCounterEmpty
	return di.mdEventsCounter, nil //nolint:nlreturn
}
