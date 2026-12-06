// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package csidriver

import (
	"context"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/meshstor/meshstor-csi/internal/reconciler"
	"github.com/meshstor/meshstor-csi/pkg/csilog"
)

const (
	probeTimeout   = 30 * time.Second
	probeQueueSize = 5
)

// GetPluginInfo returns the name and version of the plugin.
func (d *Driver) GetPluginInfo(ctx context.Context, req *csi.GetPluginInfoRequest) (*csi.GetPluginInfoResponse, error) {
	resp := &csi.GetPluginInfoResponse{
		Name:          DriverName,
		VendorVersion: driverVersion,
	}

	return resp, nil
}

// GetPluginCapabilities returns the capabilities of the plugin.
func (d *Driver) GetPluginCapabilities(ctx context.Context, req *csi.GetPluginCapabilitiesRequest) (*csi.GetPluginCapabilitiesResponse, error) {
	resp := &csi.GetPluginCapabilitiesResponse{
		Capabilities: []*csi.PluginCapability{
			{
				Type: &csi.PluginCapability_Service_{
					Service: &csi.PluginCapability_Service{
						Type: csi.PluginCapability_Service_CONTROLLER_SERVICE,
					},
				},
			},
		},
	}

	return resp, nil
}

// Probe returns the health and readiness of the plugin.
func (d *Driver) Probe(ctx context.Context, req *csi.ProbeRequest) (*csi.ProbeResponse, error) {
	if d.role == roleNode {
		select {
		case d.taskQueue <- func() {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), probeTimeout)
			defer cancel()
			reconciler.ReconcileNode(ctx, d.k8sClient, d.nodeID, &d.node.volumeLock, d.authenticationSecret)
		}:
		default:
			return nil, status.Error(codes.ResourceExhausted, "task queue is full")
		}
	}

	// The ensure runs on the worker, not inline: the livenessprobe sidecar
	// gives Probe one second, and API latency must not restart the controller.
	// Repeating it every probe recreates a deleted Secret, which is how keys rotate.
	if d.role == "controller" {
		select {
		case d.taskQueue <- func() {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), probeTimeout)
			defer cancel()
			_, err := d.k8sClient.EnsureNVMeoFAuthenticationSecret(ctx, d.authenticationSecret)
			if err != nil {
				csilog.LogErrorS(ctx, err, "failed to ensure NVMe-oF authentication Secret")
			}
		}:
		default:
			return nil, status.Error(codes.ResourceExhausted, "task queue is full")
		}
	}

	return &csi.ProbeResponse{}, nil
}
