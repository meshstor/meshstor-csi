// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package mdraid //nolint:testpackage // mutates MSModulePath global

import (
	"os"
	"path/filepath"
	"testing"
)

//nolint:paralleltest // mutates MSModulePath global; table-driven cases
func TestModuleVersion(t *testing.T) {
	// In each case, an empty string means the corresponding sysfs file is
	// absent (the module is not loaded, or the kernel did not export the
	// attribute). readSysfsLine treats absent and empty-content identically.
	cases := []struct {
		name       string
		version    string
		srcVersion string
		want       string
	}{
		{name: "both present", version: "0.1.0-llbitmap-fixes\n", srcVersion: "FF7BC187002FCC164D7301D\n", want: "0.1.0-llbitmap-fixes (FF7BC187002FCC164D7301D)"},
		{name: "version only", version: "0.1.0-llbitmap-fixes\n", srcVersion: "", want: "0.1.0-llbitmap-fixes"},
		{name: "srcversion only", version: "", srcVersion: "FF7BC187002FCC164D7301D\n", want: "unknown (FF7BC187002FCC164D7301D)"},
		{name: "neither (module not loaded)", version: "", srcVersion: "", want: ""},
	}

	orig := MSModulePath
	defer func() { MSModulePath = orig }()

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			dir := t.TempDir()
			if testCase.version != "" {
				err := os.WriteFile(filepath.Join(dir, "version"), []byte(testCase.version), 0o600)
				if err != nil {
					t.Fatalf("write version: %v", err)
				}
			}
			if testCase.srcVersion != "" {
				err := os.WriteFile(filepath.Join(dir, "srcversion"), []byte(testCase.srcVersion), 0o600)
				if err != nil {
					t.Fatalf("write srcversion: %v", err)
				}
			}
			MSModulePath = dir

			got := ModuleVersion()
			if got != testCase.want {
				t.Errorf("ModuleVersion() = %q, want %q", got, testCase.want)
			}
		})
	}
}
