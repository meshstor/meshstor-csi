// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package blkid //nolint:testpackage // tests unexported decodeRAID10/columnForSlot

import "testing"

func TestDecodeRAID10(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		layout     int
		wantCopies int
		wantOK     bool
	}{
		{"near n2", 258, 2, true},                                   // near=2, far=1, mode=0
		{"near n3", 259, 3, true},                                   // near=3, far=1, mode=0
		{"fixed f2", 1 | (2 << 8) | (2 << 17), 2, true},             // near=1, far=2, mode=2
		{"fixed o2", 1 | (2 << 8) | (1 << 16) | (2 << 17), 2, true}, // offset bit set, mode=2
		{"near+far fixed", 2 | (2 << 8) | (2 << 17), 4, true},       // near=2, far=2, mode=2
		{"legacy f2 mode0", 1 | (2 << 8), 2, false},                 // far=2, mode=0 → rotated → fail closed
		{"buggy mode1", 1 | (2 << 8) | (1 << 17), 2, false},         // far=2, mode=1 → fail closed
		{"degenerate copies==1", 257, 1, true},                      // near=1, far=1 → valid, no divide-by-zero
		{"invalid near==0 (256)", 256, 0, false},                    // far=1 branch but copies==0 → fail closed
		{"zero layout", 0, 0, false},                                // RAID1 sentinel; decodeRAID10 rejects it
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			gotCopies, gotOK := decodeRAID10(tt.layout)
			if gotCopies != tt.wantCopies || gotOK != tt.wantOK {
				t.Fatalf("decodeRAID10(%d) = (%d, %t), want (%d, %t)",
					tt.layout, gotCopies, gotOK, tt.wantCopies, tt.wantOK)
			}
		})
	}
}

func TestColumnForSlot(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		slot      int
		raidDisks int
		copies    int
		ok        bool
		want      int
	}{
		{"near sw2 rc2 slot0", 0, 4, 2, true, 1},
		{"near sw2 rc2 slot1", 1, 4, 2, true, 1},
		{"near sw2 rc2 slot2", 2, 4, 2, true, 2},
		{"near sw2 rc2 slot3", 3, 4, 2, true, 2},
		{"raid1 slot0", 0, 2, 2, true, 1}, // copies==raidDisks → column 1
		{"raid1 slot1", 1, 2, 2, true, 1},
		{"geometry invalid ok=false", 0, 4, 2, false, -1},
		{"copies zero", 0, 4, 0, true, -1},
		{"unpositioned slot", -1, 4, 2, true, -1},
		{"slot out of role space", 4, 4, 2, true, -1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := columnForSlot(tt.slot, tt.raidDisks, tt.copies, tt.ok)
			if got != tt.want {
				t.Fatalf("columnForSlot(%d, %d, %d, %t) = %d, want %d",
					tt.slot, tt.raidDisks, tt.copies, tt.ok, got, tt.want)
			}
		})
	}
}
