// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package mdraid_test

import (
	"testing"

	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

// TestIsDeviceSyncInProgress verifies the sync barrier predicate: a
// redundancy-reducing action (a member-evicting --replace) must not be
// initiated while the array is mid recovery/resync. Reads the sysfs
// sync_action (MDAction); only "idle"/"" mean safe to act.
func TestIsDeviceSyncInProgress(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		action string
		want   bool
	}{
		{name: "idle", action: "idle", want: false},
		{name: "empty", action: "", want: false},
		{name: "recover", action: "recover", want: true},
		{name: "resync", action: "resync", want: true},
		{name: "reshape", action: "reshape", want: true},
		{name: "check", action: "check", want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := mdraid.IsDeviceSyncInProgress(blkid.DeviceInfo{MDAction: tt.action})
			if got != tt.want {
				t.Fatalf("IsDeviceSyncInProgress(%q) = %v, want %v", tt.action, got, tt.want)
			}
		})
	}
}
