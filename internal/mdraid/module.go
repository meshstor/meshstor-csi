// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package mdraid

import (
	"os"
	"path/filepath"
	"strings"
)

// MSModulePath is the sysfs directory for the ms kernel module. It is a var
// (not a const) so tests can point it at a temp directory, mirroring
// blkid.MSStatPath and nvmeof.SysModulePath.
//
//nolint:gochecknoglobals // make path configurable for testing
var MSModulePath = "/sys/module/ms_mod"

// ModuleVersion returns the loaded ms kernel module version composed from
// MSModulePath/version and MSModulePath/srcversion as "version (srcversion)".
//
// When a file is missing or unreadable (module not loaded, or the attribute is
// not exported):
//
//	version + srcversion -> "version (srcversion)"
//	version only         -> "version"
//	srcversion only      -> "unknown (srcversion)"
//	neither              -> ""  (module not loaded)
func ModuleVersion() string {
	version := readSysfsLine(filepath.Join(MSModulePath, "version"))
	sourceVersion := readSysfsLine(filepath.Join(MSModulePath, "srcversion"))

	if version == "" && sourceVersion == "" {
		return ""
	}
	if sourceVersion == "" {
		return version
	}
	if version == "" {
		version = "unknown"
	}

	return version + " (" + sourceVersion + ")"
}

// readSysfsLine reads a single-line sysfs attribute, trimming surrounding
// whitespace. It returns "" if the file is missing or unreadable.
func readSysfsLine(path string) string {
	data, err := os.ReadFile(path) //nolint:gosec // path is a fixed sysfs attribute under MSModulePath
	if err != nil {
		return ""
	}

	return strings.TrimSpace(string(data))
}
