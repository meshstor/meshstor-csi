//go:build !linux || !cgo

package blkidprobe

import (
	"errors"
)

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
}

const (
	FSTYPE        = "TYPE"
	UUID          = "UUID"
	PARTUUID      = "PART_ENTRY_UUID"
	TypeDisk      = "disk"
	TypeLoop      = "loop"
	TransportNVME = "nvme"
)

// LookupValue is unsupported without linux+cgo.
func LookupValue(devPath string, tag string) (string, error) {
	return "", ErrUnsupported
}

// ProcessAllDevices probes all block devices. Unsupported on non-linux/non-cgo.
func ProcessAllDevices() ([]DeviceInfo, error) {
	return nil, ErrUnsupported
}

func GetDeviceType(name string) string {
	return ""
}

func GetDeviceTransport(name string) string {
	return ""
}
