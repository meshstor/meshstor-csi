// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package nvmeof_test

import (
	"context"
	"errors"
	"os/exec"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meshstor/meshstor-csi/internal/nvmeof"
)

// errConnectExit stands in for nvme-cli exiting non-zero.
var errConnectExit = errors.New("exit status 1")

const (
	connectSubsystemNQN = "nqn.2025-12.io.meshstor:tcp:node-remote:node-local"
	connectHostNQN      = "nqn.2025-12.io.meshstor:node-local"
	connectAddress      = "10.0.0.2"
)

// patchConnectCommand replaces the nvme-cli run with a stub answering output
// and runErr; the returned slice receives the command line the stub was given.
func patchConnectCommand(t *testing.T, output string, runErr error) *[]string {
	t.Helper()
	arguments := &[]string{}
	patches := gomonkey.ApplyMethod(reflect.TypeFor[*exec.Cmd](), "CombinedOutput", func(cmd *exec.Cmd) ([]byte, error) {
		*arguments = slices.Clone(cmd.Args)

		return []byte(output), runErr
	})
	t.Cleanup(patches.Reset)

	return arguments
}

// Both secrets reach nvme-cli right after the target NQN, and the failover
// flags the rest of the driver relies on stay byte-identical. The exact
// command line also pins that no -v is passed: verbose libnvme prints both
// secrets.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestConnect_PassesBothSecretsOnArgv(t *testing.T) {
	keys := validKeys(t)
	arguments := patchConnectCommand(t, "", nil)

	err := nvmeof.Connect(context.Background(), "tcp", connectSubsystemNQN, connectHostNQN, connectAddress, nvmeof.TCPPort, keys)
	require.NoError(t, err)

	want := []string{
		"nvme", "connect",
		"--trsvcid", nvmeof.TCPPort,
		"--hostnqn", connectHostNQN,
		"--hostid", "b61ac6eb-52d1-55d2-bf5c-364c54347af6",
		"--traddr", connectAddress,
		"--transport", "tcp",
		"--nqn", connectSubsystemNQN,
		"--dhchap-secret", keys.HostKey,
		"--dhchap-ctrl-secret", keys.ControllerKey,
		"--nr-io-queues=16",
		"--keep-alive-tmo=1",
		"--fast_io_fail_tmo=1",
		"--ctrl-loss-tmo=3",
		"--reconnect-delay=1",
	}
	assert.Equal(t, want, *arguments)
}

// The kernel keeps one host ID per host NQN and refuses a connect that pairs
// either with another: a node whose host ID changed between connects keeps
// only its first remote node, and two host NQNs on one host ID shut one out.
// Each host NQN therefore gets one fixed host ID on every connect, and the
// literals pin the derivation, since a node keeps its old controllers across
// a driver update.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestConnect_PassesHostIDDerivedFromHostNQN(t *testing.T) {
	keys := validKeys(t)
	arguments := patchConnectCommand(t, "", nil)

	cases := []struct {
		hostNQN    string
		wantHostID string
	}{
		{hostNQN: connectHostNQN, wantHostID: "b61ac6eb-52d1-55d2-bf5c-364c54347af6"},
		{hostNQN: "nqn.2025-12.io.meshstor:node-other", wantHostID: "85cdb370-b567-5bf3-91cf-158bd311db68"},
	}
	for _, testCase := range cases {
		for range 2 {
			err := nvmeof.Connect(context.Background(), "tcp", connectSubsystemNQN, testCase.hostNQN, connectAddress, nvmeof.TCPPort, keys)
			require.NoError(t, err)

			flagIndex := slices.Index(*arguments, "--hostid")
			require.NotEqual(t, -1, flagIndex, "connect for %s passes no --hostid", testCase.hostNQN)
			require.Less(t, flagIndex+1, len(*arguments))
			assert.Equal(t, testCase.wantHostID, (*arguments)[flagIndex+1], "host ID for %s", testCase.hostNQN)
		}
	}
}

// libnvme prints the full kernel option string, both secrets included, when
// a connect fails; none of it may reach the returned error.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestConnect_RedactsSecretsFromError(t *testing.T) {
	keys := validKeys(t)
	output := "Failed to parse ctrl info for \"nqn=x,dhchap_secret=" + keys.HostKey + ",dhchap_ctrl_secret=" + keys.ControllerKey + "\"\n"
	patchConnectCommand(t, output, errConnectExit)

	err := nvmeof.Connect(context.Background(), "tcp", connectSubsystemNQN, connectHostNQN, connectAddress, nvmeof.TCPPort, keys)
	require.ErrorIs(t, err, errConnectExit)

	assert.NotContains(t, err.Error(), authenticationKeyBody(keys.HostKey))
	assert.NotContains(t, err.Error(), authenticationKeyBody(keys.ControllerKey))
	assert.Contains(t, err.Error(), "dhchap_secret=<redacted>")
	assert.Contains(t, err.Error(), "dhchap_ctrl_secret=<redacted>")
}

// A connect without keys would be refused by every target anyway; refusing it
// before nvme-cli runs keeps the cause readable.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestConnect_RejectsZeroKeys(t *testing.T) {
	patches := gomonkey.ApplyMethod(reflect.TypeFor[*exec.Cmd](), "CombinedOutput", func(cmd *exec.Cmd) ([]byte, error) {
		t.Fatalf("nvme-cli ran without keys: %v", cmd.Args)

		return nil, nil
	})
	t.Cleanup(patches.Reset)

	err := nvmeof.Connect(context.Background(), "tcp", connectSubsystemNQN, connectHostNQN, connectAddress, nvmeof.TCPPort, nvmeof.AuthenticationKeys{})
	require.ErrorIs(t, err, nvmeof.ErrAuthenticationKeysRequired)
}

// errAlreadyConnected is nvme-cli's answer for a node that is connected.
var errAlreadyConnected = errors.New("already connected")

// connectOutcome is a call's result with the time it took.
type connectOutcome struct {
	err  error
	took time.Duration
}

// startConnects runs count calls of Connect for one target in the background.
func startConnects(ctx context.Context, count int, subsystemNQN string, keys nvmeof.AuthenticationKeys) <-chan connectOutcome {
	outcomes := make(chan connectOutcome, count)
	for range count {
		go func() {
			startTime := time.Now()
			err := nvmeof.Connect(ctx, "tcp", subsystemNQN, connectHostNQN, connectAddress, nvmeof.TCPPort, keys)
			outcomes <- connectOutcome{err: err, took: time.Since(startTime)}
		}()
	}

	return outcomes
}

// patchConnectRuns replaces nvme-cli with a stub whose runs take duration, or
// until their context ends. The first run answers firstErr, later ones laterErr.
// The returned counter counts the runs.
func patchConnectRuns(t *testing.T, duration time.Duration, firstErr, laterErr error) *atomic.Int32 {
	t.Helper()
	runs := &atomic.Int32{}
	mutex := sync.Mutex{}
	contexts := make(map[*exec.Cmd]context.Context)
	patches := gomonkey.ApplyFunc(exec.CommandContext, func(ctx context.Context, name string, arguments ...string) *exec.Cmd {
		cmd := &exec.Cmd{Path: name, Args: arguments}
		mutex.Lock()
		defer mutex.Unlock()
		contexts[cmd] = ctx //nolint:fatcontext // one context per command, none nests

		return cmd
	})
	t.Cleanup(patches.Reset)
	patches.ApplyMethod(reflect.TypeFor[*exec.Cmd](), "CombinedOutput", func(cmd *exec.Cmd) ([]byte, error) {
		runErr := firstErr
		if runs.Add(1) > 1 {
			runErr = laterErr
		}
		mutex.Lock()
		ctx := contexts[cmd]
		mutex.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(duration):
			return nil, runErr
		}
	})

	return runs
}

// Eight volumes that start together need a node that does not answer: they all
// wait for one connect, and a call after it has ended tries again.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestConnect_SharesAFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		keys := validKeys(t)
		runs := patchConnectRuns(t, 3*time.Second, errConnectExit, errConnectExit)

		outcomes := startConnects(t.Context(), 8, connectSubsystemNQN, keys)
		for range 8 {
			outcome := <-outcomes
			require.ErrorIs(t, outcome.err, errConnectExit)
			assert.Equal(t, 3*time.Second, outcome.took)
		}
		assert.EqualValues(t, 1, runs.Load())

		<-startConnects(t.Context(), 1, connectSubsystemNQN, keys)
		assert.EqualValues(t, 2, runs.Load())
	})
}

// After another caller's success a caller still hears "already connected". Its
// rescan then gives the kernel time to list the partitions before the scan.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestConnect_DoesNotShareASuccess(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		keys := validKeys(t)
		patchConnectRuns(t, time.Second, nil, errAlreadyConnected)

		outcomes := startConnects(t.Context(), 8, connectSubsystemNQN, keys)
		successes := 0
		for range 8 {
			outcome := <-outcomes
			if outcome.err == nil {
				successes++

				continue
			}
			require.ErrorIs(t, outcome.err, errAlreadyConnected)
		}
		assert.Equal(t, 1, successes)
	})
}

//nolint:paralleltest // gomonkey patches process-global state
func TestConnect_RunsAConnectPerNode(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		keys := validKeys(t)
		runs := patchConnectRuns(t, 3*time.Second, errConnectExit, errConnectExit)

		first := startConnects(t.Context(), 1, connectSubsystemNQN, keys)
		second := startConnects(t.Context(), 1, "nqn.2025-12.io.meshstor:tcp:node-other:node-local", keys)
		require.ErrorIs(t, (<-first).err, errConnectExit)
		require.ErrorIs(t, (<-second).err, errConnectExit)
		assert.EqualValues(t, 2, runs.Load())
	})
}

// A caller whose time is up leaves at once and does not take the connect away
// from the callers that still wait for it.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestConnect_OutlivesTheCallerThatStartedIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		keys := validKeys(t)
		runs := patchConnectRuns(t, 3*time.Second, errConnectExit, errConnectExit)
		shortCtx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()

		impatient := startConnects(shortCtx, 1, connectSubsystemNQN, keys)
		synctest.Wait()
		patient := startConnects(t.Context(), 1, connectSubsystemNQN, keys)

		outcome := <-impatient
		require.ErrorIs(t, outcome.err, context.DeadlineExceeded)
		assert.Equal(t, time.Second, outcome.took)
		outcome = <-patient
		require.ErrorIs(t, outcome.err, errConnectExit)
		assert.Equal(t, 3*time.Second, outcome.took)
		assert.EqualValues(t, 1, runs.Load())
	})
}

// A repair pass goes on through its list of nodes after its time is up. A connect
// started then would run for nobody and hold up the ones that callers wait for.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestConnect_StartsNothingForACallerWhoseTimeIsUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		keys := validKeys(t)
		runs := patchConnectRuns(t, 3*time.Second, errConnectExit, errConnectExit)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		outcome := <-startConnects(ctx, 1, connectSubsystemNQN, keys)
		require.ErrorIs(t, outcome.err, context.Canceled)
		synctest.Wait()
		assert.EqualValues(t, 0, runs.Load())
	})
}

// A connect that hangs ends after a limit of its own, whatever time its callers have.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestConnect_LimitsAHangingConnect(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		keys := validKeys(t)
		patchConnectRuns(t, time.Hour, errConnectExit, errConnectExit)

		outcome := <-startConnects(t.Context(), 1, connectSubsystemNQN, keys)
		require.ErrorIs(t, outcome.err, context.DeadlineExceeded)
		assert.Equal(t, 30*time.Second, outcome.took)
	})
}
