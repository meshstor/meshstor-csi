// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package csi

import (
	"context"
	"path/filepath"

	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"k8s.io/klog/v2"
)

const logDepthFromCaller = 1

type (
	volumeIDProvider   interface{ GetVolumeId() string }
	volumeNameProvider interface{ GetName() string }
	methodKey          struct{}
	Method             struct {
		Name     string
		VolumeID string
	}
)

func methodNameFromUnaryInfo(info *grpc.UnaryServerInfo) string {
	methodName := "unknown"
	if info == nil {
		return methodName
	}
	if info.FullMethod == "" {
		return methodName
	}

	return filepath.Base(info.FullMethod)
}

func volumeIDFromRequest(request any) string {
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

func volumeIDFromIncomingMetadata(ctx context.Context) string {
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

func contextWithVolumeID(ctx context.Context, methodName string, volumeID string) context.Context {
	if volumeID == "" {
		if methodName == "" {
			return ctx
		}

		return context.WithValue(ctx, methodKey{}, Method{Name: methodName})
	}

	return context.WithValue(ctx, methodKey{}, Method{Name: methodName, VolumeID: volumeID})
}

func methodFromContext(ctx context.Context) Method {
	if ctx == nil {
		return Method{}
	}

	value := ctx.Value(methodKey{})
	if value == nil {
		return Method{}
	}

	method, ok := value.(Method)
	if !ok {
		return Method{}
	}

	return method
}

func logInfoS(ctx context.Context, message string, additionalFields ...any) {
	fields := logFieldsFromContext(ctx, additionalFields...)
	klog.InfoSDepth(logDepthFromCaller, message, fields...)
}

func logWarningS(ctx context.Context, message string, additionalFields ...any) {
	fields := logFieldsFromContext(ctx, additionalFields...)
	fields = append(fields, "severity", "WARNING")
	klog.InfoSDepth(logDepthFromCaller, message, fields...)
}

func logErrorS(ctx context.Context, err error, message string, additionalFields ...any) {
	fields := logFieldsFromContext(ctx, additionalFields...)
	klog.ErrorSDepth(logDepthFromCaller, err, message, fields...)
}

func logFieldsFromContext(ctx context.Context, additionalFields ...any) []any {
	method := methodFromContext(ctx)

	if method.VolumeID != "" {
		additionalFields = append([]any{"pvc", method.VolumeID}, additionalFields...)
	}

	if method.Name != "" {
		additionalFields = append([]any{"method", method.Name}, additionalFields...)
	}

	return additionalFields
}
