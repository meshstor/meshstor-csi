// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volumeid_test

import (
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/meshstor/meshstor-csi/internal/volumeid"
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

//nolint:funlen // it is just long, not complex
func TestGetPartitionUUID(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		in         string
		wantPrefix string
		wantSuffix string
		wantValid  bool
	}{
		{
			name:       "valid_example",
			in:         "pvc-00b37c01-6223-44a4-9b2a-07d927c803a7",
			wantPrefix: volumeid.PartitionPrefix,
			wantSuffix: "-44a4-9b2a-07d927c803a7",
			wantValid:  true,
		},
		{
			name:       "valid_another",
			in:         "pvc-f8ed0ca4-7ec5-4f9d-a2b2-d0ce6d8497fb",
			wantPrefix: volumeid.PartitionPrefix,
			wantSuffix: "-4f9d-a2b2-d0ce6d8497fb",
			wantValid:  true,
		},
		{
			name:      "invalid_empty",
			in:        "",
			wantValid: false,
		},
		{
			name:      "invalid_format",
			in:        "pvc-invalid",
			wantValid: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := volumeid.GetPartitionUUID(tt.in)
			if !tt.wantValid {
				if got != "" {
					t.Fatalf("GetPartitionUUID(%q)=%q, want empty string", tt.in, got)
				}

				return
			}

			if !strings.HasPrefix(got, tt.wantPrefix) {
				t.Errorf("GetPartitionUUID(%q) prefix mismatch: got %q, want prefix %q", tt.in, got, tt.wantPrefix)
			}
			if !strings.HasSuffix(got, tt.wantSuffix) {
				t.Errorf("GetPartitionUUID(%q) suffix mismatch: got %q, want suffix %q", tt.in, got, tt.wantSuffix)
			}
			if len(got) != 36 {
				t.Errorf("GetPartitionUUID(%q) length=%d, want 36", tt.in, len(got))
			}

			// Validate format with regex
			match, err := regexp.MatchString(`^`+volumeid.PartitionPrefix+`[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`, got)
			if err != nil {
				t.Fatalf("regex error: %v", err)
			}
			if !match {
				t.Errorf("GetPartitionUUID(%q)=%q does not match expected UUID format", tt.in, got)
			}
		})
	}
}

//nolint:funlen // it is just long, not complex
func TestGetPartitionLabel(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		in             string
		existingLabels []string
		want           string
	}{
		{
			name:           "valid_first_partition",
			in:             "pvc-00b37c01-6223-44a4-9b2a-07d927c803a7",
			existingLabels: nil,
			want:           "meshstor-0001-pvc-00b37c01-6223",
		},
		{
			name:           "valid_second_partition",
			in:             "pvc-00b37c01-6223-44a4-9b2a-07d927c803a7",
			existingLabels: []string{"meshstor-0001-pvc-00b37c01-6223"},
			want:           "meshstor-0002-pvc-00b37c01-6223",
		},
		{
			name:           "valid_gap_fills_first",
			in:             "pvc-00b37c01-6223-44a4-9b2a-07d927c803a7",
			existingLabels: []string{"meshstor-0002-pvc-00b37c01-6223", "meshstor-0003-pvc-00b37c01-6223"},
			want:           "meshstor-0001-pvc-00b37c01-6223",
		},
		{
			name:           "valid_gap_in_middle",
			in:             "pvc-00b37c01-6223-44a4-9b2a-07d927c803a7",
			existingLabels: []string{"meshstor-0001-pvc-00b37c01-6223", "meshstor-0003-pvc-00b37c01-6223"},
			want:           "meshstor-0002-pvc-00b37c01-6223",
		},
		{
			name:           "valid_another_volume",
			in:             "pvc-f8ed0ca4-7ec5-4f9d-a2b2-d0ce6d8497fb",
			existingLabels: nil,
			want:           "meshstor-0001-pvc-f8ed0ca4-7ec5",
		},
		{
			name:           "ignores_labels_from_different_volume",
			in:             "pvc-00b37c01-6223-44a4-9b2a-07d927c803a7",
			existingLabels: []string{"meshstor-0001-pvc-f8ed0ca4-7ec5"},
			want:           "meshstor-0001-pvc-00b37c01-6223",
		},
		{
			name:           "label_is_31_bytes",
			in:             "pvc-00b37c01-6223-44a4-9b2a-07d927c803a7",
			existingLabels: nil,
			want:           "meshstor-0001-pvc-00b37c01-6223",
		},
		{
			name:           "invalid_empty",
			in:             "",
			existingLabels: nil,
			want:           "",
		},
		{
			name:           "invalid_format",
			in:             "pvc-invalid",
			existingLabels: nil,
			want:           "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := volumeid.GetPartitionLabel(tt.in, tt.existingLabels)
			if got != tt.want {
				t.Errorf("GetPartitionLabel(%q)=%q, want %q", tt.in, got, tt.want)
			}
			if tt.want != "" && len(got) != 31 {
				t.Errorf("GetPartitionLabel(%q) length=%d, want 31", tt.in, len(got))
			}
		})
	}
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

func TestIsMDUUIDMismatch(t *testing.T) {
	t.Parallel()

	meshstorUUID1 := volumeid.MDPrefix + "6223-44a4-9b2a-07d927c803a7"
	meshstorUUID2 := volumeid.MDPrefix + "aaaa-bbbb-cccc-dddddddddddd"
	foreignUUID := "12345678-1234-1234-1234-123456789abc"

	tests := []struct {
		name            string
		partitionMDUUID string
		expectedMDUUID  string
		want            bool
	}{
		{name: "matching_meshstor", partitionMDUUID: meshstorUUID1, expectedMDUUID: meshstorUUID1, want: false},
		{name: "mismatched_meshstor", partitionMDUUID: meshstorUUID1, expectedMDUUID: meshstorUUID2, want: true},
		{name: "foreign_uuid_ignored", partitionMDUUID: foreignUUID, expectedMDUUID: meshstorUUID1, want: false},
		{name: "empty_partition_uuid", partitionMDUUID: "", expectedMDUUID: meshstorUUID1, want: false},
		{name: "both_empty", partitionMDUUID: "", expectedMDUUID: "", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := volumeid.IsMDUUIDMismatch(tt.partitionMDUUID, tt.expectedMDUUID)
			if got != tt.want {
				t.Fatalf("IsMDUUIDMismatch(%q, %q)=%v, want %v", tt.partitionMDUUID, tt.expectedMDUUID, got, tt.want)
			}
		})
	}
}

//nolint:funlen // it is just long, not complex
func TestParseLabelVolumePrefix(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		in       string
		wantPref string
		wantOK   bool
	}{
		{
			name:     "valid_seq_1",
			in:       "meshstor-0001-pvc-00b37c01-6223",
			wantPref: "pvc-00b37c01-6223",
			wantOK:   true,
		},
		{
			name:     "valid_seq_42",
			in:       "meshstor-0042-pvc-deadbeef-0000",
			wantPref: "pvc-deadbeef-0000",
			wantOK:   true,
		},
		{
			name:     "missing_meshstor_prefix",
			in:       "other-0001-pvc-00b37c01-6223",
			wantPref: "",
			wantOK:   false,
		},
		{
			name:     "missing_seq_dash",
			in:       "meshstor-0001pvc-00b37c01-6223",
			wantPref: "",
			wantOK:   false,
		},
		{
			name:     "non_numeric_seq",
			in:       "meshstor-abcd-pvc-00b37c01-6223",
			wantPref: "",
			wantOK:   false,
		},
		{
			name:     "wrong_prefix_length",
			in:       "meshstor-0001-pvc-short",
			wantPref: "",
			wantOK:   false,
		},
		{
			name:     "no_pvc_prefix_in_suffix",
			in:       "meshstor-0001-xxx-00b37c01-6223",
			wantPref: "",
			wantOK:   false,
		},
		{
			name:     "empty",
			in:       "",
			wantPref: "",
			wantOK:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			gotPref, gotOK := volumeid.ParseLabelVolumePrefix(tt.in)
			if gotOK != tt.wantOK {
				t.Fatalf("ParseLabelVolumePrefix(%q) ok=%v, want %v", tt.in, gotOK, tt.wantOK)
			}
			if gotPref != tt.wantPref {
				t.Fatalf("ParseLabelVolumePrefix(%q) prefix=%q, want %q", tt.in, gotPref, tt.wantPref)
			}
		})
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
