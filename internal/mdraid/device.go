// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package mdraid

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
)

// mdDeviceGlob is the glob pattern used to find existing md devices.
//
//nolint:gochecknoglobals // make pattern configurable for testing
var mdDeviceGlob = "/dev/md[0-9][0-9][0-9]*"

// CalculateNextDeviceName finds the next available md device name by scanning
// /dev/md[0-9][0-9][0-9]* and returning the next sequential number.
func CalculateNextDeviceName() string {
	files, err := filepath.Glob(mdDeviceGlob)
	if err != nil || len(files) == 0 {
		return "md101"
	}

	highestNumber := 100
	for _, file := range files {
		number := strings.TrimPrefix(filepath.Base(file), "md")
		numberInt, err := strconv.Atoi(number)
		if err != nil {
			continue
		}
		if numberInt > highestNumber {
			highestNumber = numberInt
		}
	}

	return fmt.Sprintf("md%d", highestNumber+1)
}
