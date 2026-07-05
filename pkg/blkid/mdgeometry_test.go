// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package blkid //nolint:testpackage // tests unexported mdArrayGeometryFromDir

import (
	"os"
	"path/filepath"
	"testing"
)

// writeGeom builds a temp md dir with the given raid_disks/layout file contents
// ("" means omit the file so the read fails).
func writeGeom(t *testing.T, raidDisks, layout string) string {
	t.Helper()
	dir := t.TempDir()
	if raidDisks != "" {
		err := os.WriteFile(filepath.Join(dir, "raid_disks"), []byte(raidDisks+"\n"), 0o600)
		if err != nil {
			t.Fatal(err)
		}
	}
	if layout != "" {
		err := os.WriteFile(filepath.Join(dir, "layout"), []byte(layout+"\n"), 0o600)
		if err != nil {
			t.Fatal(err)
		}
	}

	return dir
}

func TestMDArrayGeometryFromDir(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		raidDisks     string
		layout        string
		wantRaidDisks int
		wantCopies    int
		wantOK        bool
	}{
		{"near n2 sw2", "4", "258", 4, 2, true},
		{"raid1", "2", "0", 2, 2, true}, // layout==0 → copies==raidDisks
		{"legacy far mode0", "4", "513", 0, 0, false},
		{"reshape raid_disks N (M)", "6 (4)", "258", 0, 0, false},
		{"reshape layout N (M)", "4", "258 (0)", 0, 0, false},
		{"missing raid_disks", "", "258", 0, 0, false},
		{"missing layout", "4", "", 0, 0, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := writeGeom(t, tt.raidDisks, tt.layout)
			gotRD, gotCopies, gotOK := mdArrayGeometryFromDir(dir)
			if gotRD != tt.wantRaidDisks || gotCopies != tt.wantCopies || gotOK != tt.wantOK {
				t.Fatalf("mdArrayGeometryFromDir = (%d, %d, %t), want (%d, %d, %t)",
					gotRD, gotCopies, gotOK, tt.wantRaidDisks, tt.wantCopies, tt.wantOK)
			}
		})
	}
}
