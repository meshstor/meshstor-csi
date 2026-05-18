// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package mdraid //nolint:testpackage // uses unexported msStatPath

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

//nolint:paralleltest,funlen // mutates msStatPath global; table-driven cases
func TestResolveSubsystem(t *testing.T) {
	withMS := func(t *testing.T, present bool) {
		t.Helper()
		orig := msStatPath
		path := filepath.Join(t.TempDir(), "msstat")
		if present {
			err := os.WriteFile(path, []byte("Personalities : [raid1]\n"), 0o600)
			if err != nil {
				t.Fatalf("write msstat: %v", err)
			}
		}
		msStatPath = path
		t.Cleanup(func() { msStatPath = orig })
	}

	cases := []struct {
		name       string
		spec       string
		bitmap     string
		msPresent  bool
		wantChosen string
		wantErr    string // substring; empty = expect nil
	}{
		{"ms_pinned_ms_present", "ms", "auto", true, "ms", ""},
		{"ms_pinned_ms_present_internal", "ms", "internal", true, "ms", ""},
		{"ms_pinned_no_ms_internal_fallback", "ms", "internal", false, "md", ""},
		{"ms_pinned_no_ms_auto_fails", "ms", "auto", false, "", "is not loaded on this node"},
		{"ms_pinned_no_ms_lockless_fails", "ms", "lockless", false, "", "is not loaded on this node"},
		{"md_pinned_always_md", "md", "auto", true, "md", ""},
		{"md_pinned_no_ms_md", "md", "lockless", false, "md", ""},
		{"auto_no_ms", "auto", "auto", false, "md", ""},
		{"auto_with_ms", "auto", "auto", true, "ms", ""},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			withMS(t, testCase.msPresent)
			got, err := ResolveSubsystem(testCase.spec, testCase.bitmap)
			if testCase.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if got != testCase.wantChosen {
					t.Fatalf("got %q, want %q", got, testCase.wantChosen)
				}

				return
			}
			if err == nil {
				t.Fatalf("expected error containing %q, got nil (chosen=%q)", testCase.wantErr, got)
			}
			if !strings.Contains(err.Error(), testCase.wantErr) {
				t.Fatalf("expected error containing %q, got %v", testCase.wantErr, err)
			}
		})
	}
}

func TestSubsysFromDeviceName(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		deviceName string
		want       string
	}{
		{"ms_prefix_3_digit", "ms101", "ms"},
		{"ms_prefix_4_digit", "ms1234", "ms"},
		{"md_prefix_3_digit", "md101", "md"},
		{"md_prefix_4_digit", "md1234", "md"},
		{"unknown_prefix_defaults_md", "nvme0n1", "md"},
		{"empty_defaults_md", "", "md"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			got := subsysFromDeviceName(testCase.deviceName)
			if got != testCase.want {
				t.Fatalf("subsysFromDeviceName(%q) = %q, want %q", testCase.deviceName, got, testCase.want)
			}
		})
	}
}

//nolint:paralleltest // mutates msStatPath global
func TestHasLocalMSSubsystem(t *testing.T) {
	orig := msStatPath
	t.Cleanup(func() { msStatPath = orig })

	absent := filepath.Join(t.TempDir(), "no-msstat")
	msStatPath = absent
	if hasLocalMSSubsystem() {
		t.Fatalf("expected false when %s absent", absent)
	}

	present := filepath.Join(t.TempDir(), "msstat")
	err := os.WriteFile(present, []byte("x"), 0o600)
	if err != nil {
		t.Fatalf("write: %v", err)
	}
	msStatPath = present
	if !hasLocalMSSubsystem() {
		t.Fatalf("expected true when %s exists", present)
	}
}
