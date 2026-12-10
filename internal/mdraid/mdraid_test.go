// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package mdraid //nolint:testpackage // tests buildCreateArgs which is unexported

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"

	"github.com/agiledragon/gomonkey/v2"

	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

//nolint:funlen // table-driven test with verbose fixtures
func TestBuildCreateArgs(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name            string
		deviceName      string
		uuid            string
		replicaCount    int
		stripeWidth     int
		subsystem       string
		bitmap          string
		partitions      []string
		wantPrefix      []string
		wantContains    []string
		wantNotContains []string
		wantTail        []string
	}{
		{
			name:         "raid1_auto_internal",
			deviceName:   "md101",
			uuid:         "11111111-1111-1111-1111-111111111111",
			replicaCount: 2,
			stripeWidth:  1,
			subsystem:    "auto",
			bitmap:       "internal",
			partitions:   []string{"/dev/nvme0n1p1", "/dev/nvme1n1p1"},
			wantPrefix:   []string{"mdadm", "--subsys=auto", "--verbose", "--create", "--level=1"},
			wantContains: []string{
				"--bitmap=internal", "--bitmap-chunk=128M", "--consistency-policy=bitmap",
				"--metadata=1.2", "--homehost=any", "--assume-clean",
				"--uuid", "11111111-1111-1111-1111-111111111111",
			},
			wantNotContains: []string{"--failfast"},
			wantTail:        []string{"/dev/md101", "/dev/nvme0n1p1", "/dev/nvme1n1p1"},
		},
		{
			name:            "raid1_ms_lockless_no_chunk_layout",
			deviceName:      "ms101",
			uuid:            "22222222-2222-2222-2222-222222222222",
			replicaCount:    2,
			stripeWidth:     1,
			subsystem:       "ms",
			bitmap:          "lockless",
			partitions:      []string{"/dev/nvme0n1p1", "/dev/nvme1n1p1"},
			wantPrefix:      []string{"mdadm", "--subsys=ms", "--verbose", "--create", "--level=1"},
			wantContains:    []string{"--bitmap=lockless"},
			wantNotContains: []string{"--chunk=64", "--layout=n2"},
			wantTail:        []string{"/dev/ms101", "/dev/nvme0n1p1", "/dev/nvme1n1p1"},
		},
		{
			name:         "raid10_md_internal_layout_n2",
			deviceName:   "md102",
			uuid:         "33333333-3333-3333-3333-333333333333",
			replicaCount: 2,
			stripeWidth:  2,
			subsystem:    "md",
			bitmap:       "internal",
			partitions:   []string{"/dev/a", "/dev/b", "/dev/c", "/dev/d"},
			wantPrefix:   []string{"mdadm", "--subsys=md", "--verbose", "--create", "--level=10"},
			wantContains: []string{"--bitmap=internal", "--chunk=64", "--layout=n2"},
			wantTail:     []string{"/dev/md102", "/dev/a", "/dev/b", "/dev/c", "/dev/d"},
		},
		{
			name:         "raid10_degraded_pads_missing",
			deviceName:   "md103",
			uuid:         "44444444-4444-4444-4444-444444444444",
			replicaCount: 1,
			stripeWidth:  2,
			subsystem:    "auto",
			bitmap:       "internal",
			partitions:   []string{"/dev/a", "/dev/b"},
			wantPrefix:   []string{"mdadm", "--subsys=auto", "--verbose", "--create", "--level=10"},
			wantContains: []string{"--raid-devices=4"},
			wantTail:     []string{"/dev/md103", "/dev/a", "/dev/b", "missing", "missing"},
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			got, err := buildCreateArgs(testCase.deviceName, testCase.uuid, testCase.replicaCount, testCase.stripeWidth, testCase.subsystem, testCase.bitmap, testCase.partitions)
			if err != nil {
				t.Fatalf("buildCreateArgs returned error: %v", err)
			}

			if len(got) < len(testCase.wantPrefix) {
				t.Fatalf("args too short: %v", got)
			}
			if !reflect.DeepEqual(got[:len(testCase.wantPrefix)], testCase.wantPrefix) {
				t.Fatalf("prefix: got %v, want %v", got[:len(testCase.wantPrefix)], testCase.wantPrefix)
			}

			for _, needle := range testCase.wantContains {
				if !slices.Contains(got, needle) {
					t.Fatalf("missing %q in %v", needle, got)
				}
			}
			for _, forbid := range testCase.wantNotContains {
				if slices.Contains(got, forbid) {
					t.Fatalf("unexpected %q in %v", forbid, got)
				}
			}

			if len(got) < len(testCase.wantTail) {
				t.Fatalf("args too short for tail: %v", got)
			}
			tail := got[len(got)-len(testCase.wantTail):]
			if !reflect.DeepEqual(tail, testCase.wantTail) {
				t.Fatalf("tail: got %v, want %v", tail, testCase.wantTail)
			}
		})
	}
}

func TestBuildAddArgs(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name          string
		deviceName    string
		partitionPath string
		reAdd         bool
		slot          int
		want          []string
	}{
		{
			name:          "add without slot omits --slot",
			deviceName:    "md0",
			partitionPath: "/dev/nvme2n1",
			reAdd:         false,
			slot:          -1,
			want:          []string{"mdadm", "--subsys=md", "--verbose", "--manage", "--add", "/dev/md0", "/dev/nvme2n1"},
		},
		{
			name:          "add with slot inserts --slot before the partition",
			deviceName:    "md0",
			partitionPath: "/dev/nvme2n1",
			reAdd:         false,
			slot:          1,
			want:          []string{"mdadm", "--subsys=md", "--verbose", "--manage", "--add", "/dev/md0", "--slot", "1", "/dev/nvme2n1"},
		},
		{
			name:          "re-add without slot uses --re-add",
			deviceName:    "ms0",
			partitionPath: "/dev/nvme2n1",
			reAdd:         true,
			slot:          -1,
			want:          []string{"mdadm", "--subsys=ms", "--verbose", "--manage", "--re-add", "/dev/ms0", "/dev/nvme2n1"},
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			got := buildAddArgs(testCase.deviceName, testCase.partitionPath, testCase.reAdd, testCase.slot)
			if !slices.Equal(got, testCase.want) {
				t.Fatalf("buildAddArgs = %v, want %v", got, testCase.want)
			}
		})
	}
}

//nolint:paralleltest // gomonkey patches a package-level func
func TestAddMemberAndReplaceMemberRefuseAnMDArrayThatIsNotProven(t *testing.T) {
	asked := []string{}
	patches := gomonkey.ApplyFunc(blkid.IsMDDeviceProvenNotBroken, func(_ context.Context, mdDeviceName string) bool {
		asked = append(asked, mdDeviceName)

		return false
	})
	defer patches.Reset()

	ctx := context.Background()
	errs := []error{
		AddMember(ctx, "md901", "/dev/absent-partition", false, 0),
		AddMember(ctx, "md901", "/dev/absent-partition", true, -1),
		ReplaceMember(ctx, "ms902", "absent-old", "absent-new"),
	}
	for i, err := range errs {
		if !errors.Is(err, ErrMDArrayNotProven) {
			t.Errorf("call %d: got %v, want ErrMDArrayNotProven", i, err)
		}
	}
	want := []string{"md901", "md901", "ms902"}
	if !slices.Equal(asked, want) {
		t.Errorf("asked %v, want %v", asked, want)
	}
}

func TestBuildAssembleArgs_Force(t *testing.T) {
	t.Parallel()

	plain := []string{"mdadm", "--subsys=ms", "--verbose", "--assemble", "--run", "/dev/ms0", "/dev/nvme1n1p1", "/dev/nvme2n1p1"}
	forced := []string{"mdadm", "--subsys=ms", "--verbose", "--assemble", "--run", "--force", "/dev/ms0", "/dev/nvme1n1p1", "/dev/nvme2n1p1"}
	partitions := []string{"/dev/nvme1n1p1", "/dev/nvme2n1p1"}

	if got := buildAssembleArgs("ms0", partitions, false); !slices.Equal(got, plain) {
		t.Fatalf("plain = %v, want %v", got, plain)
	}
	if got := buildAssembleArgs("ms0", partitions, true); !slices.Equal(got, forced) {
		t.Fatalf("forced = %v, want %v", got, forced)
	}
}
