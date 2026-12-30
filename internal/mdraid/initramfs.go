// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package mdraid

import (
	"fmt"
	"os"
	"strings"
)

// KernelCommandLinePath holds the command line the host booted with.
//
//nolint:gochecknoglobals // make path configurable for testing
var KernelCommandLinePath = "/proc/cmdline"

// InitramfsAssemblesEveryArray reports whether the host booted with rd.auto on,
// which makes a dracut initramfs assemble every md array it finds. An rd.md.uuid
// limits it to the listed arrays and rd.md off stops it, whatever rd.auto says.
// Like dracut, it takes any value but 0, no and off as on. Parameters built into
// the initramfs image are not seen.
func InitramfsAssemblesEveryArray() (bool, error) {
	commandLine, err := os.ReadFile(KernelCommandLinePath)
	if err != nil {
		return false, fmt.Errorf("failed to read the kernel command line: %w", err)
	}

	assembles := false
	for parameter := range strings.FieldsSeq(string(commandLine)) {
		name, value, _ := strings.Cut(parameter, "=")
		isOff := value == "0" || value == "no" || value == "off"
		switch {
		case name == "rd.auto":
			assembles = !isOff
		case name == "rd.md.uuid", name == "rd.md" && isOff:
			return false, nil
		default:
		}
	}

	return assembles, nil
}
