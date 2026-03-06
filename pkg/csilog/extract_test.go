// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package csilog //nolint:testpackage // it tests internal functions

import (
	"context"
	"reflect"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

type volumeIdentifierRequest struct {
	volumeID string
}

func (request volumeIdentifierRequest) GetVolumeId() string { //nolint:revive // we mimic CSI interface
	return request.volumeID
}

type volumeNameRequest struct {
	name string
}

func (request volumeNameRequest) GetName() string {
	return request.name
}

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
			info:     &grpc.UnaryServerInfo{FullMethod: ""},
			expected: "unknown",
		},
		{
			name:     "full_method",
			info:     &grpc.UnaryServerInfo{FullMethod: "/csi.v1.Identity/GetPluginInfo"},
			expected: "GetPluginInfo",
		},
		{
			name:     "simple_method",
			info:     &grpc.UnaryServerInfo{FullMethod: "GetVersion"},
			expected: "GetVersion",
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			actual := MethodNameFromUnaryInfo(testCase.info)
			if actual != testCase.expected {
				t.Fatalf("MethodNameFromUnaryInfo=%q, want %q", actual, testCase.expected)
			}
		})
	}
}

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
			name:     "unknown_request",
			request:  struct{}{},
			expected: "",
		},
		{
			name:     "volume_id_provider",
			request:  volumeIdentifierRequest{volumeID: "volume-123"},
			expected: "volume-123",
		},
		{
			name:     "volume_name_provider",
			request:  volumeNameRequest{name: "volume-name"},
			expected: "volume-name",
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			actual := VolumeIDFromRequest(testCase.request)
			if actual != testCase.expected {
				t.Fatalf("VolumeIDFromRequest=%q, want %q", actual, testCase.expected)
			}
		})
	}
}

func TestVolumeIDFromIncomingMetadata(t *testing.T) {
	t.Parallel()

	emptyContext := context.Background()
	volumeID := VolumeIDFromIncomingMetadata(emptyContext)
	if volumeID != "" {
		t.Fatalf("VolumeIDFromIncomingMetadata=%q, want empty string", volumeID)
	}

	metadataContext := metadata.NewIncomingContext(context.Background(), metadata.Pairs("volume-id", "volume-456"))
	volumeID = VolumeIDFromIncomingMetadata(metadataContext)
	if volumeID != "volume-456" {
		t.Fatalf("VolumeIDFromIncomingMetadata=%q, want %q", volumeID, "volume-456")
	}
}

func TestContextWithVolumeIDAndMethodFromContext(t *testing.T) {
	t.Parallel()

	baseContext := context.Background()
	method := MethodFromContext(baseContext)
	if method.Name != "" || method.VolumeID != "" {
		t.Fatalf("MethodFromContext returned %+v, want empty Method", method)
	}

	methodContext := ContextWithVolumeID(baseContext, "GetPluginInfo", "")
	method = MethodFromContext(methodContext)
	if method.Name != "GetPluginInfo" {
		t.Fatalf("method.Name=%q, want %q", method.Name, "GetPluginInfo")
	}
	if method.VolumeID != "" {
		t.Fatalf("method.VolumeID=%q, want empty string", method.VolumeID)
	}

	volumeContext := ContextWithVolumeID(baseContext, "NodePublishVolume", "volume-789")
	method = MethodFromContext(volumeContext)
	if method.Name != "NodePublishVolume" {
		t.Fatalf("method.Name=%q, want %q", method.Name, "NodePublishVolume")
	}
	if method.VolumeID != "volume-789" {
		t.Fatalf("method.VolumeID=%q, want %q", method.VolumeID, "volume-789")
	}
}

func TestLogFieldsFromContext(t *testing.T) {
	t.Parallel()

	baseContext := context.Background()
	fields := logFieldsFromContext(baseContext, "key", "value")
	expectedFields := []any{"key", "value"}
	if !reflect.DeepEqual(fields, expectedFields) {
		t.Fatalf("logFieldsFromContext=%v, want %v", fields, expectedFields)
	}

	methodContext := ContextWithVolumeID(baseContext, "NodeStageVolume", "volume-999")
	fields = logFieldsFromContext(methodContext, "key", "value")
	expectedFields = []any{"method", "NodeStageVolume", "pvc", "volume-999", "key", "value"}
	if !reflect.DeepEqual(fields, expectedFields) {
		t.Fatalf("logFieldsFromContext=%v, want %v", fields, expectedFields)
	}
}
