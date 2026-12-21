// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package blkid //nolint:testpackage // patches unexported readSysfsFile

import (
	"context"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
)

// patchProvenSysfs answers the three files the look reads: each file hands out
// its next reading and repeats the last. It returns the paths in read order.
func patchProvenSysfs(t *testing.T, mdDeviceName string, states, samples []string) *[]string {
	t.Helper()

	name := filepath.Base(mdDeviceName)
	subdir := "md"
	if strings.HasPrefix(name, "ms") {
		subdir = "ms"
	}

	statePath := filepath.Join(SysfsClassPath, name, subdir, "array_state")
	inflightPath := filepath.Join(SysfsClassPath, name, "inflight")
	statPath := filepath.Join(SysfsClassPath, name, "stat")

	reads := []string{}
	positions := map[string]int{}
	next := func(path string, count int) int {
		position := positions[path]
		if position < count-1 {
			positions[path]++
		}

		return position
	}

	patches := gomonkey.ApplyFunc(readSysfsFile, func(path string) string {
		reads = append(reads, path)
		switch path {
		case statePath:
			return states[next(path, len(states))]
		case inflightPath, statPath:
			sample := samples[next(path, len(samples))]
			if sample == "" {
				return ""
			}
			if sample == "short" && path == statPath {
				return "1 2 3"
			}
			if sample == "short" {
				return "7"
			}
			fields := strings.Fields(sample)
			completed, _ := strconv.Atoi(fields[0])
			inFlight, _ := strconv.Atoi(fields[1])
			if path == statPath {
				return strings.TrimSpace(fmt.Sprintf(
					"1508138        0 59836599    27234 %8d       26 516825989   783083        0   235854   810318        0        0        0        0        0        0", completed))
			}

			return strings.TrimSpace(fmt.Sprintf("0 %8d", inFlight))
		default:
			t.Errorf("unexpected sysfs read %q", path)

			return ""
		}
	})
	t.Cleanup(patches.Reset)

	return &reads
}

//nolint:paralleltest,gocognit,funlen // gomonkey patches a package-level func; one table
func TestIsMDDeviceProvenNotBroken(t *testing.T) {
	tests := []struct {
		name          string
		mdDeviceName  string // "" means "md193"
		states        []string
		samples       []string
		cancelAfter   time.Duration
		want          bool
		stateReads    int // exact number of array_state reads; 0 = not checked
		minStateReads int
		minElapsed    time.Duration
		maxElapsed    time.Duration
		settled       string // what the write of clean reads back
		settleCalls   int
	}{
		{name: "clean is proven at once", states: []string{"clean"}, want: true, stateReads: 1},
		{name: "clean on an ms array given by its device path", mdDeviceName: "/dev/ms7", states: []string{"clean"}, want: true, stateReads: 1},
		{name: "broken", states: []string{"broken"}, stateReads: 1},
		{name: "readonly", states: []string{"readonly"}, stateReads: 1},
		{name: "read-auto", states: []string{"read-auto"}, stateReads: 1},
		{name: "inactive", states: []string{"inactive"}, stateReads: 1},
		{name: "array_state unreadable", states: []string{""}, stateReads: 1},
		{name: "writes complete in three windows", states: []string{"active"}, samples: []string{"100 2", "110 1", "120 0", "130 0"}, want: true, stateReads: 4, minElapsed: 55 * time.Millisecond},
		{name: "the same on an ms array", mdDeviceName: "ms7", states: []string{"active-idle"}, samples: []string{"100 2", "110 1", "120 0", "130 0"}, want: true, stateReads: 4},
		{
			name: "two proving windows are not enough", states: []string{"active", "active", "active", "active", "active", "broken"},
			samples: []string{"100 2", "110 2", "120 2", "120 2"}, stateReads: 6,
		},
		{name: "no flow and nothing in flight", states: []string{"active", "active", "active", "active", "active", "broken"}, samples: []string{"100 0"}, stateReads: 6},
		{
			name: "a queue that drains is no proof", states: []string{"active", "active", "active", "active", "active", "broken"},
			samples: []string{"100 0", "110 8", "114 8", "118 0", "119 0"}, stateReads: 6,
		},
		{
			name: "a slow queue proves from the last proving sample", states: []string{"active"},
			samples: []string{"100 4", "102 4", "104 4", "106 4", "108 4", "110 4", "112 4", "114 4", "116 4", "118 4"}, want: true, stateReads: 10,
		},
		{name: "a hang's end: as many completed as were in flight", states: []string{"active", "active", "active", "broken"}, samples: []string{"100 4", "104 0", "104 0"}, stateReads: 4},
		{
			name: "write-pending forgets the windows", states: []string{"active", "active", "active", "write-pending", "active", "active", "active", "broken"},
			samples: []string{"100 0", "110 0", "120 0", "130 0", "140 0", "150 0"}, stateReads: 8,
		},
		{name: "turns clean during the look", states: []string{"active", "active-idle", "clean"}, samples: []string{"100 0"}, want: true, stateReads: 3},
		{name: "counters that go backwards are not flow", states: []string{"active", "active", "active", "active", "broken"}, samples: []string{"500 0", "3 0", "6 0", "9 0"}, stateReads: 5},
		{
			name: "counters going backwards forget the windows", states: []string{"active", "active", "active", "active", "active", "broken"},
			samples: []string{"100 0", "110 0", "120 0", "3 0", "6 0"}, stateReads: 6,
		},
		{name: "proves again after counters went backwards", states: []string{"active"}, samples: []string{"500 0", "3 0", "6 0", "9 0", "12 0"}, want: true, stateReads: 5},
		{name: "counters unreadable", states: []string{"active", "active", "active", "broken"}, samples: []string{""}, stateReads: 4, minElapsed: 55 * time.Millisecond},
		{name: "short counter lines", states: []string{"active", "active", "active", "broken"}, samples: []string{"short"}, stateReads: 4},
		{
			name: "no flow for the whole look", states: []string{"active"}, samples: []string{"100 2"},
			minStateReads: 25, minElapsed: 900 * time.Millisecond, maxElapsed: 1500 * time.Millisecond, settled: "active", settleCalls: 1,
		},
		{name: "no flow, then settles to clean", states: []string{"active"}, samples: []string{"100 0"}, settled: "clean", want: true, minElapsed: 900 * time.Millisecond, settleCalls: 1},
		{name: "no flow, then shows a hidden break", states: []string{"active"}, samples: []string{"100 0"}, settled: "broken", settleCalls: 1},
		{name: "no flow, md array gone at the end", states: []string{"active"}, samples: []string{"100 0"}, settled: "", settleCalls: 1},
		{name: "active-idle for the whole look", states: []string{"active-idle"}, samples: []string{"100 0"}, settled: "clean", minElapsed: 900 * time.Millisecond},
		{name: "context ends", states: []string{"active"}, samples: []string{"100 2"}, cancelAfter: 60 * time.Millisecond, maxElapsed: 500 * time.Millisecond},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mdDeviceName := tt.mdDeviceName
			if mdDeviceName == "" {
				mdDeviceName = "md193"
			}

			reads := patchProvenSysfs(t, mdDeviceName, tt.states, tt.samples)
			settleCalls := 0
			settlePatch := gomonkey.ApplyFunc(SettleMDDeviceState, func(_ context.Context, _ string) string {
				settleCalls++

				return tt.settled
			})
			defer settlePatch.Reset()

			ctx := context.Background()
			if tt.cancelAfter > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, tt.cancelAfter)
				defer cancel()
			}

			started := time.Now()
			got := IsMDDeviceProvenNotBroken(ctx, mdDeviceName)
			elapsed := time.Since(started)

			if got != tt.want {
				t.Errorf("IsMDDeviceProvenNotBroken() = %v, want %v", got, tt.want)
			}
			if tt.minElapsed > 0 && elapsed < tt.minElapsed {
				t.Errorf("returned after %v, want at least %v", elapsed, tt.minElapsed)
			}
			if tt.maxElapsed > 0 && elapsed > tt.maxElapsed {
				t.Errorf("returned after %v, want at most %v", elapsed, tt.maxElapsed)
			}

			if settleCalls != tt.settleCalls {
				t.Errorf("clean written %d times, want %d", settleCalls, tt.settleCalls)
			}

			stateReads := 0
			for index, path := range *reads {
				if filepath.Base(path) == "array_state" {
					stateReads++
				}
				if filepath.Base(path) == "stat" && (index == 0 || filepath.Base((*reads)[index-1]) != "inflight") {
					t.Errorf("read %d of stat does not directly follow a read of inflight", index)
				}
			}
			if tt.stateReads > 0 && stateReads != tt.stateReads {
				t.Errorf("array_state read %d times, want %d", stateReads, tt.stateReads)
			}
			if stateReads < tt.minStateReads {
				t.Errorf("array_state read %d times, want at least %d", stateReads, tt.minStateReads)
			}
		})
	}
}
