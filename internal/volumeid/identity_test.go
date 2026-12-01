// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volumeid_test

import (
	"errors"
	"math/rand/v2"
	"reflect"
	"strings"
	"testing"

	"github.com/agiledragon/gomonkey/v2"

	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

func TestIsValidVolumeID(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		in   string
		want bool
	}{
		{name: "valid_1", in: "pvc-f8ed0ca4-7ec5-4f9d-a2b2-d0ce6d8497fb", want: true},
		{name: "valid_2", in: "pvc-1c01bb77-7fc3-48be-9190-5d90c6b73298", want: true},
		{name: "valid_3", in: "pvc-00b37c01-6223-44a4-9b2a-07d927c803a7", want: true},

		{name: "empty", in: "", want: false},
		{name: "no_prefix", in: "f8ed0ca4-7ec5-4f9d-a2b2-d0ce6d8497fb", want: false},
		{name: "wrong_prefix", in: "pvx-f8ed0ca4-7ec5-4f9d-a2b2-d0ce6d8497fb", want: false},
		{name: "wrong_length_short", in: "pvc-f8ed0ca4-7ec5-4f9d-a2b2-d0ce6d8497f", want: false},
		{name: "wrong_length_long", in: "pvc-f8ed0ca4-7ec5-4f9d-a2b2-d0ce6d8497fbb", want: false},
		{name: "missing_dashes", in: "pvc-f8ed0ca47ec54f9da2b2d0ce6d8497fb", want: false},
		{name: "bad_dash_positions", in: "pvc-f8ed0ca4_7ec5-4f9d-a2b2-d0ce6d8497fb", want: false},
		{name: "non_hex", in: "pvc-f8ed0ca4-7ec5-4f9d-a2b2-d0ce6d8497fz", want: false},
		{name: "uppercase_rejected", in: "pvc-F8ED0CA4-7EC5-4F9D-A2B2-D0CE6D8497FB", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := volumeid.IsValidVolumeID(tt.in)
			if got != tt.want {
				t.Fatalf("IsValidVolumeID(%q)=%v, want %v", tt.in, got, tt.want)
			}
		})
	}
}

func TestGetFilesystemUUID(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "valid_example",
			in:   "pvc-00b37c01-6223-44a4-9b2a-07d927c803a7",
			want: volumeid.FSPrefix + "6223-44a4-9b2a-07d927c803a7",
		},
		{
			name: "valid_another",
			in:   "pvc-f8ed0ca4-7ec5-4f9d-a2b2-d0ce6d8497fb",
			want: volumeid.FSPrefix + "7ec5-4f9d-a2b2-d0ce6d8497fb",
		},
		{
			name: "invalid_empty",
			in:   "",
			want: "",
		},
		{
			name: "invalid_format",
			in:   "pvc-invalid-uuid-format",
			want: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := volumeid.GetFilesystemUUID(tt.in)
			if got != tt.want {
				t.Fatalf("GetFilesystemUUID(%q)=%q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestNewPartitionIdentity(t *testing.T) {
	t.Parallel()

	const vid = "pvc-00b37c01-6223-44a4-9b2a-07d927c803a7"

	t.Run("first_partition_yy_01", func(t *testing.T) {
		t.Parallel()
		uuid, label, err := volumeid.NewPartitionIdentity(vid, nil, nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !strings.HasPrefix(uuid, "77777701-") {
			t.Errorf("uuid %q: want YY=01 prefix 77777701-", uuid)
		}
		if !strings.HasSuffix(uuid, "-44a4-9b2a-07d927c803a7") {
			t.Errorf("uuid %q: want volume suffix", uuid)
		}
		if len(uuid) != 36 {
			t.Errorf("uuid %q len=%d, want 36", uuid, len(uuid))
		}
		if !strings.HasPrefix(label, "meshstor-01-") {
			t.Errorf("label %q: want meshstor-01- prefix", label)
		}
		if !strings.HasSuffix(label, "-pvc-00b37c01-6223") {
			t.Errorf("label %q: want -pvc-00b37c01-6223 suffix", label)
		}
		if len(label) != 34 {
			t.Errorf("label %q len=%d, want 34", label, len(label))
		}
		// YY and XXXX shared between uuid and label.
		if uuid[6:8] != label[9:11] {
			t.Errorf("YY mismatch: uuid %q vs label %q", uuid, label)
		}
		if uuid[9:13] != label[12:16] {
			t.Errorf("XXXX mismatch: uuid %q vs label %q", uuid, label)
		}
	})

	t.Run("gap_fill_minimal_unused", func(t *testing.T) {
		t.Parallel()
		existing := []blkid.DeviceInfo{
			{PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7"},
			{PartitionUUID: "77777703-bbbb-44a4-9b2a-07d927c803a7"},
		}
		uuid, _, err := volumeid.NewPartitionIdentity(vid, existing, nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if uuid[6:8] != "02" {
			t.Errorf("uuid %q: want gap-filled YY=02", uuid)
		}
	})

	t.Run("invalid_volume_id", func(t *testing.T) {
		t.Parallel()
		_, _, err := volumeid.NewPartitionIdentity("pvc-invalid", nil, nil)
		if err == nil {
			t.Fatal("want error for invalid volume ID")
		}
	})
}

// patchRandomDraws makes rand.Uint32 return draws in order, repeating the last
// one, and counts the calls.
func patchRandomDraws(t *testing.T, draws ...uint32) *int {
	t.Helper()
	calls := 0
	patches := gomonkey.ApplyFunc(rand.Uint32, func() uint32 {
		draw := draws[min(calls, len(draws)-1)]
		calls++

		return draw
	})
	t.Cleanup(patches.Reset)

	return &calls
}

// The first draw rebuilds u1, a quarantined partition of the same column on
// this node: the creator draws again and keeps the YY.
//
//nolint:paralleltest // gomonkey patches rand.Uint32 process-wide
func TestNewPartitionIdentity_AvoidsTakenUUID(t *testing.T) {
	const vid = "pvc-00b37c01-6223-44a4-9b2a-07d927c803a7"
	const quarantinedUUID = "77777701-1111-44a4-9b2a-07d927c803a7"
	patchRandomDraws(t, 0x1111, 0x2222, 0x1111, 0x2222)

	uuid, label, err := volumeid.NewPartitionIdentity(vid, nil, map[string]bool{quarantinedUUID: true})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if uuid != "77777701-2222-44a4-9b2a-07d927c803a7" || label != "meshstor-01-2222-pvc-00b37c01-6223" {
		t.Fatalf("got (%q, %q), want the second draw in column 01", uuid, label)
	}

	uuid, label, err = volumeid.NewReplacementPartitionIdentity(vid, 1, map[string]bool{quarantinedUUID: true})
	if err != nil {
		t.Fatalf("replacement: unexpected error: %v", err)
	}
	if uuid != "77777701-2222-44a4-9b2a-07d927c803a7" || label != "meshstor-01-2222-pvc-00b37c01-6223" {
		t.Fatalf("replacement: got (%q, %q), want the second draw in column 01", uuid, label)
	}
}

// A creator that keeps rebuilding a taken UUID gives up after 16 draws.
//
//nolint:paralleltest // gomonkey patches rand.Uint32 process-wide
func TestNewPartitionIdentity_GivesUpAfter16Draws(t *testing.T) {
	const vid = "pvc-00b37c01-6223-44a4-9b2a-07d927c803a7"
	const quarantinedUUID = "77777701-1111-44a4-9b2a-07d927c803a7"
	calls := patchRandomDraws(t, 0x1111)

	uuid, label, err := volumeid.NewPartitionIdentity(vid, nil, map[string]bool{quarantinedUUID: true})
	if !errors.Is(err, volumeid.ErrPartitionIdentityTaken) {
		t.Fatalf("err = %v, want ErrPartitionIdentityTaken", err)
	}
	if uuid != "" || label != "" {
		t.Fatalf("got (%q, %q), want no identity", uuid, label)
	}
	if *calls != 16 {
		t.Fatalf("draws = %d, want 16", *calls)
	}
}

func TestNewReplacementPartitionIdentity(t *testing.T) {
	t.Parallel()

	const vid = "pvc-00b37c01-6223-44a4-9b2a-07d927c803a7"

	t.Run("pins_yy", func(t *testing.T) {
		t.Parallel()
		uuid, label, err := volumeid.NewReplacementPartitionIdentity(vid, 7, nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if uuid[6:8] != "07" {
			t.Errorf("uuid %q: want pinned YY=07", uuid)
		}
		if label[9:11] != "07" {
			t.Errorf("label %q: want pinned YY=07", label)
		}
	})

	t.Run("rejects_out_of_range", func(t *testing.T) {
		t.Parallel()
		for _, yy := range []int{0, 100} {
			_, _, err := volumeid.NewReplacementPartitionIdentity(vid, yy, nil)
			if err == nil {
				t.Errorf("yy=%d: want error", yy)
			}
		}
	})
}

func TestGetMDDeviceUUID(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "valid_example",
			in:   "pvc-00b37c01-6223-44a4-9b2a-07d927c803a7",
			want: volumeid.MDPrefix + "6223-44a4-9b2a-07d927c803a7",
		},
		{
			name: "invalid_empty",
			in:   "",
			want: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := volumeid.GetMDDeviceUUID(tt.in)
			if got != tt.want {
				t.Errorf("GetMDDeviceUUID(%q)=%q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestIsMeshstorMDUUID(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		in   string
		want bool
	}{
		{name: "meshstor_md_uuid", in: volumeid.MDPrefix + "6223-44a4-9b2a-07d927c803a7", want: true},
		{name: "empty", in: "", want: false},
		{name: "non_meshstor_uuid", in: "12345678-1234-1234-1234-123456789abc", want: false},
		{name: "partition_prefix", in: volumeid.PartitionPrefix + "abcd-44a4-9b2a-07d927c803a7", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := volumeid.IsMeshstorMDUUID(tt.in)
			if got != tt.want {
				t.Fatalf("IsMeshstorMDUUID(%q)=%v, want %v", tt.in, got, tt.want)
			}
		})
	}
}

func TestIsMDUUIDMatch(t *testing.T) {
	t.Parallel()

	meshstorUUID1 := volumeid.MDPrefix + "6223-44a4-9b2a-07d927c803a7" // 77777801-6223-44a4-9b2a-07d927c803a7
	meshstorUUID1Colon := "77777801:622344a4:9b2a07d9:27c803a7"        // mdadm --detail form of meshstorUUID1
	meshstorUUID2 := volumeid.MDPrefix + "aaaa-bbbb-cccc-dddddddddddd"
	foreignUUID := "12345678-1234-1234-1234-123456789abc"

	tests := []struct {
		name    string
		mdUUIDA string
		mdUUIDB string
		want    bool
	}{
		{name: "matching_meshstor", mdUUIDA: meshstorUUID1, mdUUIDB: meshstorUUID1, want: true},
		{name: "mismatched_meshstor", mdUUIDA: meshstorUUID1, mdUUIDB: meshstorUUID2, want: false},
		// Strict equality: a foreign UUID matches only itself, never a meshstor UUID.
		{name: "foreign_matches_itself", mdUUIDA: foreignUUID, mdUUIDB: foreignUUID, want: true},
		{name: "foreign_vs_meshstor", mdUUIDA: foreignUUID, mdUUIDB: meshstorUUID1, want: false},
		{name: "empty_vs_meshstor", mdUUIDA: "", mdUUIDB: meshstorUUID1, want: false},
		{name: "both_empty", mdUUIDA: "", mdUUIDB: "", want: true},
		// Representation-agnostic: mdadm's colon form equals sysfs's dash form of the same array.
		{name: "colon_vs_dash_same", mdUUIDA: meshstorUUID1Colon, mdUUIDB: meshstorUUID1, want: true},
		{name: "colon_vs_dash_different", mdUUIDA: meshstorUUID1Colon, mdUUIDB: meshstorUUID2, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := volumeid.IsMDUUIDMatch(tt.mdUUIDA, tt.mdUUIDB)
			if got != tt.want {
				t.Fatalf("IsMDUUIDMatch(%q, %q)=%v, want %v", tt.mdUUIDA, tt.mdUUIDB, got, tt.want)
			}
		})
	}
}

func TestPartitionUUIDSeq(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in     string
		wantN  int
		wantOK bool
	}{
		{"77777701-ab73-44a4-9b2a-07d927c803a7", 1, true},
		{"77777799-ab73-44a4-9b2a-07d927c803a7", 99, true},
		{"77777700-ab73-44a4-9b2a-07d927c803a7", 0, false}, // YY=00 invalid
		{"77777801-6223-44a4-9b2a-07d927c803a7", 0, false}, // MD family
		{"77777901-6223-44a4-9b2a-07d927c803a7", 0, false}, // FS family
		{"7777770a-ab73-44a4-9b2a-07d927c803a7", 0, false}, // non-decimal YY
		{"12345678-ab73-44a4-9b2a-07d927c803a7", 0, false}, // foreign
		{"77777701-ab73-44a4-9b2a", 0, false},              // too short
		{"", 0, false},
	}
	for _, c := range cases {
		gotN, gotOK := volumeid.PartitionUUIDSeq(c.in)
		if gotN != c.wantN || gotOK != c.wantOK {
			t.Errorf("PartitionUUIDSeq(%q)=(%d,%v), want (%d,%v)", c.in, gotN, gotOK, c.wantN, c.wantOK)
		}
	}
}

func TestParseLabelVolumePrefix(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in       string
		wantPref string
		wantOK   bool
	}{
		{"meshstor-01-ab73-pvc-00b37c01-6223", "pvc-00b37c01-6223", true},
		{"meshstor-42-dead-pvc-deadbeef-0000", "pvc-deadbeef-0000", true},
		{"meshstor-0001-pvc-00b37c01-6223", "", false}, // old format rejected
		{"other-01-ab73-pvc-00b37c01-6223", "", false},
		{"meshstor-01-XXXX-pvc-00b37c01-6223", "", false}, // non-hex XXXX
		{"meshstor-01-ab73-xxx-00b37c01-6223", "", false}, // not pvc-
		{"", "", false},
	}
	for _, c := range cases {
		gotPref, gotOK := volumeid.ParseLabelVolumePrefix(c.in)
		if gotPref != c.wantPref || gotOK != c.wantOK {
			t.Errorf("ParseLabelVolumePrefix(%q)=(%q,%v), want (%q,%v)", c.in, gotPref, gotOK, c.wantPref, c.wantOK)
		}
	}
}

func TestDetectorsMutuallyExclusive(t *testing.T) {
	t.Parallel()
	part := volumeid.PartitionPrefix + "01-ab73-44a4-9b2a-07d927c803a7"
	mdUUID := volumeid.MDPrefix + "6223-44a4-9b2a-07d927c803a7"
	fsUUID := volumeid.FSPrefix + "6223-44a4-9b2a-07d927c803a7"

	if _, ok := volumeid.PartitionUUIDSeq(part); !ok {
		t.Error("partition UUID should parse as partition")
	}
	if _, ok := volumeid.PartitionUUIDSeq(mdUUID); ok {
		t.Error("MD UUID must not parse as partition")
	}
	if _, ok := volumeid.PartitionUUIDSeq(fsUUID); ok {
		t.Error("FS UUID must not parse as partition")
	}
	if volumeid.IsMeshstorMDUUID(part) {
		t.Error("partition UUID must not be detected as MD")
	}
	if !volumeid.IsMeshstorMDUUID(mdUUID) {
		t.Error("MD UUID must be detected as MD")
	}
}

func TestPartitionUUIDSuffix(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "valid_meshstor_uuid",
			in:   "77777770-4cd7-492c-addd-e06455a5c2bd",
			want: "492c-addd-e06455a5c2bd",
		},
		{
			name: "valid_meshstor_uuid_other",
			in:   "77777770-9db7-492c-addd-e06455a5c2bd",
			want: "492c-addd-e06455a5c2bd",
		},
		{
			name: "wrong_prefix",
			in:   "12345678-4cd7-492c-addd-e06455a5c2bd",
			want: "",
		},
		{
			name: "too_short",
			in:   "77777770-4cd7-492c-addd",
			want: "",
		},
		{
			name: "too_long",
			in:   "77777770-4cd7-492c-addd-e06455a5c2bdEXTRA",
			want: "",
		},
		{
			name: "empty",
			in:   "",
			want: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := volumeid.PartitionUUIDSuffix(tt.in)
			if got != tt.want {
				t.Fatalf("PartitionUUIDSuffix(%q)=%q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestPartitionUUIDFragment(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "valid_meshstor_uuid",
			in:   "77777770-4cd7-492c-addd-e06455a5c2bd",
			want: "4cd7",
		},
		{
			name: "valid_meshstor_uuid_other",
			in:   "77777770-9db7-492c-addd-e06455a5c2bd",
			want: "9db7",
		},
		{
			name: "wrong_prefix",
			in:   "12345678-4cd7-492c-addd-e06455a5c2bd",
			want: "",
		},
		{
			name: "too_short",
			in:   "77777770-4cd7-492c-addd",
			want: "",
		},
		{
			name: "empty",
			in:   "",
			want: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := volumeid.PartitionUUIDFragment(tt.in)
			if got != tt.want {
				t.Fatalf("PartitionUUIDFragment(%q)=%q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestMirrorColumn(t *testing.T) {
	t.Parallel()
	const (
		uuidYY1 = "77777701-ab73-44a4-9b2a-07d927c803a7" // decodes to YY=1
		uuidYY2 = "77777702-ab73-44a4-9b2a-07d927c803a7" // decodes to YY=2
		corrupt = "not-a-meshstor-uuid"                  // undecodable
	)
	cases := []struct {
		name         string
		device       blkid.DeviceInfo
		wantCol      int
		wantDiverged bool
		wantOK       bool
	}{
		{"positioned, UUID agrees", blkid.DeviceInfo{Column: 1, PartitionUUID: uuidYY1}, 1, false, true},
		{"positioned, UUID disagrees", blkid.DeviceInfo{Column: 1, PartitionUUID: uuidYY2}, 1, true, true},
		{"positioned, UUID undecodable (GPT corruption)", blkid.DeviceInfo{Column: 1, PartitionUUID: corrupt}, 1, true, true},
		{"unpositioned, UUID decodable (fallback)", blkid.DeviceInfo{Column: -1, PartitionUUID: uuidYY2}, 2, false, true},
		{"neither (fail closed)", blkid.DeviceInfo{Column: -1, PartitionUUID: corrupt}, 0, false, false},
	}
	for _, c := range cases {
		gotCol, gotDiverged, gotOK := volumeid.MirrorColumn(c.device)
		if gotCol != c.wantCol || gotDiverged != c.wantDiverged || gotOK != c.wantOK {
			t.Errorf("%s: MirrorColumn=(%d,%v,%v), want (%d,%v,%v)",
				c.name, gotCol, gotDiverged, gotOK, c.wantCol, c.wantDiverged, c.wantOK)
		}
	}
}

func TestLockedSuffixSet(t *testing.T) {
	t.Parallel()

	t.Run("nil_input", func(t *testing.T) {
		t.Parallel()
		got := volumeid.LockedSuffixSet(nil)
		if got == nil {
			t.Fatal("LockedSuffixSet(nil) returned nil map, want non-nil empty")
		}
		if len(got) != 0 {
			t.Fatalf("LockedSuffixSet(nil) size=%d, want 0", len(got))
		}
	})

	t.Run("empty_input", func(t *testing.T) {
		t.Parallel()
		got := volumeid.LockedSuffixSet([]string{})
		if len(got) != 0 {
			t.Fatalf("LockedSuffixSet([]) size=%d, want 0", len(got))
		}
	})

	t.Run("valid_ids", func(t *testing.T) {
		t.Parallel()
		got := volumeid.LockedSuffixSet([]string{
			"pvc-a2d0a9ca-0058-492c-addd-e06455a5c2bd",
			"pvc-00b37c01-6223-44a4-9b2a-07d927c803a7",
		})
		want := map[string]struct{}{
			"492c-addd-e06455a5c2bd": {},
			"44a4-9b2a-07d927c803a7": {},
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("LockedSuffixSet got %v, want %v", got, want)
		}
	})

	t.Run("skips_invalid", func(t *testing.T) {
		t.Parallel()
		got := volumeid.LockedSuffixSet([]string{
			"pvc-a2d0a9ca-0058-492c-addd-e06455a5c2bd",
			"not-a-pvc",
			"",
			"pvc-invalid",
		})
		want := map[string]struct{}{
			"492c-addd-e06455a5c2bd": {},
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("LockedSuffixSet got %v, want %v", got, want)
		}
	})
}
