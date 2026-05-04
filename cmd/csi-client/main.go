// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

// csi-client is a small CSI gRPC client used by e2e tests. It dials the
// local CSI Unix socket and invokes read-only Identity and Node service
// calls — primarily NodeGetVolumeStats, which is the only path that pushes
// kernel MD member states (Syncing/Synced/IdleSpare/Faulty/Missing) into
// the MeshStorVolume CR. Tests asserting on transient states call this on
// each polling tick to bypass kubelet's slower polling cadence.
//
// Mutating Node calls (NodeStageVolume, NodeUnstageVolume, NodePublishVolume,
// NodeUnpublishVolume, NodeExpandVolume) are deliberately unsupported:
// kubelet owns those, and a test client invoking them would race kubelet's
// own bookkeeping and corrupt CR state.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// Sentinel errors for argv routing. Defined here (not per-file) so the
// dispatcher and the per-service handlers share one canonical set.
var (
	errMissingMethod = errors.New("missing method")
	errUnknownMethod = errors.New("unknown method")
	errMissingFlag   = errors.New("required flag missing")
)

const (
	defaultEndpoint = "unix:///csi/csi.sock"
	rpcTimeout      = 10 * time.Second
)

const (
	exitOK    = 0
	exitFail  = 1
	exitUsage = 2
)

func main() {
	os.Exit(run(os.Args[1:]))
}

// run is the testable entry point. Returns a process exit code and writes
// any user-facing output to stdout / stderr exactly as main expects.
func run(args []string) int {
	if len(args) == 0 {
		usage(os.Stderr)

		return exitUsage
	}
	switch args[0] {
	case "-h", "--help", "help":
		usage(os.Stdout)

		return exitOK
	case "node":
		return dispatch(args[1:], runNode)
	case "identity":
		return dispatch(args[1:], runIdentity)
	default:
		_, _ = fmt.Fprintf(os.Stderr, "csi-client: unknown service %q\n\n", args[0])
		usage(os.Stderr)

		return exitUsage
	}
}

// dispatch wires a service handler — it exists so each handler returns an
// error and we centralise the success/failure exit-code mapping. The handler
// is responsible for printing its own success output to stdout.
func dispatch(args []string, handler func(context.Context, []string) error) int {
	err := handler(context.Background(), args)
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "csi-client: %v\n", err)

		return exitFail
	}

	return exitOK
}

func usage(out *os.File) {
	_, _ = fmt.Fprintln(out, "Usage: csi-client <service> <method> [flags]")
	_, _ = fmt.Fprintln(out, "")
	_, _ = fmt.Fprintln(out, "Read-only services and methods:")
	_, _ = fmt.Fprintln(out, "  node stats        --volume-id=<id>")
	_, _ = fmt.Fprintln(out, "  node info")
	_, _ = fmt.Fprintln(out, "  node capabilities")
	_, _ = fmt.Fprintln(out, "  identity probe")
	_, _ = fmt.Fprintln(out, "  identity info")
	_, _ = fmt.Fprintln(out, "  identity capabilities")
	_, _ = fmt.Fprintln(out, "")
	_, _ = fmt.Fprintln(out, "Per-method flags:")
	_, _ = fmt.Fprintln(out, "  --endpoint   CSI socket URI (default: "+defaultEndpoint+")")
}

// dial opens a gRPC client connection to the local CSI socket. The socket
// is unauthenticated (kubelet ↔ plugin contract is filesystem-permission
// based), so the client uses insecure credentials.
func dial(endpoint string) (*grpc.ClientConn, error) {
	conn, err := grpc.NewClient(endpoint, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return nil, fmt.Errorf("dial CSI socket %s: %w", endpoint, err)
	}

	return conn, nil
}
