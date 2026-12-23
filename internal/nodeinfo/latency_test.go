// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package nodeinfo //nolint:testpackage // tests unexported helpers

import (
	"context"
	"errors"
	"io"
	"net"
	"slices"
	"strconv"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/require"
)

var errNoAnswer = errors.New("no answer")

// A connection closed before the NVMe-oF target accepts it makes the target log
// an error, so the listener must see the close only after the hold.
func TestMeasureRoundTripHoldsAnAcceptedConnection(t *testing.T) {
	t.Parallel()

	listener, err := net.Listen("tcp", "127.0.0.1:0") //nolint:noctx // a local listener
	require.NoError(t, err)
	defer func() { _ = listener.Close() }()

	closedAt := make(chan time.Time, 1)
	go func() {
		defer close(closedAt)
		connection, acceptErr := listener.Accept()
		if acceptErr != nil {
			return
		}
		defer func() { _ = connection.Close() }()
		_, _ = io.Copy(io.Discard, connection)
		closedAt <- time.Now()
	}()

	startTime := time.Now()
	roundTrip, err := measureRoundTrip(context.Background(), listener.Addr().String())
	require.NoError(t, err)
	require.Positive(t, roundTrip)
	require.Less(t, roundTrip, roundTripTimeout)
	require.GreaterOrEqual(t, (<-closedAt).Sub(startTime), roundTripHold)
}

// A node that has exported nothing since its boot refuses the connect.
func TestMeasureRoundTripCountsARefusal(t *testing.T) {
	t.Parallel()

	listener, err := net.Listen("tcp", "127.0.0.1:0") //nolint:noctx // a local listener
	require.NoError(t, err)
	address := listener.Addr().String()
	require.NoError(t, listener.Close())

	roundTrip, err := measureRoundTrip(context.Background(), address)
	require.NoError(t, err)
	require.Positive(t, roundTrip)
}

// The kernel repeats an unanswered connect after 1 s. A listener with backlog 0
// and one waiting connection answers no further connect.
func TestMeasureRoundTripFailsBeforeTheKernelRetries(t *testing.T) {
	t.Parallel()

	socket, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM|syscall.SOCK_CLOEXEC, 0)
	require.NoError(t, err)
	defer func() { _ = syscall.Close(socket) }()
	require.NoError(t, syscall.Bind(socket, &syscall.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}}))
	require.NoError(t, syscall.Listen(socket, 0))
	name, err := syscall.Getsockname(socket)
	require.NoError(t, err)
	socketAddress, ok := name.(*syscall.SockaddrInet4)
	require.True(t, ok)
	address := net.JoinHostPort("127.0.0.1", strconv.Itoa(socketAddress.Port))
	waiting, err := net.Dial("tcp", address) //nolint:noctx // a local connection
	require.NoError(t, err)
	defer func() { _ = waiting.Close() }()

	startTime := time.Now()
	_, err = measureRoundTrip(context.Background(), address)
	require.Error(t, err)
	require.Less(t, time.Since(startTime), time.Second)
}

func forgetRoundTrips() {
	roundTripsMutex.Lock()
	defer roundTripsMutex.Unlock()
	clear(roundTrips)
}

//nolint:paralleltest // patches a package function
func TestMeasureNetworkLatencyPicksNodes(t *testing.T) {
	t.Cleanup(forgetRoundTrips)
	var mutex sync.Mutex
	var addresses []string
	patches := gomonkey.ApplyFunc(measureRoundTrip, func(_ context.Context, address string) (time.Duration, error) {
		mutex.Lock()
		defer mutex.Unlock()
		addresses = append(addresses, address)

		return time.Millisecond, nil
	})
	defer patches.Reset()

	nodes := map[string]NodeInfo{
		"node-a": {TCPAddresses: "192.0.2.1", IsLocal: true, Ready: true, IsTCPReachable: true},
		"node-b": {TCPAddresses: "192.0.2.2", Ready: true, IsTCPReachable: true},
		"node-c": {TCPAddresses: "2001:db8::3", Ready: true, IsTCPReachable: true},
		"node-d": {TCPAddresses: "192.0.2.4", IsTCPReachable: true},
		"node-e": {TCPAddresses: "192.0.2.5", RDMAAddresses: "198.51.100.5", Ready: true, IsTCPReachable: true, IsRDMAReachable: true},
		"node-f": {TCPAddresses: "192.0.2.6", RDMAAddresses: "198.51.100.6", Ready: true},
		"node-g": {TCPAddresses: "192.0.2.7", RDMAAddresses: "198.51.100.7", Ready: true, IsRDMAReachable: true},
		"node-h": {TCPAddresses: "192.0.2.8", RDMAAddresses: "198.51.100.8", Ready: true, IsTCPReachable: true},
		"node-i": {RDMAAddresses: "198.51.100.9", IsRDMAReachable: true},
	}
	synctest.Test(t, func(t *testing.T) {
		MeasureNetworkLatency(context.Background(), nodes)
		time.Sleep(10 * time.Second)
		synctest.Wait()
		slices.Sort(addresses)
		require.Equal(t, []string{"192.0.2.2:4420", "192.0.2.8:4420", "198.51.100.5:4421", "198.51.100.7:4421", "[2001:db8::3]:4420"}, slices.Compact(addresses))
	})
}

// Connects that start together delay each other on a node with few CPUs. The
// first pass makes the five connects a latency needs, 1 s apart, a later pass one.
//
//nolint:paralleltest // patches a package function
func TestMeasureNetworkLatencySpacesTheConnects(t *testing.T) {
	t.Cleanup(forgetRoundTrips)
	synctest.Test(t, func(t *testing.T) {
		startTime := time.Now()
		var mutex sync.Mutex
		var delays []time.Duration
		patches := gomonkey.ApplyFunc(measureRoundTrip, func(context.Context, string) (time.Duration, error) {
			mutex.Lock()
			defer mutex.Unlock()
			delays = append(delays, time.Since(startTime))

			return time.Millisecond, nil
		})
		defer patches.Reset()

		nodes := map[string]NodeInfo{
			"node-b": {Ready: true, IsTCPReachable: true},
			"node-c": {Ready: true, IsTCPReachable: true},
			"node-d": {IsTCPReachable: true},
			"node-e": {Ready: true, IsTCPReachable: true},
		}
		MeasureNetworkLatency(context.Background(), nodes)
		time.Sleep(10 * time.Second)
		synctest.Wait()
		firstPass := make([]time.Duration, 0, 15)
		for i := range 5 {
			second := time.Duration(i) * time.Second
			firstPass = append(firstPass, second, second+5*time.Millisecond, second+10*time.Millisecond)
		}
		require.Equal(t, firstPass, delays)

		delays, startTime = nil, time.Now()
		MeasureNetworkLatency(context.Background(), nodes)
		time.Sleep(10 * time.Second)
		synctest.Wait()
		require.Equal(t, []time.Duration{0, 5 * time.Millisecond, 10 * time.Millisecond}, delays)
	})
}

// The reconcile pass cancels its context at its end, while probes still hold
// their connections, and it must not wait for them.
//
//nolint:paralleltest // patches a package function
func TestMeasureNetworkLatencyOutlivesThePass(t *testing.T) {
	t.Cleanup(forgetRoundTrips)
	patches := gomonkey.ApplyFunc(measureRoundTrip, func(ctx context.Context, _ string) (time.Duration, error) {
		time.Sleep(roundTripHold)

		return time.Millisecond, ctx.Err()
	})
	defer patches.Reset()

	nodes := map[string]NodeInfo{"node-b": {Ready: true, IsTCPReachable: true}}
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		startTime := time.Now()
		MeasureNetworkLatency(ctx, nodes)
		require.Zero(t, time.Since(startTime))
		cancel()
		time.Sleep(10 * time.Second)
		synctest.Wait()
		require.Equal(t, time.Millisecond, GetNetworkLatency("node-b"))
	})
}

//nolint:paralleltest // patches a package function
func TestNetworkLatencyWindow(t *testing.T) {
	t.Cleanup(forgetRoundTrips)
	var roundTrip time.Duration
	var roundTripErr error
	patches := gomonkey.ApplyFunc(measureRoundTrip, func(context.Context, string) (time.Duration, error) {
		return roundTrip, roundTripErr
	})
	defer patches.Reset()

	nodes := map[string]NodeInfo{"node-b": {Ready: true, IsTCPReachable: true}}
	synctest.Test(t, func(t *testing.T) {
		measure := func(value time.Duration, err error) {
			roundTrip, roundTripErr = value, err
			MeasureNetworkLatency(context.Background(), nodes)
			synctest.Wait()
		}

		roundTrips["node-b"] = []time.Duration{} // the connects of the first pass are not under test here
		measure(6*time.Millisecond, nil)
		measure(100*time.Microsecond, nil)
		measure(200*time.Microsecond, nil)
		measure(300*time.Microsecond, nil)
		require.Zero(t, GetNetworkLatency("node-b"), "too few values")

		measure(400*time.Microsecond, nil)
		require.Equal(t, 300*time.Microsecond, GetNetworkLatency("node-b"), "the median, whatever the slowest connect took")

		for range 40 {
			measure(2*time.Millisecond, nil)
		}
		require.Equal(t, 2*time.Millisecond, GetNetworkLatency("node-b"))
		require.Len(t, roundTrips["node-b"], 30)

		for range 15 {
			measure(0, errNoAnswer)
		}
		require.Equal(t, 2*time.Millisecond, GetNetworkLatency("node-b"), "half of the connects fail")

		measure(0, errNoAnswer)
		require.Equal(t, time.Duration(-1), GetNetworkLatency("node-b"), "most connects fail")
		require.Len(t, roundTrips["node-b"], 30)

		measure(2*time.Millisecond, nil)
		require.Equal(t, time.Duration(-1), GetNetworkLatency("node-b"), "the oldest success left the window")

		for range 15 {
			measure(2*time.Millisecond, nil)
		}
		require.Equal(t, 2*time.Millisecond, GetNetworkLatency("node-b"), "the node answers again")

		MeasureNetworkLatency(context.Background(), map[string]NodeInfo{"node-b": {IsTCPReachable: true}})
		require.Zero(t, GetNetworkLatency("node-b"), "a node that is no longer measured is forgotten")

		measure(0, errNoAnswer)
		time.Sleep(3 * time.Second)
		synctest.Wait()
		require.Zero(t, GetNetworkLatency("node-b"), "too few failures")

		time.Sleep(time.Second)
		synctest.Wait()
		require.Equal(t, time.Duration(-1), GetNetworkLatency("node-b"), "a node that never answers is known to fail after five connects")
	})
}

//nolint:paralleltest // patches a package function
func TestWaitForNetworkLatency(t *testing.T) {
	reachable := NodeInfo{Ready: true, IsTCPReachable: true}
	tests := []struct {
		name        string
		nodes       map[string]NodeInfo
		connectTime time.Duration
		connectErr  error
		wantLatency time.Duration // of node-b
		wantWait    time.Duration // at least
	}{
		{name: "waits for the first connects", nodes: map[string]NodeInfo{"node-b": reachable}, connectTime: time.Millisecond, wantLatency: time.Millisecond, wantWait: 4 * time.Second},
		{name: "a node whose connects fail ends the wait", nodes: map[string]NodeInfo{"node-b": reachable}, connectErr: errNoAnswer, wantLatency: -1, wantWait: 4 * time.Second},
		{name: "gives up on connects that do not end", nodes: map[string]NodeInfo{"node-b": reachable}, connectTime: time.Hour, wantWait: 10 * time.Second},
		{name: "no node to measure", nodes: map[string]NodeInfo{"node-a": {Ready: true, IsLocal: true, IsTCPReachable: true}, "node-b": {IsTCPReachable: true}}},
		{name: "no nodes read"},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Cleanup(forgetRoundTrips)
			synctest.Test(t, func(t *testing.T) {
				patches := gomonkey.ApplyFunc(measureRoundTrip, func(context.Context, string) (time.Duration, error) {
					time.Sleep(testCase.connectTime)

					return testCase.connectTime, testCase.connectErr
				})
				defer patches.Reset()

				startTime := time.Now()
				WaitForNetworkLatency(context.Background(), testCase.nodes)
				waited := time.Since(startTime)
				require.GreaterOrEqual(t, waited, testCase.wantWait)
				require.LessOrEqual(t, waited, testCase.wantWait+500*time.Millisecond)
				require.Equal(t, testCase.wantLatency, GetNetworkLatency("node-b"))
				time.Sleep(2 * time.Hour) // lets the last connects end
			})
		})
	}
}

//nolint:paralleltest // patches a package function
func TestWaitForNetworkLatencyEndsWithItsContext(t *testing.T) {
	t.Cleanup(forgetRoundTrips)
	synctest.Test(t, func(t *testing.T) {
		patches := gomonkey.ApplyFunc(measureRoundTrip, func(context.Context, string) (time.Duration, error) { return time.Millisecond, nil })
		defer patches.Reset()

		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		startTime := time.Now()
		WaitForNetworkLatency(ctx, map[string]NodeInfo{"node-b": {Ready: true, IsTCPReachable: true}})
		require.Less(t, time.Since(startTime), 2*time.Second)
		time.Sleep(10 * time.Second)
		synctest.Wait()
	})
}
