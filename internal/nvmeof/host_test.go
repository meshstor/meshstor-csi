// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package nvmeof_test

import (
	"context"
	"errors"
	"os/exec"
	"reflect"
	"slices"
	"testing"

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
