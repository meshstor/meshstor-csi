// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package nodeinfo

import (
	"context"
	"errors"
	"net"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/meshstor/meshstor-csi/internal/nvmeof"
)

const (
	// roundTripTimeout stays below the 1 s after which the kernel repeats a
	// connect that got no answer, so a repeated connect is never timed.
	roundTripTimeout = 500 * time.Millisecond

	// roundTripHold gives the NVMe-oF target time to accept the connection. For
	// one closed earlier it logs an error, and kernel 6.12 also leaks memory.
	roundTripHold = time.Second

	// connectSpacing keeps the connects of one pass from delaying each other,
	// which would count as network latency on a node with few CPUs.
	connectSpacing = 5 * time.Millisecond

	// firstConnectsInterval is the time between the first connects to a node.
	firstConnectsInterval = time.Second

	// latencyWaitTimeout leaves the first connects time to end. A driver start
	// waits no longer, whatever holds them up.
	latencyWaitTimeout  = 10 * time.Second
	latencyPollInterval = 200 * time.Millisecond

	// maxRoundTrips is about 5 minutes of reconcile passes.
	maxRoundTrips = 30

	// minRoundTrips keeps one or two slow connects from deciding a placement.
	minRoundTrips = 5

	// failedRoundTrip stands for a connect that failed. It sorts before every
	// real value, so it becomes the median when most connects fail.
	failedRoundTrip = time.Duration(-1)
)

//nolint:gochecknoglobals // one reconcile pass fills it, later passes and NodeStageVolume read it
var (
	roundTripsMutex sync.Mutex
	roundTrips      = make(map[string][]time.Duration)
)

// measureRoundTrip times a TCP connect to address. A refusal takes one round
// trip too, and a node that has exported nothing since its boot refuses.
func measureRoundTrip(ctx context.Context, address string) (time.Duration, error) {
	dialer := net.Dialer{Timeout: roundTripTimeout}
	startTime := time.Now()
	connection, err := dialer.DialContext(ctx, "tcp", address)
	roundTrip := time.Since(startTime)
	if errors.Is(err, syscall.ECONNREFUSED) {
		return roundTrip, nil
	}
	if err != nil {
		return 0, err
	}

	time.Sleep(roundTripHold)

	return roundTrip, connection.Close()
}

// isLatencyMeasured is false for a node without a driver heartbeat: it may not
// run MeshStor.
func isLatencyMeasured(node NodeInfo) bool {
	return !node.IsLocal && node.Ready && (node.IsTCPReachable || node.IsRDMAReachable)
}

// MeasureNetworkLatency starts one connect to each remote node and returns at
// once. A node not measured before gets as many as a latency needs, so it is
// known after about 5 s. The connects outlive the caller, so they ignore its cancel.
func MeasureNetworkLatency(ctx context.Context, nodes map[string]NodeInfo) {
	roundTripsMutex.Lock()
	defer roundTripsMutex.Unlock()

	for nodeID := range roundTrips {
		if !isLatencyMeasured(nodes[nodeID]) {
			delete(roundTrips, nodeID)
		}
	}

	connectCount := 0
	for nodeID, node := range nodes {
		if !isLatencyMeasured(node) {
			continue
		}

		// The address the driver would import from. On the RDMA port nothing
		// listens for TCP, so an RDMA node refuses, and that is timed as well.
		address := net.JoinHostPort(node.TCPAddresses, nvmeof.TCPPort)
		if node.IsRDMAReachable {
			address = net.JoinHostPort(node.RDMAAddresses, nvmeof.RDMAPort)
		}
		delay := time.Duration(connectCount) * connectSpacing
		connectCount++

		nodeConnects := 1
		if roundTrips[nodeID] == nil {
			roundTrips[nodeID] = []time.Duration{}
			nodeConnects = minRoundTrips
		}

		for i := range nodeConnects {
			go func() {
				time.Sleep(delay + time.Duration(i)*firstConnectsInterval)
				roundTrip, err := measureRoundTrip(context.WithoutCancel(ctx), address)
				if err != nil {
					roundTrip = failedRoundTrip
				}

				roundTripsMutex.Lock()
				defer roundTripsMutex.Unlock()

				roundTrips[nodeID] = append(roundTrips[nodeID], roundTrip)
				if len(roundTrips[nodeID]) > maxRoundTrips {
					roundTrips[nodeID] = roundTrips[nodeID][1:]
				}
			}()
		}
	}
}

// GetNetworkLatency returns the median of the last round trips to a node, 0
// while too few are known, or a negative value when most connects fail.
func GetNetworkLatency(nodeID string) time.Duration {
	roundTripsMutex.Lock()
	defer roundTripsMutex.Unlock()

	if len(roundTrips[nodeID]) < minRoundTrips {
		return 0
	}
	sortedRoundTrips := slices.Sorted(slices.Values(roundTrips[nodeID]))

	return sortedRoundTrips[len(sortedRoundTrips)/2]
}

// WaitForNetworkLatency measures the nodes and waits until the latency of each
// is known. A node that cannot be measured is not waited for.
func WaitForNetworkLatency(ctx context.Context, nodes map[string]NodeInfo) {
	MeasureNetworkLatency(ctx, nodes)

	startTime := time.Now()
	for ctx.Err() == nil && time.Since(startTime) < latencyWaitTimeout {
		isKnown := true
		for nodeID, node := range nodes {
			if isLatencyMeasured(node) && GetNetworkLatency(nodeID) == 0 {
				isKnown = false
			}
		}
		if isKnown {
			return
		}
		time.Sleep(latencyPollInterval)
	}
}
