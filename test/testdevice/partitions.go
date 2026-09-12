// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package testdevice

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

var (
	errPartitionCount   = errors.New("carved the wrong number of partitions")
	errDeletePartitions = errors.New("delete partitions")
	errNodeMissing      = errors.New("partition node did not appear")
)

const (
	// settleTimeout matches the one goparted uses, so a scratch partition
	// appears under the same udev budget the production path allows itself.
	settleTimeout = "--timeout=10"
	// nodeWaitRetries x nodeWaitInterval bounds the wait for /dev/<partition>
	// after the table write; udev creates the node asynchronously.
	nodeWaitRetries  = 100
	nodeWaitInterval = 100 * time.Millisecond
)

// CreatePartitions carves one partition per entry of sizesMB onto deviceName
// and returns their kernel names ("loop777p1", ...) in the order requested.
//
// Partition numbers come from sgdisk's first-free allocation rather than fixed
// indexes: the scratch device is shared, so a leaked partition from another
// package must not collide. The caller MUST hold the device lock.
func CreatePartitions(deviceName string, sizesMB []int) ([]string, error) {
	before, err := listPartitions(deviceName)
	if err != nil {
		return nil, err
	}

	devicePath := filepath.Join("/dev", deviceName)
	args := make([]string, 0, len(sizesMB)+1)
	for _, sizeMB := range sizesMB {
		args = append(args, fmt.Sprintf("--new=0:0:+%dM", sizeMB))
	}
	args = append(args, devicePath)
	output, err := exec.Command("sgdisk", args...).CombinedOutput() //nolint:gosec,noctx // test-only scratch partitioning
	if err != nil {
		return nil, fmt.Errorf("sgdisk %s: %s: %w", strings.Join(args, " "), strings.TrimSpace(string(output)), err)
	}

	err = reprobe(deviceName)
	if err != nil {
		return nil, err
	}

	after, err := listPartitions(deviceName)
	if err != nil {
		return nil, err
	}
	created := newNames(before, after)
	if len(created) != len(sizesMB) {
		return nil, fmt.Errorf("%w on %s: carved %d, want %d", errPartitionCount, deviceName, len(created), len(sizesMB))
	}

	for _, name := range created {
		err = waitForNode(name)
		if err != nil {
			return nil, err
		}
	}

	return created, nil
}

// DeletePartitions removes the named partitions from deviceName's table. It is
// best-effort per partition so one stuck entry cannot strand the rest.
func DeletePartitions(deviceName string, partitionNames []string) error {
	devicePath := filepath.Join("/dev", deviceName)
	var failures []string
	// One sgdisk call for every partition: each invocation rewrites both GPT
	// headers, so deleting them one at a time pays that cost per partition.
	args := make([]string, 0, len(partitionNames)+1)
	for _, name := range partitionNames {
		number, err := partitionNumber(deviceName, name)
		if err != nil {
			failures = append(failures, err.Error())

			continue
		}
		args = append(args, "--delete="+strconv.Itoa(number))
	}
	if len(args) == 0 {
		return nil
	}
	args = append(args, devicePath)
	output, err := exec.Command("sgdisk", args...).CombinedOutput() //nolint:gosec,noctx // test-only scratch partitioning
	if err != nil {
		failures = append(failures, fmt.Sprintf("sgdisk %s: %s: %v", strings.Join(args, " "), strings.TrimSpace(string(output)), err))
	}

	err = reprobe(deviceName)
	if err != nil {
		failures = append(failures, err.Error())
	}
	if len(failures) > 0 {
		return fmt.Errorf("%w on %s: %s", errDeletePartitions, deviceName, strings.Join(failures, "; "))
	}

	return nil
}

// WipePartition clears any MD superblock and filesystem signature left on a
// pooled partition. Pool entries are reused across tests, so without this a
// test inherits the previous one's superblock and mdadm arbitrates against a
// member the test never created.
func WipePartition(partitionName string) error {
	partitionPath := filepath.Join("/dev", partitionName)
	// --zero-superblock first: wipefs does not know the MD superblock lives at
	// the tail of the member for metadata 1.2.
	output, err := exec.Command("mdadm", "--zero-superblock", "--force", partitionPath).CombinedOutput() //nolint:gosec,noctx // test-only scratch wipe
	// mdadm exits non-zero when there was no superblock to zero, which is the
	// common case for a fresh pool entry and not a failure.
	if err != nil && !strings.Contains(string(output), "Unrecognised md component device") {
		return fmt.Errorf("zero superblock %s: %s: %w", partitionName, strings.TrimSpace(string(output)), err)
	}
	output, err = exec.Command("wipefs", "--all", partitionPath).CombinedOutput() //nolint:gosec,noctx // test-only scratch wipe
	if err != nil {
		return fmt.Errorf("wipefs %s: %s: %w", partitionName, strings.TrimSpace(string(output)), err)
	}

	return nil
}

// reprobe makes the kernel adopt the table just written and waits for udev to
// finish creating or removing the partition nodes.
func reprobe(deviceName string) error {
	devicePath := filepath.Join("/dev", deviceName)
	output, err := exec.Command("partprobe", devicePath).CombinedOutput() //nolint:gosec,noctx // test-only scratch partitioning
	if err != nil {
		return fmt.Errorf("partprobe %s: %s: %w", devicePath, strings.TrimSpace(string(output)), err)
	}
	output, err = exec.Command("udevadm", "settle", settleTimeout).CombinedOutput() //nolint:gosec,noctx // test-only scratch partitioning
	if err != nil {
		return fmt.Errorf("udevadm settle: %s: %w", strings.TrimSpace(string(output)), err)
	}

	return nil
}

// listPartitions returns deviceName's partition kernel names, sorted by
// partition number so creation order is recoverable from a set difference.
func listPartitions(deviceName string) ([]string, error) {
	entries, err := os.ReadDir(filepath.Join("/sys/block", deviceName))
	if err != nil {
		return nil, fmt.Errorf("read sysfs for %s: %w", deviceName, err)
	}

	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), deviceName) {
			continue
		}
		_, err = partitionNumber(deviceName, entry.Name())
		if err != nil {
			continue // not a partition directory
		}
		names = append(names, entry.Name())
	}
	slices.SortFunc(names, func(a, b string) int {
		left, _ := partitionNumber(deviceName, a)
		right, _ := partitionNumber(deviceName, b)

		return cmp.Compare(left, right)
	})

	return names, nil
}

// newNames returns the entries of after that are absent from before, keeping
// after's order. sgdisk hands out ascending free numbers, so that order is the
// order the sizes were requested in.
func newNames(before, after []string) []string {
	existing := make(map[string]bool, len(before))
	for _, name := range before {
		existing[name] = true
	}

	var created []string
	for _, name := range after {
		if existing[name] {
			continue
		}
		created = append(created, name)
	}

	return created
}

func partitionNumber(deviceName, partitionName string) (int, error) {
	raw, err := os.ReadFile(filepath.Join("/sys/block", deviceName, partitionName, "partition")) //nolint:gosec // a sysfs path built from the scratch device name
	if err != nil {
		return 0, fmt.Errorf("read partition number of %s: %w", partitionName, err)
	}
	number, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		return 0, fmt.Errorf("parse partition number of %s: %w", partitionName, err)
	}

	return number, nil
}

func waitForNode(partitionName string) error {
	partitionPath := filepath.Join("/dev", partitionName)
	for range nodeWaitRetries {
		_, err := os.Stat(partitionPath)
		if err == nil {
			return nil
		}
		time.Sleep(nodeWaitInterval)
	}

	return fmt.Errorf("%w: %s", errNodeMissing, partitionPath)
}
