// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package blkid //nolint:testpackage // tests unexported memberSysfsDir/readMemberSlot

import (
	"testing"

	"github.com/agiledragon/gomonkey/v2"
)

// TestMemberSysfsDir locks the exact sysfs path that both getMDDeviceState and
// getMDMemberSlot build, so the getMDDeviceState refactor is provably
// behavior-preserving on the member-state classification path.
//
//nolint:paralleltest // gomonkey patches IsMDArrayName
func TestMemberSysfsDir(t *testing.T) {
	// md127 is the md array here; sysfs has no such device.
	patches := gomonkey.ApplyFunc(IsMDArrayName, func(name string) bool { return name == "md127" })
	defer patches.Reset()

	tests := []struct {
		name       string
		deviceName string
		holders    []string
		want       string
	}{
		{
			name:       "member of an md array",
			deviceName: "loop188",
			holders:    []string{"md127"},
			want:       "/sys/class/block/loop188/holders/md127/md/dev-loop188",
		},
		{
			name:       "device is itself an array",
			deviceName: "md127",
			holders:    []string{},
			want:       "",
		},
		{
			name:       "no md holder",
			deviceName: "nvme0n1p1",
			holders:    []string{"dm-0"},
			want:       "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := memberSysfsDir(tt.deviceName, tt.holders)
			if got != tt.want {
				t.Fatalf("memberSysfsDir(%q, %v) = %q, want %q", tt.deviceName, tt.holders, got, tt.want)
			}
		})
	}
}
