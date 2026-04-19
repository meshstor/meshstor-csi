// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package csilog

import (
	"context"
)

type methodKey struct{}

// Method holds the CSI method name and volume ID for logging context.
type Method struct {
	Name     string
	VolumeID string
}

// ContextWithVolumeID creates a context with method and volume ID for logging.
func ContextWithVolumeID(ctx context.Context, methodName string, volumeID string) context.Context {
	if volumeID == "" {
		if methodName == "" {
			return ctx
		}

		return context.WithValue(ctx, methodKey{}, Method{Name: methodName})
	}

	return context.WithValue(ctx, methodKey{}, Method{Name: methodName, VolumeID: volumeID})
}

// MethodFromContext extracts the Method from the context.
func MethodFromContext(ctx context.Context) Method {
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

// ContextEnrichPVC returns a context with VolumeID set, preserving the existing method name.
func ContextEnrichPVC(ctx context.Context, volumeID string) context.Context {
	if volumeID == "" {
		return ctx
	}
	existing := MethodFromContext(ctx)

	return context.WithValue(ctx, methodKey{}, Method{Name: existing.Name, VolumeID: volumeID})
}
