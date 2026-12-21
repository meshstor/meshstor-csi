// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package blkid //nolint:testpackage // beside the look's test, which patches the package

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/agiledragon/gomonkey/v2"

	"github.com/meshstor/meshstor-csi/pkg/csilog"
)

// TestSettleMDDeviceState runs the real reads and the write on a plain file in
// place of array_state. A plain file keeps what it is given, so it shows the
// write itself; md's own answers to it are the root tests' part.
//
//nolint:paralleltest,gocognit,funlen // gomonkey patches os.OpenFile; one table
func TestSettleMDDeviceState(t *testing.T) {
	const md193StatePath = "/sys/class/block/md193/md/array_state"

	tests := []struct {
		name         string
		mdDeviceName string
		statePath    string
		content      string
		openErr      error
		readOnlyFile bool   // every write fails
		writeErr     error  // md's answer to the write
		becomes      string // what the write turns the state into
		want         string
		wantWritten  bool
		wantLogs     int
	}{
		{name: "active is written", mdDeviceName: "md193", statePath: md193StatePath, content: "active\n", want: "clean", wantWritten: true},
		{name: "an ms array given by its device path", mdDeviceName: "/dev/ms7", statePath: "/sys/class/block/ms7/ms/array_state", content: "active\n", want: "clean", wantWritten: true},
		{name: "clean", mdDeviceName: "md193", statePath: md193StatePath, content: "clean\n", want: "clean"},
		{name: "broken", mdDeviceName: "md193", statePath: md193StatePath, content: "broken\n", want: "broken"},
		{name: "active-idle", mdDeviceName: "md193", statePath: md193StatePath, content: "active-idle\n", want: "active-idle"},
		{name: "write-pending", mdDeviceName: "md193", statePath: md193StatePath, content: "write-pending\n", want: "write-pending"},
		{name: "readonly", mdDeviceName: "md193", statePath: md193StatePath, content: "readonly\n", want: "readonly"},
		{name: "read-auto", mdDeviceName: "md193", statePath: md193StatePath, content: "read-auto\n", want: "read-auto"},
		{name: "inactive", mdDeviceName: "md193", statePath: md193StatePath, content: "inactive\n", want: "inactive"},
		{name: "a refused write is read back", mdDeviceName: "md193", statePath: md193StatePath, content: "active\n", readOnlyFile: true, want: "active", wantLogs: 1},
		{name: "a busy md array is not worth a log line", mdDeviceName: "md193", statePath: md193StatePath, content: "active\n", writeErr: syscall.EBUSY, want: "active"},
		{name: "a break that comes out is logged", mdDeviceName: "md193", statePath: md193StatePath, content: "active\n", becomes: "broken\n", want: "broken", wantLogs: 1},
		{name: "no such md array", mdDeviceName: "md193", statePath: md193StatePath, openErr: os.ErrNotExist, want: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "array_state")
			err := os.WriteFile(path, []byte(tt.content), 0o600)
			if err != nil {
				t.Fatalf("write the state file: %v", err)
			}
			fileFlag := os.O_RDWR
			if tt.readOnlyFile {
				fileFlag = os.O_RDONLY
			}
			stateFile, err := os.OpenFile(path, fileFlag, 0) //nolint:gosec // the test's own file
			if err != nil {
				t.Fatalf("open the state file: %v", err)
			}
			defer stateFile.Close() //nolint:errcheck // the tested function closes it first

			opened := []string{}
			flags := []int{}
			patches := gomonkey.ApplyFunc(os.OpenFile, func(name string, flag int, _ os.FileMode) (*os.File, error) {
				opened = append(opened, name)
				flags = append(flags, flag)
				if tt.openErr != nil {
					return nil, tt.openErr
				}

				return stateFile, nil
			})
			if tt.writeErr != nil || tt.becomes != "" {
				patches.ApplyMethodFunc(stateFile, "WriteAt", func(_ []byte, _ int64) (int, error) {
					if tt.writeErr != nil {
						return 0, tt.writeErr
					}

					return syscall.Pwrite(int(stateFile.Fd()), []byte(tt.becomes), 0) //nolint:gosec // a file descriptor
				})
			}
			logs := []string{}
			patches.ApplyFunc(csilog.LogInfoS, func(_ context.Context, message string, _ ...any) { logs = append(logs, message) })
			patches.ApplyFunc(csilog.LogWarningS, func(_ context.Context, message string, _ ...any) { logs = append(logs, message) })
			got := SettleMDDeviceState(t.Context(), tt.mdDeviceName)
			patches.Reset()

			// A plain file keeps the tail of the longer old text: "cleane".
			if got != tt.want && (!tt.wantWritten || !strings.HasPrefix(got, tt.want)) {
				t.Errorf("SettleMDDeviceState() = %q, want %q", got, tt.want)
			}
			if len(logs) != tt.wantLogs {
				t.Errorf("logged %q, want %d lines", logs, tt.wantLogs)
			}
			if len(opened) != 1 || opened[0] != tt.statePath {
				t.Errorf("opened %v, want %s once", opened, tt.statePath)
			}
			if len(flags) != 1 || flags[0] != os.O_RDWR {
				t.Errorf("open flags %v, want O_RDWR alone (%d): the file is never created or truncated", flags, os.O_RDWR)
			}
			content, err := os.ReadFile(path) //nolint:gosec // the test's own file
			if err != nil {
				t.Fatalf("read the state file: %v", err)
			}
			if tt.wantWritten && !strings.HasPrefix(string(content), "clean") {
				t.Errorf("the file reads %q, want it to start with clean", content)
			}
			if !tt.wantWritten && string(content) != tt.content && string(content) != tt.becomes {
				t.Errorf("the file reads %q, want %q untouched", content, tt.content)
			}
		})
	}
}
