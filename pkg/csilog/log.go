// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package csilog

import (
	"context"

	"k8s.io/klog/v2"
)

const logDepthFromCaller = 1

// LogInfoS logs an informational message with context fields.
func LogInfoS(ctx context.Context, message string, additionalFields ...any) {
	fields := logFieldsFromContext(ctx, additionalFields...)
	klog.InfoSDepth(logDepthFromCaller, message, fields...)
}

// LogWarningS logs a warning message with context fields.
func LogWarningS(ctx context.Context, message string, additionalFields ...any) {
	fields := logFieldsFromContext(ctx, additionalFields...)
	fields = append(fields, "severity", "WARNING")
	klog.InfoSDepth(logDepthFromCaller, message, fields...)
}

// LogErrorS logs an error message with context fields.
func LogErrorS(ctx context.Context, err error, message string, additionalFields ...any) {
	fields := logFieldsFromContext(ctx, additionalFields...)
	klog.ErrorSDepth(logDepthFromCaller, err, message, fields...)
}

func logFieldsFromContext(ctx context.Context, additionalFields ...any) []any {
	method := MethodFromContext(ctx)

	if method.VolumeID != "" {
		additionalFields = append([]any{"pvc", method.VolumeID}, additionalFields...)
	}

	if method.Name != "" {
		additionalFields = append([]any{"method", method.Name}, additionalFields...)
	}

	return additionalFields
}
