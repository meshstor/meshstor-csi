// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/meshstor/meshstor-csi/internal/csidriver"
)

// main blocks on stopped once Run returns, so the drains inside Stop finish
// before the process exits. stopped must close on a termination signal, after
// Stop, and not on any other signal.
func TestHandleSignals_ClosesStoppedAfterStop(t *testing.T) {
	t.Parallel()
	sigChan := make(chan os.Signal, 1)
	stopped := make(chan struct{})
	go handleSignals(sigChan, csidriver.NewDriverForTest(nil), stopped)

	sigChan <- syscall.SIGHUP
	select {
	case <-stopped:
		t.Fatal("stopped closed on a signal that does not stop the driver")
	case <-time.After(50 * time.Millisecond):
	}

	sigChan <- syscall.SIGTERM
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("stopped not closed after SIGTERM")
	}
}
