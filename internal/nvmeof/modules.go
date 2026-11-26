// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package nvmeof

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/meshstor/meshstor-csi/internal/network"
)

// SysModulePath is the sysfs path that exposes one directory per loaded kernel
// module.
//
//nolint:gochecknoglobals // make path configurable for testing
var SysModulePath = "/sys/module"

// MinRecommendedNVMeCoreTimeout and MaxRecommendedNVMeCoreTimeout bound nvme_core's
// io_timeout and admin_timeout, in seconds: 1 s suits server-grade drives (Intel
// Optane), 5 s worn consumer drives that hold a command up to 4.6 s under heavy writes.
const (
	MinRecommendedNVMeCoreTimeout = 1
	MaxRecommendedNVMeCoreTimeout = 5
)

// ErrRequiredModulesNotLoaded indicates the node is missing one or more kernel
// modules required for NVMe-oF.
var ErrRequiredModulesNotLoaded = errors.New("required NVMe-oF kernel modules not loaded")

// EnsureRequiredModulesLoaded verifies the kernel modules the node plugin needs
// for NVMe-oF are loaded, returning an actionable error if any are missing.
//
// nvmet_tcp (target/export) and nvme_tcp (host/import) are always required.
// The RDMA transports nvmet_rdma and nvme_rdma are required only when the node
// has an RDMA link, since RDMA is otherwise unused. Loading a transport module
// pulls in its core (nvmet, nvme_fabrics), so checking the transports suffices.
func EnsureRequiredModulesLoaded(ctx context.Context) error {
	required := []string{"nvmet_tcp", "nvme_tcp"}

	// RDMA detection is best-effort: GetRDMAInterfaces already treats missing
	// tooling or netlink failures as "no RDMA", so we require the RDMA modules
	// only when a link is actually reported.
	rdmaLinks, _ := network.GetRDMAInterfaces(ctx) //nolint:errcheck // RDMA detection is best-effort
	if len(rdmaLinks) > 0 {
		required = append(required, "nvmet_rdma", "nvme_rdma")
	}

	missing := make([]string, 0, len(required))
	for _, name := range required {
		_, err := os.Stat(filepath.Join(SysModulePath, name))
		if err != nil {
			missing = append(missing, name)
		}
	}

	if len(missing) == 0 {
		return nil
	}

	return fmt.Errorf(
		"%w on this node: %s; "+
			"load them on the host with `modprobe %s` (persist via /etc/modules-load.d/), "+
			"then the node plugin can export/import partitions over NVMe-oF",
		ErrRequiredModulesNotLoaded, strings.Join(missing, ", "), strings.Join(missing, " "),
	)
}

// NVMeCoreTimeouts reads nvme_core's io_timeout and admin_timeout, in seconds.
func NVMeCoreTimeouts() (int, int, error) {
	timeouts := make([]int, 0, 2) //nolint:mnd // io_timeout and admin_timeout
	for _, name := range []string{"io_timeout", "admin_timeout"} {
		content, err := os.ReadFile(filepath.Join(SysModulePath, "nvme_core", "parameters", name)) //nolint:gosec // fixed sysfs path, no user input
		if err != nil {
			return 0, 0, fmt.Errorf("failed to read nvme_core %s: %w", name, err)
		}
		value, err := strconv.Atoi(strings.TrimSpace(string(content)))
		if err != nil {
			return 0, 0, fmt.Errorf("failed to parse nvme_core %s %q: %w", name, content, err)
		}
		timeouts = append(timeouts, value)
	}

	return timeouts[0], timeouts[1], nil
}
