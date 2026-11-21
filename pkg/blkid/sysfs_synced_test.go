// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package blkid //nolint:testpackage // patches unexported readSysfsFile

import (
	"math"
	"path/filepath"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
)

// TestGetMDDeviceSyncedPercent checks that the sync percentage is read from the
// array's sysfs sync_completed, for md and ms arrays, and is 0 for any word
// that is not "done / total".
//
//nolint:paralleltest // gomonkey patches package-level funcs
func TestGetMDDeviceSyncedPercent(t *testing.T) {
	tests := []struct {
		mdDeviceName string
		content      string
		want         float64
	}{
		{mdDeviceName: "md193", content: "none", want: 0},
		{mdDeviceName: "md193", content: "delayed", want: 0},
		{mdDeviceName: "md193", content: "", want: 0},
		{mdDeviceName: "md193", content: "0 / 612352", want: 0},
		{mdDeviceName: "md193", content: "31488 / 612352", want: 5.14},
		{mdDeviceName: "md193", content: "612352 / 612352", want: 100},
		{mdDeviceName: "md193", content: "5 / 0", want: 0},
		{mdDeviceName: "md193", content: "x / y", want: 0},
		{mdDeviceName: "ms7", content: "306176 / 612352", want: 50},
	}

	for _, tt := range tests {
		t.Run(tt.mdDeviceName+" "+tt.content, func(t *testing.T) {
			wantPath := filepath.Join(SysfsClassPath, tt.mdDeviceName, MDSysfsSubdir(tt.mdDeviceName), "sync_completed")
			patches := gomonkey.NewPatches()
			t.Cleanup(patches.Reset)
			patches.ApplyFunc(readSysfsFile, func(path string) string {
				if path != wantPath {
					t.Fatalf("read %s, want only %s", path, wantPath)
				}

				return tt.content
			})

			got := GetMDDeviceSyncedPercent(tt.mdDeviceName)
			if math.Abs(got-tt.want) > 0.01 {
				t.Fatalf("GetMDDeviceSyncedPercent(%s, %q) = %v, want %v", tt.mdDeviceName, tt.content, got, tt.want)
			}
		})
	}
}
