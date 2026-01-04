package csi //nolint:testpackage // it tests internal functions

import (
	"regexp"
	"strings"
	"testing"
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
			if got := isValidVolumeID(tt.in); got != tt.want {
				t.Fatalf("isValidVolumeID(%q)=%v, want %v", tt.in, got, tt.want)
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
			want: "77777777-6223-44a4-9b2a-07d927c803a7",
		},
		{
			name: "valid_another",
			in:   "pvc-f8ed0ca4-7ec5-4f9d-a2b2-d0ce6d8497fb",
			want: "77777777-7ec5-4f9d-a2b2-d0ce6d8497fb",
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
			if got := getFilesystemUUID(tt.in); got != tt.want {
				t.Fatalf("getFilesystemUUID(%q)=%q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

//nolint:revive,funlen // it is just long, not complex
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
			wantPrefix: "77777777-",
			wantSuffix: "-44a4-9b2a-07d927c803a7",
			wantValid:  true,
		},
		{
			name:       "valid_another",
			in:         "pvc-f8ed0ca4-7ec5-4f9d-a2b2-d0ce6d8497fb",
			wantPrefix: "77777777-",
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

	for _, tt := range tests { //nolint:varnamelen // it is just a test
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := getPartitionUUID(tt.in)
			if !tt.wantValid {
				if got != "" {
					t.Fatalf("getPartitionUUID(%q)=%q, want empty string", tt.in, got)
				}

				return
			}

			if !strings.HasPrefix(got, tt.wantPrefix) {
				t.Errorf("getPartitionUUID(%q) prefix mismatch: got %q, want prefix %q", tt.in, got, tt.wantPrefix)
			}
			if !strings.HasSuffix(got, tt.wantSuffix) {
				t.Errorf("getPartitionUUID(%q) suffix mismatch: got %q, want suffix %q", tt.in, got, tt.wantSuffix)
			}
			if len(got) != 36 {
				t.Errorf("getPartitionUUID(%q) length=%d, want 36", tt.in, len(got))
			}

			// Validate format with regex
			match, err := regexp.MatchString(`^77777777-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`, got)
			if err != nil {
				t.Fatalf("regex error: %v", err)
			}
			if !match {
				t.Errorf("getPartitionUUID(%q)=%q does not match expected UUID format", tt.in, got)
			}
		})
	}
}

func TestGetPartitionName(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "valid_example",
			in:   "pvc-00b37c01-6223-44a4-9b2a-07d927c803a7",
			// "meshstor-" + "pvc-00b37c01-6223-44a4-9b" (first 26 chars)
			// 0..26: "pvc-"(4) + "00b37c01"(8) + "-"(1) + "6223"(4) + "-"(1) + "44a4"(4) + "-"(1) + "9b"(2 of 4) -> 25 chars?
			// Let's count again carefully.
			// 01234567890123456789012345
			// pvc-00b37c01-6223-44a4-9b2
			// 4 + 8 + 1 + 4 + 1 + 4 + 1 = 23.
			// 26 - 23 = 3 chars from next group.
			// Next group is "9b2a". First 3 chars are "9b2".
			// So "pvc-00b37c01-6223-44a4-9b2"
			want: "meshstor-pvc-00b37c01-6223-44a4-9b2",
		},
		{
			name: "valid_another",
			in:   "pvc-f8ed0ca4-7ec5-4f9d-a2b2-d0ce6d8497fb",
			// pvc-f8ed0ca4-7ec5-4f9d-a2b
			want: "meshstor-pvc-f8ed0ca4-7ec5-4f9d-a2b",
		},
		{
			name: "invalid_empty",
			in:   "",
			want: "",
		},
		{
			name: "invalid_format",
			in:   "pvc-invalid",
			want: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := getPartitionName(tt.in)
			if got != tt.want {
				t.Errorf("getPartitionName(%q)=%q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestGetMDUUID(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "valid_example",
			in:   "pvc-00b37c01-6223-44a4-9b2a-07d927c803a7",
			want: "77777777:622344a4:9b2a07d9:27c803a7",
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
			got := getMDUUID(tt.in)
			if got != tt.want {
				t.Errorf("getMDUUID(%q)=%q, want %q", tt.in, got, tt.want)
			}
		})
	}
}
