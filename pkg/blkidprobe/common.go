package blkidprobe

import "errors"

var (
	ErrUnsupported          = errors.New("blkidprobe unsupported on this platform/build")
	ErrEmptyDevicePath      = errors.New("device path is empty")
	ErrDevicePathNotExist   = errors.New("device path does not exist")
	ErrNotBlockDevice       = errors.New("not a block device")
	ErrStatDevicePathFailed = errors.New("failed to stat device path")
	ErrNoReadWriteAccess    = errors.New("no read/write access to device path")
	ErrInvalidTag           = errors.New("invalid tag")
	ErrCreateProbeFailed    = errors.New("failed to create new blkid probe")
	ErrProbeFailed          = errors.New("blkid probe error")
	ErrTagNotFound          = errors.New("blkid tag not found")
)

// DeviceInfo contains information about a block device.
type DeviceInfo struct {
	Name         string
	DevType      string
	DevTransport string
	UUID         string
	PartUUID     string
	ParentName   string
	Serial       string
	MajMin       string
	StartSector  uint64
	SizeSectors  uint64
}

const (
	FSTYPE        = "TYPE"
	UUID          = "UUID"
	PARTUUID      = "PART_ENTRY_UUID"
	TypeDisk      = "disk"
	TypeLoop      = "loop"
	TypePartition = "part"
	TransportNVME = "nvme"
)
