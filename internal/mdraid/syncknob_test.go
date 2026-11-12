// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package mdraid_test

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/meshstor/meshstor-csi/internal/mdraid"
)

// TestSetSyncKnob covers both halves of the match rule: the number and the
// mode md prints after it. A case that must not write keeps the trailing
// newline md prints, which any write would have dropped.
func TestSetSyncKnob(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name, content, want, wantContent, wantPrevious string
		wantChanged                                    bool
	}{
		{"number over a system value", "200000 (system)\n", "390625", "390625", "200000 (system)", true},
		{"same number already local", "390625 (local)\n", "390625", "390625 (local)\n", "390625 (local)", false},
		{"same number in system mode", "390625 (system)\n", "390625", "390625", "390625 (system)", true},
		{"longer number with the same prefix", "40 (local)\n", "4", "4", "40 (local)", true},
		{"back to the sysctl", "390625 (local)\n", mdraid.SyncKnobSystem, "system", "390625 (local)", true},
		{"already following the sysctl", "200000 (system)\n", mdraid.SyncKnobSystem, "200000 (system)\n", "200000 (system)", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			knobPath := filepath.Join(t.TempDir(), "sync_speed_max")
			require.NoError(t, os.WriteFile(knobPath, []byte(tt.content), 0o600))

			previous, changed, err := mdraid.SetSyncKnob(knobPath, tt.want)
			require.NoError(t, err)
			require.Equal(t, tt.wantPrevious, previous)
			require.Equal(t, tt.wantChanged, changed)

			content, err := os.ReadFile(knobPath) //nolint:gosec // the path is this test's own temporary file
			require.NoError(t, err)
			require.Equal(t, tt.wantContent, string(content))
		})
	}
}

func TestSetSyncKnob_MissingFileIsNotCreated(t *testing.T) {
	t.Parallel()

	knobPath := filepath.Join(t.TempDir(), "sync_speed_max")

	_, changed, err := mdraid.SetSyncKnob(knobPath, "390625")
	require.ErrorIs(t, err, fs.ErrNotExist)
	require.False(t, changed)
	require.NoFileExists(t, knobPath)
}

func TestSyncKnobValue(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name, content string
		want          uint64
		wantErr       bool
	}{
		{"following the sysctl", "1000 (system)\n", 1000, false},
		{"holding its own value", "500000 (local)\n", 500000, false},
		{"not a number", "fast\n", 0, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			knobPath := filepath.Join(t.TempDir(), "sync_speed_max")
			require.NoError(t, os.WriteFile(knobPath, []byte(tt.content), 0o600))

			got, err := mdraid.SyncKnobValue(knobPath)
			if tt.wantErr {
				require.Error(t, err)

				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}

	t.Run("missing file", func(t *testing.T) {
		t.Parallel()

		_, err := mdraid.SyncKnobValue(filepath.Join(t.TempDir(), "sync_speed_max"))
		require.ErrorIs(t, err, fs.ErrNotExist)
	})
}
