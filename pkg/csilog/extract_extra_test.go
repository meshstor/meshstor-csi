// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package csilog_test

import (
	"context"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"

	"github.com/meshstor/meshstor-csi/pkg/csilog"
)

func TestMethodNameFromUnaryInfo(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name     string
		info     *grpc.UnaryServerInfo
		expected string
	}{
		{
			name:     "nil_info",
			info:     nil,
			expected: "unknown",
		},
		{
			name:     "empty_method",
			info:     &grpc.UnaryServerInfo{},
			expected: "unknown",
		},
		{
			name:     "full_method_path",
			info:     &grpc.UnaryServerInfo{FullMethod: "/csi.v1.Controller/CreateVolume"},
			expected: "CreateVolume",
		},
		{
			name:     "simple_method",
			info:     &grpc.UnaryServerInfo{FullMethod: "Probe"},
			expected: "Probe",
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			result := csilog.MethodNameFromUnaryInfo(testCase.info)
			if result != testCase.expected {
				t.Fatalf("MethodNameFromUnaryInfo()=%q, want %q", result, testCase.expected)
			}
		})
	}
}

type mockVolumeIDRequest struct {
	volumeID string
}

func (m *mockVolumeIDRequest) GetVolumeId() string { return m.volumeID } //nolint:revive // matches CSI proto interface

type mockVolumeNameRequest struct {
	name string
}

func (m *mockVolumeNameRequest) GetName() string { return m.name }

func TestVolumeIDFromRequest(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name     string
		request  any
		expected string
	}{
		{
			name:     "nil_request",
			request:  nil,
			expected: "",
		},
		{
			name:     "volume_id_provider",
			request:  &mockVolumeIDRequest{volumeID: "vol-1"},
			expected: "vol-1",
		},
		{
			name:     "volume_name_provider",
			request:  &mockVolumeNameRequest{name: "vol-name"},
			expected: "vol-name",
		},
		{
			name:     "unknown_type",
			request:  "not-a-provider",
			expected: "",
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			result := csilog.VolumeIDFromRequest(testCase.request)
			if result != testCase.expected {
				t.Fatalf("VolumeIDFromRequest()=%q, want %q", result, testCase.expected)
			}
		})
	}
}

func TestVolumeIDFromIncomingMetadata(t *testing.T) {
	t.Parallel()

	// No metadata
	result := csilog.VolumeIDFromIncomingMetadata(context.Background())
	if result != "" {
		t.Fatalf("expected empty string, got %q", result)
	}

	// With metadata containing volume-id
	md := metadata.Pairs("volume-id", "pvc-456")
	ctx := metadata.NewIncomingContext(context.Background(), md)
	result = csilog.VolumeIDFromIncomingMetadata(ctx)
	if result != "pvc-456" {
		t.Fatalf("expected %q, got %q", "pvc-456", result)
	}

	// With metadata but no volume-id
	mdEmpty := metadata.Pairs("other-key", "other-value")
	ctxEmpty := metadata.NewIncomingContext(context.Background(), mdEmpty)
	result = csilog.VolumeIDFromIncomingMetadata(ctxEmpty)
	if result != "" {
		t.Fatalf("expected empty string, got %q", result)
	}
}
