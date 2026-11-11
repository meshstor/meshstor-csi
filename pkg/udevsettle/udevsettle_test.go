// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

//nolint:paralleltest // every test points the package-level socket and queue paths at its own directory
package udevsettle //nolint:testpackage // points the unexported paths at a fake udevd

import (
	"context"
	"encoding/binary"
	"math"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Wire facts of systemd-udevd's control protocol (src/udev/udev-ctrl.h), pinned
// here as literals so a wrong constant in the code under test fails the test.
const (
	wireSize        = 280 // char version[16]; unsigned magic; enum type; union { int; char[256]; }
	wireMagic       = 0xdead1dea
	wireEndMessages = 0
	wirePing        = 7
	invalidMessage  = math.MaxUint32
)

func useTempPaths(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	oldControlPath, oldQueuePath := controlPath, queuePath
	controlPath = filepath.Join(dir, "control")
	queuePath = filepath.Join(dir, "queue")
	t.Cleanup(func() { controlPath, queuePath = oldControlPath, oldQueuePath })
}

func listenControl(t *testing.T) net.Listener {
	t.Helper()
	var listenConfig net.ListenConfig
	listener, err := listenConfig.Listen(t.Context(), "unixpacket", controlPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })

	return listener
}

// fakeUdevd serves one control connection the way systemd-udevd 248 and later
// do: it keeps the connection open after each message and closes it on
// END_MESSAGES. The channel yields the message types read, with
// invalidMessage for a message of the wrong size or magic.
func fakeUdevd(t *testing.T) <-chan []uint32 {
	t.Helper()
	listener := listenControl(t)

	received := make(chan []uint32, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			close(received)

			return
		}
		defer func() { _ = conn.Close() }()

		var types []uint32
		message := make([]byte, wireSize+1)
		for {
			n, err := conn.Read(message)
			if err != nil {
				break
			}
			if n != wireSize || binary.NativeEndian.Uint32(message[16:]) != wireMagic {
				types = append(types, invalidMessage)

				continue
			}
			messageType := binary.NativeEndian.Uint32(message[20:])
			types = append(types, messageType)
			if messageType == wireEndMessages {
				break
			}
		}
		received <- types
	}()

	return received
}

func TestSettle_PingsUdevdAndReturnsOnEmptyQueue(t *testing.T) {
	useTempPaths(t)
	received := fakeUdevd(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	require.NoError(t, Settle(ctx))
	assert.Equal(t, []uint32{wirePing, wireEndMessages}, <-received)
}

func TestSettle_NoUdevdSocket(t *testing.T) {
	useTempPaths(t)

	require.NoError(t, Settle(t.Context()))
}

func TestSettle_StaleUdevdSocket(t *testing.T) {
	useTempPaths(t)
	listener, err := net.ListenUnix("unixpacket", &net.UnixAddr{Name: controlPath, Net: "unixpacket"})
	require.NoError(t, err)
	listener.SetUnlinkOnClose(false)
	require.NoError(t, listener.Close())

	require.NoError(t, Settle(t.Context()))
}

func TestSettle_WaitsForQueueToEmpty(t *testing.T) {
	useTempPaths(t)
	fakeUdevd(t)
	require.NoError(t, os.WriteFile(queuePath, nil, 0o600))
	const queueBusy = 200 * time.Millisecond
	go func() {
		time.Sleep(queueBusy)
		_ = os.Remove(queuePath)
	}()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	start := time.Now()
	require.NoError(t, Settle(ctx))
	assert.GreaterOrEqual(t, time.Since(start), queueBusy)
}

func TestSettle_QueueNeverEmpties(t *testing.T) {
	useTempPaths(t)
	fakeUdevd(t)
	require.NoError(t, os.WriteFile(queuePath, nil, 0o600))
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()

	require.ErrorIs(t, Settle(ctx), context.DeadlineExceeded)
}

// TestSettle_UdevdNeverReplies covers a udevd busy with another control
// client: it does not accept a second connection until the first one closes.
func TestSettle_UdevdNeverReplies(t *testing.T) {
	useTempPaths(t)
	listenControl(t)
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()

	start := time.Now()
	require.ErrorIs(t, Settle(ctx), context.DeadlineExceeded)
	assert.Less(t, time.Since(start), 2*time.Second)
}
