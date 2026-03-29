// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

// timestamp-writer writes the current unix timestamp to a file each second.
// The file is kept open (append mode) and fsync is called after each write.
// Transient write/fsync errors are retried for up to 30 seconds; if errors
// persist the file is closed and reopened to obtain a fresh file descriptor.
//
// Usage: timestamp-writer <path>
package main

import (
	"fmt"
	"log"
	"os"
	"time"
)

const (
	retryTimeout   = 30 * time.Second
	expectedArgs   = 2
	initialBackoff = 100 * time.Millisecond
)

func openFile(path string) *os.File {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644) //nolint:gosec,mnd // path is from CLI arg, not user-controlled input
	if err != nil {
		//nolint:revive // it is not very deep
		log.Fatal(err)
	}

	return file
}

func main() {
	if len(os.Args) != expectedArgs {
		_, _ = fmt.Fprintf(os.Stderr, "usage: %s <path>\n", os.Args[0])
		os.Exit(1)
	}

	path := os.Args[1]
	file := openFile(path)

	for {
		line := fmt.Sprintf("%d\n", time.Now().Unix())
		written, err := writeWithRetry(file, line)
		if !written {
			log.Printf("write failed after %s of retries, reopening file: %v", retryTimeout, err)
			_ = file.Close()
			file = openFile(path)
		}
		time.Sleep(time.Second)
	}
}

// writeWithRetry writes data and fsyncs, retrying on transient errors.
// Returns true if the write+fsync succeeded, false if retries were exhausted.
func writeWithRetry(file *os.File, data string) (bool, error) {
	deadline := time.Now().Add(retryTimeout)
	backoff := initialBackoff

	for {
		_, err := fmt.Fprint(file, data)
		if err == nil {
			err = file.Sync()
		}
		if err == nil {
			return true, nil
		}
		if time.Now().After(deadline) {
			return false, err
		}
		log.Printf("transient write error (retrying): %v", err)
		time.Sleep(backoff)
		if backoff < 5*time.Second {
			backoff *= 2
		}
	}
}
