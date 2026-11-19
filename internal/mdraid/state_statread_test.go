// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package mdraid_test

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

// TestGetMDStat_GivesUpOnAStatFileThatHoldsItsReader checks that a stat file
// that holds its reader, as md does while a member's bitmap write hangs, is an
// error and not a wait. A pipe nobody writes to holds a reader the same way.
//
//nolint:paralleltest // modifies the blkid.MDStatPath global
func TestGetMDStat_GivesUpOnAStatFileThatHoldsItsReader(t *testing.T) {
	statPath := filepath.Join(t.TempDir(), "mdstat")
	err := syscall.Mkfifo(statPath, 0o600)
	if err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	// A writer that opens and closes the pipe lets the held reader go.
	t.Cleanup(func() {
		writer, openErr := os.OpenFile(statPath, os.O_WRONLY|syscall.O_NONBLOCK, 0) //nolint:gosec // test path
		if openErr == nil {
			_ = writer.Close()
		}
	})
	original := blkid.MDStatPath
	blkid.MDStatPath = statPath
	t.Cleanup(func() { blkid.MDStatPath = original })

	answers := make(chan error, 1)
	go func() {
		_, statErr := mdraid.GetMDStat("md101")
		answers <- statErr
	}()

	select {
	case statErr := <-answers:
		if !errors.Is(statErr, blkid.ErrMDStatTimeout) {
			t.Fatalf("GetMDStat() error = %v, want ErrMDStatTimeout", statErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("GetMDStat() still waits for the stat file after 5 s")
	}
}
