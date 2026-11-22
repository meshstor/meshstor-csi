// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package blkid //nolint:testpackage // tests unexported readSysfsFile

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// TestReadSysfsFileReadsOnce stands in for md's member state, which md renders
// anew on every read() and returns from the file offset: a FIFO hands out
// "in_sync\n", waits until it is read, then "want_replacement\n". A second
// read() would glue the two into "in_sync\nwant_replacement", which holds no
// in_sync flag.
func TestReadSysfsFileReadsOnce(t *testing.T) {
	t.Parallel()

	statePath := filepath.Join(t.TempDir(), "state")
	err := unix.Mkfifo(statePath, 0o600)
	if err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	go func() {
		writer, openErr := os.OpenFile(statePath, os.O_WRONLY, 0) //nolint:gosec // a FIFO in the test temp dir
		if openErr != nil {
			return
		}
		defer writer.Close() //nolint:errcheck // test FIFO
		_, _ = writer.WriteString("in_sync\n")
		// TIOCINQ (FIONREAD) counts the bytes the reader has not taken yet.
		for {
			pending, ioctlErr := unix.IoctlGetInt(int(writer.Fd()), unix.TIOCINQ) //nolint:gosec // test descriptors are small
			if ioctlErr != nil || pending == 0 {
				break
			}
			time.Sleep(time.Millisecond)
		}
		_, _ = writer.WriteString("want_replacement\n")
	}()

	got := readSysfsFile(statePath)
	if got != "in_sync" {
		t.Fatalf("readSysfsFile = %q, want %q", got, "in_sync")
	}
}
