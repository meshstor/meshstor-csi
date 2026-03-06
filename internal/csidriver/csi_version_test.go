// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package csidriver //nolint:testpackage // it tests internal functions

import (
	"encoding/json"
	"runtime"
	"strings"
	"testing"
)

//nolint:paralleltest // paralleltest is flaky because of changing sysfs
func TestGetVersion(t *testing.T) {
	originalDriverVersion := driverVersion
	originalGitCommit := gitCommit
	originalBuildDate := buildDate
	driverVersion = "test-driver-version"
	gitCommit = "test-git-commit"
	buildDate = "2026-02-04"
	t.Cleanup(func() {
		driverVersion = originalDriverVersion
		gitCommit = originalGitCommit
		buildDate = originalBuildDate
	})

	versionInfo := GetVersion()
	if versionInfo.DriverVersion != driverVersion {
		t.Fatalf("DriverVersion=%q, want %q", versionInfo.DriverVersion, driverVersion)
	}
	if versionInfo.GitCommit != gitCommit {
		t.Fatalf("GitCommit=%q, want %q", versionInfo.GitCommit, gitCommit)
	}
	if versionInfo.BuildDate != buildDate {
		t.Fatalf("BuildDate=%q, want %q", versionInfo.BuildDate, buildDate)
	}
	if versionInfo.GoVersion == "" {
		t.Fatal("GoVersion is empty")
	}
	if versionInfo.Compiler == "" {
		t.Fatal("Compiler is empty")
	}
	expectedPlatform := runtime.GOOS + "/" + runtime.GOARCH
	if versionInfo.Platform != expectedPlatform {
		t.Fatalf("Platform=%q, want %q", versionInfo.Platform, expectedPlatform)
	}
}

//nolint:paralleltest // paralleltest is flaky because of changing sysfs
func TestGetVersionJSON(t *testing.T) {
	originalDriverVersion := driverVersion
	originalGitCommit := gitCommit
	originalBuildDate := buildDate
	driverVersion = "json-driver-version"
	gitCommit = "json-git-commit"
	buildDate = "2026-02-04"
	t.Cleanup(func() {
		driverVersion = originalDriverVersion
		gitCommit = originalGitCommit
		buildDate = originalBuildDate
	})

	jsonString, err := GetVersionJSON()
	if err != nil {
		t.Fatalf("GetVersionJSON returned error: %v", err)
	}
	if !strings.Contains(jsonString, driverVersion) {
		t.Fatalf("GetVersionJSON missing driverVersion %q", driverVersion)
	}

	var versionInfo VersionInfo
	err = json.Unmarshal([]byte(jsonString), &versionInfo)
	if err != nil {
		t.Fatalf("json.Unmarshal returned error: %v", err)
	}
	if versionInfo.DriverVersion != driverVersion {
		t.Fatalf("DriverVersion=%q, want %q", versionInfo.DriverVersion, driverVersion)
	}
	if versionInfo.GitCommit != gitCommit {
		t.Fatalf("GitCommit=%q, want %q", versionInfo.GitCommit, gitCommit)
	}
	if versionInfo.BuildDate != buildDate {
		t.Fatalf("BuildDate=%q, want %q", versionInfo.BuildDate, buildDate)
	}
}
