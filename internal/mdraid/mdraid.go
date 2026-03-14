// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package mdraid

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/meshstor/meshstor-csi/internal/devicecache"
)

// Create runs `mdadm --create` to create a new RAID1 device with the given
// partitions. partitionPaths must be absolute paths (e.g. /dev/nvme0n1p1).
func Create(ctx context.Context, deviceName string, uuid string, partitionPaths []string) error {
	commandArgs := make([]string, 0, 12+len(partitionPaths)) //nolint:mnd // mdadm CLI arguments plus partitions
	commandArgs = append(commandArgs, "mdadm", "--verbose", "--create", "--level=1", "--bitmap=internal", "--raid-devices=2", "--metadata=1.2", "--homehost=any", "--assume-clean")
	commandArgs = append(commandArgs, "--uuid", uuid)
	commandArgs = append(commandArgs, filepath.Join("/dev", deviceName))
	commandArgs = append(commandArgs, partitionPaths...)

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

// RemoveMember runs `mdadm --remove` to remove a member from an MD device.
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
