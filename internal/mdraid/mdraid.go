// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package mdraid

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/pkg/csilog"
)

// Create runs `mdadm --create` to create a new MD RAID device with the given
// partitions. The RAID level is determined by numberOfCopies and drivesPerCopy:
//
//   - drivesPerCopy=1              → RAID1 (mirror)
//   - numberOfCopies=1, drivesPerCopy≥2 → RAID10 (striped mirror, degraded)
//   - numberOfCopies≥2, drivesPerCopy≥2 → RAID10 (striped mirror)
//
// partitionPaths must be absolute paths (e.g. /dev/nvme0n1p1). If fewer
// partitions are provided than the RAID level requires, the remaining slots
// are filled with "missing" placeholders automatically.
func Create(ctx context.Context, deviceName string, uuid string, numberOfCopies int, drivesPerCopy int, partitionPaths []string) error {
	level, layout, raidDevices, err := DetermineRAIDLevel(numberOfCopies, drivesPerCopy)
	if err != nil {
		return err
	}

	// Pad with "missing" placeholders up to the effective raid-devices count
	// (e.g. RAID10 degraded with numberOfCopies=1, drivesPerCopy=2 needs 4
	// devices but the caller may supply only 2 real partitions).
	allPaths := partitionPaths
	for len(allPaths) < raidDevices {
		allPaths = append(allPaths, "missing")
	}

	commandArgs := make([]string, 0, 14+len(allPaths)) //nolint:mnd // mdadm CLI arguments plus partitions
	commandArgs = append(commandArgs, "mdadm", "--verbose", "--create", "--level="+level, "--bitmap=auto")
	commandArgs = append(commandArgs, "--raid-devices="+strconv.Itoa(raidDevices), "--metadata=1.2", "--homehost=any", "--assume-clean")
	if layout != "" {
		commandArgs = append(commandArgs, "--layout="+layout)
	}
	commandArgs = append(commandArgs, "--uuid", uuid)
	commandArgs = append(commandArgs, filepath.Join("/dev", deviceName))
	commandArgs = append(commandArgs, allPaths...)

	cmd := exec.CommandContext(ctx, commandArgs[0], commandArgs[1:]...) //nolint:gosec // no user input
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("mdadm create failed: %s: %w", strings.TrimSuffix(string(output), "\n"), err)
	}
	devicecache.Invalidate(ctx)

	return nil
}

// Assemble runs `mdadm --assemble --run` to reassemble an existing RAID device
// from the given partitions.
func Assemble(ctx context.Context, deviceName string, partitionPaths []string) error {
	mdDevicePath := filepath.Join("/dev", deviceName)
	commandArgs := make([]string, 0, 4+1+len(partitionPaths)) //nolint:mnd // mdadm CLI arguments plus device plus partitions
	commandArgs = append(commandArgs, "mdadm", "--verbose", "--assemble", "--run")
	commandArgs = append(commandArgs, mdDevicePath)
	commandArgs = append(commandArgs, partitionPaths...)

	cmd := exec.CommandContext(ctx, commandArgs[0], commandArgs[1:]...) //nolint:gosec // no user input
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("mdadm assemble failed: %s: %w", strings.TrimSuffix(string(output), "\n"), err)
	}
	devicecache.Invalidate(ctx)

	return nil
}

// Stop runs `mdadm --stop` to deactivate an MD device.
func Stop(ctx context.Context, deviceName string) error {
	devicePath := filepath.Join("/dev", deviceName)
	commandArgs := []string{"mdadm", "--verbose", "--stop", devicePath}
	cmd := exec.CommandContext(ctx, commandArgs[0], commandArgs[1:]...) //nolint:gosec // no user input
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("mdadm stop failed: %s: %w", strings.TrimSuffix(string(output), "\n"), err)
	}
	devicecache.Invalidate(ctx)

	return nil
}

// ReplaceMember runs `mdadm --replace` to replace a member in an MD device.
// The new member must already be part of the array (e.g. added as a spare via
// AddMember) before calling this function.
func ReplaceMember(ctx context.Context, deviceName string, oldMemberName string, newMemberName string) error {
	mdDevicePath := filepath.Join("/dev", deviceName)
	oldMemberPath := filepath.Join("/dev", oldMemberName)
	newMemberPath := filepath.Join("/dev", newMemberName)
	commandArgs := []string{"mdadm", "--verbose", "--manage", mdDevicePath, "--replace", oldMemberPath, "--with", newMemberPath}
	cmd := exec.CommandContext(ctx, commandArgs[0], commandArgs[1:]...) //nolint:gosec // no user input
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("mdadm replace failed: %s: %w", strings.TrimSuffix(string(output), "\n"), err)
	}
	devicecache.Invalidate(ctx)

	return nil
}

// FailMember runs `mdadm --fail` to mark a member as faulty in an MD device.
func FailMember(ctx context.Context, deviceName string, memberName string) error {
	mdDevicePath := filepath.Join("/dev", deviceName)
	memberPath := filepath.Join("/dev", memberName)
	commandArgs := []string{"mdadm", "--verbose", "--manage", mdDevicePath, "--fail", memberPath}
	cmd := exec.CommandContext(ctx, commandArgs[0], commandArgs[1:]...) //nolint:gosec // no user input
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("mdadm fail failed: %s: %w", strings.TrimSuffix(string(output), "\n"), err)
	}
	devicecache.Invalidate(ctx)

	return nil
}

// RemoveMember runs `mdadm --remove` to remove a member from an MD device.
// The bare kernel name (e.g. "nvme2n1") is passed instead of "/dev/nvme2n1" so
// that mdadm takes its sysfs path (/sys/block/mdN/md/dev-<name>/state) and
// succeeds even when the underlying block device node has already disappeared
// (e.g. after an NVMe-oF disconnect leaves a faulty member with no /dev node).
func RemoveMember(ctx context.Context, deviceName string, memberName string) error {
	mdDevicePath := filepath.Join("/dev", deviceName)
	commandArgs := []string{"mdadm", "--verbose", "--remove", mdDevicePath, memberName}
	cmd := exec.CommandContext(ctx, commandArgs[0], commandArgs[1:]...) //nolint:gosec // no user input
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("mdadm remove failed: %s: %w", strings.TrimSuffix(string(output), "\n"), err)
	}
	devicecache.Invalidate(ctx)

	return nil
}

// ErrGrowResyncInProgress indicates that mdadm --grow failed because the
// array is currently performing a resync or recovery (EBUSY from kernel).
// The caller should retry after the sync completes.
var ErrGrowResyncInProgress = errors.New("mdadm grow failed: array is resyncing")

// Grow runs `mdadm --grow --size=max` to expand the RAID array to use the
// full size of its component devices. This should be called after all member
// partitions have been grown.
//
// Returns ErrGrowResyncInProgress if the array is currently performing
// resync/recovery (EBUSY from kernel). The caller should retry after the
// sync completes.
func Grow(ctx context.Context, deviceName string) error {
	mdDevicePath := filepath.Join("/dev", deviceName)
	commandArgs := []string{"mdadm", "--verbose", "--grow", mdDevicePath, "--size=max"}
	cmd := exec.CommandContext(ctx, commandArgs[0], commandArgs[1:]...) //nolint:gosec // no user input
	output, err := cmd.CombinedOutput()
	if err != nil {
		outputStr := strings.TrimSuffix(string(output), "\n")
		if strings.Contains(outputStr, "performing resync/recovery") {
			return fmt.Errorf("%w: %s", ErrGrowResyncInProgress, outputStr)
		}

		return fmt.Errorf("mdadm grow failed: %s: %w", outputStr, err)
	}
	devicecache.Invalidate(ctx)

	return nil
}

// AddMember runs `mdadm --manage --add` (or --re-add) to add a single
// partition to an existing MD device.
//
//nolint:revive // yes, reAdd is control flag
func AddMember(ctx context.Context, deviceName string, partitionPath string, reAdd bool) error {
	mdDevicePath := filepath.Join("/dev", deviceName)
	addFlag := "--add"
	if reAdd {
		addFlag = "--re-add"
	}
	commandArgs := []string{"mdadm", "--verbose", "--manage", addFlag, mdDevicePath, partitionPath}
	cmd := exec.CommandContext(ctx, commandArgs[0], commandArgs[1:]...) //nolint:gosec // no user input
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("mdadm add failed: %s: %w", strings.TrimSuffix(string(output), "\n"), err)
	}
	devicecache.Invalidate(ctx)

	return nil
}

var errMemberDidNotAppear = errors.New("member did not appear in MD device within timeout")

// WaitForMember blocks until the named partition appears as a member of the
// given MD device by polling sysfs. Returns nil once the member directory
// /sys/block/<mdDevice>/md/dev-<memberName> exists.
func WaitForMember(ctx context.Context, mdDeviceName string, memberName string) error {
	deadline := time.Now().Add(30 * time.Second) //nolint:mnd // timeout for member addition
	memberDir := filepath.Join("/sys/block", mdDeviceName, "md", "dev-"+memberName)

	for {
		_, err := os.Stat(memberDir)
		if err == nil {
			return nil
		}

		if time.Now().After(deadline) {
			return fmt.Errorf("%w: %s in %s", errMemberDidNotAppear, memberName, mdDeviceName)
		}

		csilog.LogInfoS(ctx, "waiting for member to appear in MD device",
			"memberName", memberName, "mdDevice", mdDeviceName)
		devicecache.Invalidate(ctx)

		if ctx.Err() != nil {
			return ctx.Err()
		}

		time.Sleep(time.Second) //nolint:mnd // poll interval for member addition

		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
}

// AddMembers adds multiple partitions to an MD device, one at a time.
func AddMembers(ctx context.Context, deviceName string, partitionPaths []string, reAdd bool) error {
	for _, partitionPath := range partitionPaths {
		err := AddMember(ctx, deviceName, partitionPath, reAdd)
		if err != nil {
			return err
		}
	}

	return nil
}
