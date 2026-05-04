// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"

	"github.com/container-storage-interface/spec/lib/go/csi"

	"github.com/meshstor/meshstor-csi/internal/volume"
)

// ErrMDDeviceNotMounted is returned when the volume's MD device is found
// but is not currently mounted on this node — typically a race against
// NodeUnstageVolume. NodeGetVolumeStats requires a mount to operate on,
// so we surface a sentinel instead of an empty-string check.
var ErrMDDeviceNotMounted = errors.New("MD device is not mounted")

// runNode dispatches a "node <method>" invocation. Each method parses its
// own FlagSet so help text per method works and unknown flags are rejected.
func runNode(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("%w: node (try: stats, info, capabilities)", errMissingMethod)
	}
	method, rest := args[0], args[1:]
	switch method {
	case "stats":
		return runNodeStats(ctx, rest)
	case "info":
		return runNodeInfo(ctx, rest)
	case "capabilities":
		return runNodeCapabilities(ctx, rest)
	default:
		return fmt.Errorf("%w: node %s (try: stats, info, capabilities)", errUnknownMethod, method)
	}
}

func runNodeStats(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("node stats", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	endpoint := fs.String("endpoint", defaultEndpoint, "CSI socket URI")
	volumeID := fs.String("volume-id", "", "Volume ID to query (required)")
	err := fs.Parse(args)
	if err != nil {
		return err
	}
	if *volumeID == "" {
		return fmt.Errorf("%w: --volume-id", errMissingFlag)
	}

	mdDevice, err := volume.FindMDDeviceByVolumeID(ctx, *volumeID)
	if err != nil {
		return fmt.Errorf("find MD device for volume %s: %w", *volumeID, err)
	}
	mountPath, err := volume.IsMountedDevice(mdDevice.Name)
	if err != nil {
		return fmt.Errorf("look up mount for %s: %w", mdDevice.Name, err)
	}
	if mountPath == "" {
		return fmt.Errorf("%w: %s", ErrMDDeviceNotMounted, mdDevice.Name)
	}

	conn, err := dial(*endpoint)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()

	callCtx, cancel := context.WithTimeout(ctx, rpcTimeout)
	defer cancel()

	resp, err := csi.NewNodeClient(conn).NodeGetVolumeStats(callCtx, &csi.NodeGetVolumeStatsRequest{
		VolumeId:   *volumeID,
		VolumePath: mountPath,
	})
	if err != nil {
		return fmt.Errorf("node get volume stats: %w", err)
	}

	cond := resp.GetVolumeCondition()
	_, _ = fmt.Fprintf(os.Stdout, "volume=%s path=%s abnormal=%v condition=%q\n",
		*volumeID, mountPath, cond.GetAbnormal(), cond.GetMessage())

	return nil
}

func runNodeInfo(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("node info", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	endpoint := fs.String("endpoint", defaultEndpoint, "CSI socket URI")
	err := fs.Parse(args)
	if err != nil {
		return err
	}

	conn, err := dial(*endpoint)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()

	callCtx, cancel := context.WithTimeout(ctx, rpcTimeout)
	defer cancel()

	resp, err := csi.NewNodeClient(conn).NodeGetInfo(callCtx, &csi.NodeGetInfoRequest{})
	if err != nil {
		return fmt.Errorf("node get info: %w", err)
	}

	_, _ = fmt.Fprintf(os.Stdout, "nodeID=%s maxVolumes=%d topology=%v\n",
		resp.GetNodeId(), resp.GetMaxVolumesPerNode(), resp.GetAccessibleTopology().GetSegments())

	return nil
}

func runNodeCapabilities(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("node capabilities", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	endpoint := fs.String("endpoint", defaultEndpoint, "CSI socket URI")
	err := fs.Parse(args)
	if err != nil {
		return err
	}

	conn, err := dial(*endpoint)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()

	callCtx, cancel := context.WithTimeout(ctx, rpcTimeout)
	defer cancel()

	resp, err := csi.NewNodeClient(conn).NodeGetCapabilities(callCtx, &csi.NodeGetCapabilitiesRequest{})
	if err != nil {
		return fmt.Errorf("node get capabilities: %w", err)
	}

	for _, capability := range resp.GetCapabilities() {
		_, _ = fmt.Fprintf(os.Stdout, "capability=%s\n", capability.GetRpc().GetType())
	}

	return nil
}
