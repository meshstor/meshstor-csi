//go:build linux && cgo

package blkidprobe

/*
#cgo linux LDFLAGS: -lblkid -luuid
#include <blkid/blkid.h>
#include <stdlib.h>
*/
import "C"

import (
	"fmt"
	"path/filepath"
	"unsafe"
)

// LookupValue probes a block device (or image file) and returns a value for the given tag.
// Thanks to libblkid documentation for inspiration:
// https://www.kernel.org/pub/linux/utils/util-linux/v2.41/libblkid-docs/libblkid-Low-level-probing.html#blkid-probe-step-back
// If the probe succeeds but the tag is absent, this returns ErrTagNotFound.
func LookupValue(deviceName string, tag string) (string, error) {
	devicePath := filepath.Join("/dev", deviceName)
	err := validateLookupValueArgs(devicePath, tag)
	if err != nil {
		return "", err
	}

	cDevPath := C.CString(devicePath)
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
		return "", fmt.Errorf("%w for %s (rc=%d)", ErrProbeFailed, devicePath, int(rc))
	}

	var bufPtr *C.char
	cTag := C.CString(tag)
	defer C.free(unsafe.Pointer(cTag))

	cErr := C.blkid_probe_lookup_value(
		blkidProbe, cTag,
		(**C.char)(unsafe.Pointer(&bufPtr)),
		nil, //nolint:gocritic,nlreturn // nil is ok
	)
	if cErr != 0 {
		return "", fmt.Errorf("%w: %q on %s", ErrTagNotFound, tag, devicePath)
	}

	return C.GoString(bufPtr), nil
}
