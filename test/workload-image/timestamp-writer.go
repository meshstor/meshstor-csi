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

const retryTimeout = 30 * time.Second

func openFile(path string) *os.File {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
	if err != nil {
		log.Fatal(err)
	}
	return f
}

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintf(os.Stderr, "usage: %s <path>\n", os.Args[0])
		os.Exit(1)
	}

	path := os.Args[1]
	f := openFile(path)

	for {
		line := fmt.Sprintf("%d\n", time.Now().Unix())
		written, err := writeWithRetry(f, line)
		if !written {
			log.Printf("write failed after %s of retries, reopening file: %v", retryTimeout, err)
			f.Close()
			f = openFile(path)
		}
		time.Sleep(time.Second)
	}
}

// writeWithRetry writes data and fsyncs, retrying on transient errors.
// Returns true if the write+fsync succeeded, false if retries were exhausted.
func writeWithRetry(f *os.File, data string) (bool, error) {
	deadline := time.Now().Add(retryTimeout)
	backoff := 100 * time.Millisecond

	for {
		_, err := fmt.Fprint(f, data)
		if err == nil {
			err = f.Sync()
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
