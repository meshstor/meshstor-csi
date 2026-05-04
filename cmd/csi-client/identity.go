// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"flag"
	"fmt"
	"os"

	"github.com/container-storage-interface/spec/lib/go/csi"
)

// runIdentity dispatches an "identity <method>" invocation. The Identity
// service has no mutating calls, so every method here is safe.
func runIdentity(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("%w: identity (try: probe, info, capabilities)", errMissingMethod)
	}
	method, rest := args[0], args[1:]
	switch method {
	case "probe":
		return runIdentityProbe(ctx, rest)
	case "info":
		return runIdentityInfo(ctx, rest)
	case "capabilities":
		return runIdentityCapabilities(ctx, rest)
	default:
		return fmt.Errorf("%w: identity %s (try: probe, info, capabilities)", errUnknownMethod, method)
	}
}

func runIdentityProbe(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("identity probe", flag.ContinueOnError)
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

	resp, err := csi.NewIdentityClient(conn).Probe(callCtx, &csi.ProbeRequest{})
	if err != nil {
		return fmt.Errorf("probe: %w", err)
	}

	_, _ = fmt.Fprintf(os.Stdout, "ready=%v\n", resp.GetReady().GetValue())

	return nil
}

func runIdentityInfo(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("identity info", flag.ContinueOnError)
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

	resp, err := csi.NewIdentityClient(conn).GetPluginInfo(callCtx, &csi.GetPluginInfoRequest{})
	if err != nil {
		return fmt.Errorf("get plugin info: %w", err)
	}

	_, _ = fmt.Fprintf(os.Stdout, "name=%s version=%s manifest=%v\n",
		resp.GetName(), resp.GetVendorVersion(), resp.GetManifest())

	return nil
}

func runIdentityCapabilities(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("identity capabilities", flag.ContinueOnError)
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

	resp, err := csi.NewIdentityClient(conn).GetPluginCapabilities(callCtx, &csi.GetPluginCapabilitiesRequest{})
	if err != nil {
		return fmt.Errorf("get plugin capabilities: %w", err)
	}

	for _, capability := range resp.GetCapabilities() {
		_, _ = fmt.Fprintf(os.Stdout, "capability=%v\n", capability)
	}

	return nil
}
