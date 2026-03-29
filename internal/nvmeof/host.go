// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package nvmeof

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

// ListConnectedSubsystems reads sysfs to find NVMe subsystems managed by
// meshstor. Returns a map of subsystem NQN to device name.
func ListConnectedSubsystems() (map[string]string, error) {
	files, err := os.ReadDir(SysfsClassNVMEPath)
	if err != nil {
		return nil, err
	}

	connectedSubsystems := make(map[string]string, 0)
	for _, file := range files {
		if !file.IsDir() && file.Type()&os.ModeSymlink == 0 {
			continue
		}
		subsysnqn, err := os.ReadFile(filepath.Join(SysfsClassNVMEPath, file.Name(), "subsysnqn"))
		if err != nil {
			return nil, err
		}
		if !strings.HasPrefix(strings.TrimSpace(string(subsysnqn)), blkid.NVMEoFSubsystemPrefix) {
			continue
		}
		connectedSubsystems[strings.TrimSpace(string(subsysnqn))] = file.Name()
	}

	return connectedSubsystems, nil
}

// RescanSubsystem triggers a controller rescan for the given NVMe device.
func RescanSubsystem(deviceName string) error {
	devicePath := filepath.Join(SysfsClassNVMEPath, deviceName, "rescan_controller")
	err := os.WriteFile(devicePath, []byte("1"), 0o600) //nolint:mnd // default permission is --w-------
	if err != nil {
		return err
	}

	return nil
}

// MeasureControllerLatency measures the response time of an NVMe controller
// by running `nvme id-ctrl` with a 1-second timeout.
func MeasureControllerLatency(ctx context.Context, deviceName string) (time.Duration, error) {
	ctx, cancel := context.WithTimeout(ctx, 1*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, "nvme", "id-ctrl", filepath.Join("/dev", deviceName), "-o", "json") //nolint:gosec // no user input
	start := time.Now()
	_, err := cmd.CombinedOutput()
	duration := time.Since(start)
	if err != nil {
		return duration, err
	}

	return duration, nil
}

// Disconnect runs `nvme disconnect` to tear down an existing NVMe-oF connection
// identified by its subsystem NQN. This is used to clean up stale connections
// where the kernel reports "already connected" but the subsystem is not visible in sysfs.
func Disconnect(ctx context.Context, subsystemNQN string) error {
	cmd := exec.CommandContext(ctx, "nvme", "disconnect", "--nqn", subsystemNQN) //nolint:gosec // no user input
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("nvme disconnect failed: %s: %w", strings.TrimSuffix(string(output), "\n"), err)
	}

	return nil
}

// Connect runs `nvme connect` to establish a connection to a remote NVMe-oF target.
func Connect(ctx context.Context, transport, subsystemNQN, hostNQN, remoteAddress, port string) error {
	commandArgs := []string{
		"nvme", "connect",
		"--trsvcid", port,
		"--hostnqn", hostNQN,
		"--traddr", remoteAddress,
		"--transport", transport,
		"--nqn", subsystemNQN,
		// minimal connection timeouts which works for multipath
		"--keep-alive-tmo=1",
		"--fast_io_fail_tmo=1",
		"--ctrl-loss-tmo=3",
		"--reconnect-delay=1",
	}
	cmd := exec.CommandContext(ctx, commandArgs[0], commandArgs[1:]...) //nolint:gosec // no user input
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("nvme connect failed: %s: %w", strings.TrimSuffix(string(output), "\n"), err)
	}

	return nil
}
