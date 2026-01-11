package csi

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
)

func zeroMDSuperblock(ctx context.Context, partitionName string) error {
	// commandArgs := []string{"mdadm", "--zero-superblock", "--metadata=1.2", filepath.Join("/dev", partitionName)}
	commandArgs := []string{"wipefs", "--all", filepath.Join("/dev", partitionName)}
	cmd := exec.CommandContext(ctx, commandArgs[0], commandArgs[1:]...) //nolint:gosec // ignore security risk, no user input
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("mdadm zero-superblock failed: %s: %w", strings.TrimSuffix(string(output), "\n"), err)
	}

	return nil
}
