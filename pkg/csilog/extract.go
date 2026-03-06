// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package csilog

import (
	"context"
	"path/filepath"

	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

type (
	volumeIDProvider   interface{ GetVolumeId() string }
	volumeNameProvider interface{ GetName() string }
)

// MethodNameFromUnaryInfo extracts the method name from gRPC unary server info.
func MethodNameFromUnaryInfo(info *grpc.UnaryServerInfo) string {
	methodName := "unknown"
	if info == nil {
		return methodName
	}
	if info.FullMethod == "" {
		return methodName
	}

	return filepath.Base(info.FullMethod)
}

// VolumeIDFromRequest extracts the volume ID from a CSI request.
func VolumeIDFromRequest(request any) string {
	if request == nil {
		return ""
	}

	provider, ok := request.(volumeIDProvider)
	if !ok {
		provider, ok := request.(volumeNameProvider)
		if !ok {
			return ""
		}

		return provider.GetName()
	}

	return provider.GetVolumeId()
}

// VolumeIDFromIncomingMetadata extracts the volume ID from gRPC incoming metadata.
func VolumeIDFromIncomingMetadata(ctx context.Context) string {
	metadataValues, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return ""
	}

	volumeIDs := metadataValues.Get("volume-id")
	if len(volumeIDs) == 0 {
		return ""
	}

	return volumeIDs[0]
}
