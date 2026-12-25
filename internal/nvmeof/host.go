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

	"github.com/google/uuid"
	"golang.org/x/sync/singleflight"

	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

// hostIDNamespace is the name-based UUID namespace of the host ID Connect
// derives from a host NQN. Changing it changes every node's host ID.
const hostIDNamespace = "4ca781e2-627b-4c0e-b9d1-4022da06ea54"

// connectTimeout ends an nvme process that hangs. Without a limit every later
// connect to that node would wait for it until the driver restarts. Over RDMA the
// kernel waits up to 82 s for a node that does not answer, and a reconcile pass has
// 30 s for all nodes. A connect to a healthy node takes well under a second. A process
// that waits inside the kernel ends only when the kernel lets go of it.
const connectTimeout = 10 * time.Second

//nolint:gochecknoglobals // calls that need the same node at the same time find each other here
var runningConnects singleflight.Group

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
// Callers that need the same target at the same time wait for one run and share
// its failure; a caller whose context ends leaves at once.
//
// Flag rationale:
//
//	--trsvcid / --traddr / --transport / --nqn / --hostnqn
//	                         standard target-addressing parameters.
//	--hostid                 a fixed UUID derived from the host NQN. The
//	                         kernel pairs one host ID with one host NQN and
//	                         refuses a connect that breaks the pair. Left
//	                         out, nvme-cli takes the firmware's system UUID,
//	                         or a new random one per connect where there is
//	                         none, and the node then keeps only its first
//	                         remote node; the system UUID may also be the host
//	                         ID of the host's own NVMe-oF connections.
//	--dhchap-secret / --dhchap-ctrl-secret
//	                         the cluster keys: the host proves itself to
//	                         the target, the target to the host. nvme-cli
//	                         takes them only on argv or in a config file
//	                         whose connect mode ignores the flags below.
//	--nr-io-queues=16        multiple NVMe/TCP queues on one 100 GbE link
//	                         are highly beneficial — each queue is a
//	                         separate TCP socket + submission context.
//	                         Measured 8 → 64 queues cutting
//	                         latency from 415 µs to 240 µs and raising
//	                         IOPS from 617K to 1.06M on one 100 GbE link.
//	                         16 is a reasonable default; on large NUMA
//	                         hosts with many NIC RSS queues, increase to
//	                         min(NUMA-local cores, NIC combined queues).
//
// Connection-failure knobs. Values below are deliberately tighter than
// vendor defaults because MeshStor's reconciler re-attaches replicas
// itself and does not rely on kernel-level indefinite retry:
//
//	--keep-alive-tmo=1       detect a dead controller within one second.
//	--fast_io_fail_tmo=1     return I/O errors quickly on path failure.
//	--ctrl-loss-tmo=3        give up the controller after 3 s; the
//	                         member drops and is re-added via bitmap
//	                         once the reconciler re-establishes the
//	                         session.
//	--reconnect-delay=1      retry the TCP session every second.
//
// Options intentionally NOT set:
//
//	--queue-size=128         default is already adequate for OLTP; raise
//	                         only for streaming workloads.
//	--nr-poll-queues=…       poll queues are pure CPU burn on NVMe/TCP
//	                         unless the application emits RWF_HIPRI.
//	--hdr-digest             header CRC32C (~8–24 B per PDU). Cheap, and
//	                         catches framing corruption.
//	--data-digest            we do NOT set --data-digest — per-4 KiB CRC32C at
//	                         100 Gbps is CPU-expensive and is redundant
//	                         when the upper layer already checksums
//	                         (e.g. PostgreSQL data_checksums=on).
//	-v                       never: verbose libnvme prints both secrets on
//	                         every connect. One failure path prints them
//	                         even without it, so the output is redacted
//	                         before it reaches the error callers log.
func Connect(ctx context.Context, transport, subsystemNQN, hostNQN, remoteAddress, port string, keys AuthenticationKeys) error {
	if keys == (AuthenticationKeys{}) {
		return ErrAuthenticationKeysRequired
	}

	commandArgs := []string{
		"nvme", "connect",
		"--trsvcid", port,
		"--hostnqn", hostNQN,
		"--hostid", uuid.NewSHA1(uuid.MustParse(hostIDNamespace), []byte(hostNQN)).String(),
		"--traddr", remoteAddress,
		"--transport", transport,
		"--nqn", subsystemNQN,
		"--dhchap-secret", keys.HostKey,
		"--dhchap-ctrl-secret", keys.ControllerKey,
		"--nr-io-queues=16",
		// minimal connection timeouts which work for multipath
		"--keep-alive-tmo=1",
		"--fast_io_fail_tmo=1",
		"--ctrl-loss-tmo=3",
		"--reconnect-delay=1",
	}
	// A connect outlives its caller, so a caller whose time is up starts none.
	if ctx.Err() != nil {
		return ctx.Err()
	}
	// The kernel runs connects one after another, and one to a node that does not
	// answer takes about 3 s, so callers that need the same node wait for one connect.
	// It outlives the caller that started it: others may wait for its result.
	isOwnConnect := false
	connectDone := runningConnects.DoChan(subsystemNQN+" "+remoteAddress, func() (any, error) {
		isOwnConnect = true
		connectCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), connectTimeout)
		defer cancel()
		cmd := exec.CommandContext(connectCtx, commandArgs[0], commandArgs[1:]...) //nolint:gosec // no user input
		output, err := cmd.CombinedOutput()
		if err != nil {
			return nil, fmt.Errorf("nvme connect failed: %s: %w", strings.TrimSuffix(RedactAuthenticationKeys(string(output), keys), "\n"), err)
		}

		return output, nil
	})
	select {
	case <-ctx.Done():
		return ctx.Err()
	case result := <-connectDone:
		if result.Err != nil || isOwnConnect {
			return result.Err
		}
	}

	// Another caller connected the node. A connect of its own tells this caller
	// "already connected"; the rescan that follows gives the kernel time to list
	// the node's partitions.
	return Connect(ctx, transport, subsystemNQN, hostNQN, remoteAddress, port, keys)
}
