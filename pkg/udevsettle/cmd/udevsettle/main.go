// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

// Command udevsettle waits until systemd-udevd has handled every queued
// uevent, like `udevadm settle`. It exits 1 when the timeout passes first.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/meshstor/meshstor-csi/pkg/udevsettle"
)

// defaultTimeout matches `udevadm settle`.
const defaultTimeout = 120 * time.Second

func main() {
	timeout := flag.Duration("timeout", defaultTimeout, "maximum time to wait for the udev queue to empty")
	flag.Parse()

	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	err := udevsettle.Settle(ctx)
	cancel()
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "udevsettle:", err)
		os.Exit(1)
	}
}
