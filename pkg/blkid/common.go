// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package blkid

import "errors"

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
	MDEventsCounter        string
	MDState                string
	MDMembers              map[string]string
	LogicalSectorSize      uint16
	Holders                []string
}

const (
	FSUUID                = "UUID"
	PARTUUID              = "PART_ENTRY_UUID"
	TypeDisk              = "disk"
	TypeMD                = "md"
	TypeMD1               = "raid1"
	TypeLoop              = "loop"
	TypePartition         = "part"
	TransportNVME         = "nvme"
	TransportNVMEoF       = "nvmeof"
	NVMEoFSubsystemPrefix = "nqn.2025-12.io.meshstor"
)
