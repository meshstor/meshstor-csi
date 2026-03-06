// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package csidriver

import (
	"encoding/json"
	"fmt"
	"runtime"
)

// These are set during build time via -ldflags.
//
//nolint:gochecknoglobals
var (
	driverVersion string
	gitCommit     string
	buildDate     string
)

// VersionInfo struct.
type VersionInfo struct {
	DriverVersion string `json:"driverVersion"`
	GitCommit     string `json:"gitCommit"`
	BuildDate     string `json:"buildDate"`
	GoVersion     string `json:"goVersion"`
	Compiler      string `json:"compiler"`
	Platform      string `json:"platform"`
}

// GetVersion returns VersionInfo.
func GetVersion() VersionInfo {
	return VersionInfo{
		DriverVersion: driverVersion,
		GitCommit:     gitCommit,
		BuildDate:     buildDate,
		GoVersion:     runtime.Version(),
		Compiler:      runtime.Compiler,
		Platform:      fmt.Sprintf("%s/%s", runtime.GOOS, runtime.GOARCH),
	}
}

// GetVersionJSON returns version in JSON.
func GetVersionJSON() (string, error) {
	info := GetVersion()

	marshalled, err := json.MarshalIndent(&info, "", "  ")
	if err != nil {
		return "", err
	}

	return string(marshalled), nil
}
