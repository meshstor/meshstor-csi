// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package csilog_test

import (
	"context"
	"testing"

	"github.com/meshstor/meshstor-csi/pkg/csilog"
)

func TestContextWithVolumeID(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name             string
		methodName       string
		volumeID         string
		expectedMethod   string
		expectedVolumeID string
	}{
		{
			name:             "both_set",
			methodName:       "CreateVolume",
			volumeID:         "pvc-123",
			expectedMethod:   "CreateVolume",
			expectedVolumeID: "pvc-123",
		},
		{
			name:             "method_only",
			methodName:       "ListVolumes",
			volumeID:         "",
			expectedMethod:   "ListVolumes",
			expectedVolumeID: "",
		},
		{
			name:             "both_empty",
			methodName:       "",
			volumeID:         "",
			expectedMethod:   "",
			expectedVolumeID: "",
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			ctx := csilog.ContextWithVolumeID(context.Background(), testCase.methodName, testCase.volumeID)
			method := csilog.MethodFromContext(ctx)
			if method.Name != testCase.expectedMethod {
				t.Fatalf("method name=%q, want %q", method.Name, testCase.expectedMethod)
			}
			if method.VolumeID != testCase.expectedVolumeID {
				t.Fatalf("volume id=%q, want %q", method.VolumeID, testCase.expectedVolumeID)
			}
		})
	}
}

func TestMethodFromContext_NilContext(t *testing.T) {
	t.Parallel()

	method := csilog.MethodFromContext(nil) //nolint:staticcheck // testing nil context handling
	if method.Name != "" {
		t.Fatalf("expected empty method name, got %q", method.Name)
	}
	if method.VolumeID != "" {
		t.Fatalf("expected empty volume id, got %q", method.VolumeID)
	}
}

func TestMethodFromContext_EmptyContext(t *testing.T) {
	t.Parallel()

	method := csilog.MethodFromContext(context.Background())
	if method.Name != "" {
		t.Fatalf("expected empty method name, got %q", method.Name)
	}
}

func TestContextEnrichPVC(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name             string
		initialMethod    string
		initialVolumeID  string
		enrichVolumeID   string
		expectedMethod   string
		expectedVolumeID string
	}{
		{
			name:             "enrich_empty_context",
			initialMethod:    "",
			initialVolumeID:  "",
			enrichVolumeID:   "pvc-123",
			expectedMethod:   "",
			expectedVolumeID: "pvc-123",
		},
		{
			name:             "enrich_preserves_method_name",
			initialMethod:    "Probe",
			initialVolumeID:  "",
			enrichVolumeID:   "pvc-456",
			expectedMethod:   "Probe",
			expectedVolumeID: "pvc-456",
		},
		{
			name:             "enrich_overwrites_existing_volume_id",
			initialMethod:    "Probe",
			initialVolumeID:  "pvc-old",
			enrichVolumeID:   "pvc-new",
			expectedMethod:   "Probe",
			expectedVolumeID: "pvc-new",
		},
		{
			name:             "enrich_empty_volume_id_is_noop",
			initialMethod:    "Probe",
			initialVolumeID:  "pvc-keep",
			enrichVolumeID:   "",
			expectedMethod:   "Probe",
			expectedVolumeID: "pvc-keep",
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			ctx := csilog.ContextWithVolumeID(context.Background(), testCase.initialMethod, testCase.initialVolumeID)
			ctx = csilog.ContextEnrichPVC(ctx, testCase.enrichVolumeID)
			method := csilog.MethodFromContext(ctx)
			if method.Name != testCase.expectedMethod {
				t.Fatalf("method name=%q, want %q", method.Name, testCase.expectedMethod)
			}
			if method.VolumeID != testCase.expectedVolumeID {
				t.Fatalf("volume id=%q, want %q", method.VolumeID, testCase.expectedVolumeID)
			}
		})
	}
}
