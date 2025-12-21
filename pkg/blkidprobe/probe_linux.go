//go:build linux && cgo

package blkidprobe

/*
#cgo linux LDFLAGS: -lblkid -luuid
#include <blkid/blkid.h>
#include <stdlib.h>
*/
import "C"

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"unsafe"
)

var (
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

var validTags = []string{ //nolint:gochecknoglobals // constant for validation
	"UUID",
	"UUID_SUB",
	"LABEL",
	"TYPE",
	"PART_ENTRY_SCHEME",
	"PART_ENTRY_NAME",
	"PART_ENTRY_UUID",
	"PART_ENTRY_TYPE",
	"PART_ENTRY_NUMBER",
	"PART_ENTRY_OFFSET",
	"PART_ENTRY_SIZE",
	"PART_ENTRY_DISK",
}

const (
	FSTYPE   = "TYPE"
	UUID     = "UUID"
	PARTUUID = "PART_ENTRY_UUID"
)

//nolint:revive // it is just long, not complex
func validateLookupValueArgs(devPath string, tag string) error {
	if devPath == "" {
		return ErrEmptyDevicePath
	}

	// Check if device path exists
	fileInfo, err := os.Stat(devPath)
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("%w: %s", ErrDevicePathNotExist, devPath)
		}

		return fmt.Errorf("%w: %s: %w", ErrStatDevicePathFailed, devPath, err)
	}

	// Check if device is a block device
	mode := fileInfo.Mode()
	if mode&os.ModeDevice == 0 || mode&os.ModeCharDevice != 0 {
		return fmt.Errorf("%w: %s", ErrNotBlockDevice, devPath)
	}

	// Check if device is writable
	// this is the most reliable privilege check (permission bits and capabilities differ across setups)
	f, err := os.OpenFile(devPath, os.O_RDWR, 0)
	if err != nil {
		return fmt.Errorf("%w: %s: %w", ErrNoReadWriteAccess, devPath, err)
	}
	err = f.Close()
	if err != nil {
		return fmt.Errorf("%w: %s: %w", ErrNoReadWriteAccess, devPath, err)
	}

	// Check if tag is valid
	if !slices.Contains(validTags, tag) {
		return fmt.Errorf("%w: %q", ErrInvalidTag, tag)
	}

	return nil
}

// LookupValue probes a block device (or image file) and returns a value for the given tag.
// it mimics code from https://www.kernel.org/pub/linux/utils/util-linux/v2.41/libblkid-docs/libblkid-Low-level-probing.html#blkid-probe-step-back
// If the probe succeeds but the tag is absent, this returns ErrTagNotFound.
func LookupValue(devPath string, tag string) (string, error) {
	err := validateLookupValueArgs(devPath, tag)
	if err != nil {
		return "", err
	}

	cDevPath := C.CString(devPath)
	defer C.free(unsafe.Pointer(cDevPath))

	blkidProbe := C.blkid_new_probe_from_filename(cDevPath)
	if blkidProbe == nil {
		return "", ErrCreateProbeFailed
	}
	defer C.blkid_free_probe(blkidProbe)

	// Be explicit about what we want from the probe:
	// - superblocks: UUID/LABEL/TYPE, etc.
	// - partitions: PARTUUID/PARTLABEL, etc. (partition-table metadata)
	_ = C.blkid_probe_enable_superblocks(blkidProbe, 1)
	_ = C.blkid_probe_set_superblocks_flags(blkidProbe, C.BLKID_SUBLKS_DEFAULT)
	_ = C.blkid_probe_enable_partitions(blkidProbe, 1)
	_ = C.blkid_probe_set_partitions_flags(blkidProbe, C.BLKID_PARTS_ENTRY_DETAILS)

	rc := C.blkid_do_safeprobe(blkidProbe)
	if rc != C.BLKID_PROBE_OK {
		return "", fmt.Errorf("%w for %s (rc=%d)", ErrProbeFailed, devPath, int(rc))
	}

	var bufPtr *C.char
	cTag := C.CString(tag)
	defer C.free(unsafe.Pointer(cTag))

	cErr := C.blkid_probe_lookup_value(
		blkidProbe, cTag,
		(**C.char)(unsafe.Pointer(&bufPtr)),
		nil, //nolint:gocritic,wsl_v5,nlreturn // nil is ok
	)
	if cErr != 0 {
		return "", fmt.Errorf("%w: %q on %s", ErrTagNotFound, tag, devPath)
	}

	return C.GoString(bufPtr), nil
}
