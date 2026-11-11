// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

// Package udevsettle waits until the host's systemd-udevd has handled every
// queued uevent, like `udevadm settle`. It speaks udevd's control-socket
// protocol itself because eudev's udevadm never gets a ping reply from
// systemd-udevd 248 and later, so it sleeps out its timeout and settles nothing.
package udevsettle

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"syscall"
	"time"
)

//nolint:gochecknoglobals // tests point them at a fake udevd
var (
	controlPath = "/run/udev/control"
	// queuePath exists while udevd has queued or running events.
	queuePath = "/run/udev/queue"
)

// Wire format of a control message (systemd src/udev/udev-ctrl.h):
// char version[16]; unsigned magic; enum type; union { int; char[256]; }.
// udevd does not check the version field.
const (
	ctrlMessageSize = 280
	ctrlMagic       = 0xdead1dea
	ctrlEndMessages = 0
	ctrlPing        = 7

	queuePollInterval = 10 * time.Millisecond
)

// Settle pings udevd, so every uevent it received before the call is queued,
// then waits for its queue to empty. It returns nil right away when no udevd
// listens on the control socket, and an error wrapping ctx's error when ctx
// ends first.
func Settle(ctx context.Context) error {
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "unixpacket", controlPath)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("connect to udevd: %w", err)
	}
	defer func() { _ = conn.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Now()) })
	defer stop()

	// udevd handles PING, keeps the connection open for more messages and
	// closes it on END_MESSAGES: the close is the reply.
	for _, messageType := range []uint32{ctrlPing, ctrlEndMessages} {
		message := make([]byte, ctrlMessageSize)
		binary.NativeEndian.PutUint32(message[16:], ctrlMagic)
		binary.NativeEndian.PutUint32(message[20:], messageType)
		_, err = conn.Write(message)
		if ctx.Err() != nil {
			return fmt.Errorf("ping udevd: %w", ctx.Err())
		}
		if err != nil {
			return fmt.Errorf("ping udevd: %w", err)
		}
	}
	n, err := conn.Read(make([]byte, ctrlMessageSize))
	if ctx.Err() != nil {
		return fmt.Errorf("wait for udevd reply: %w", ctx.Err())
	}
	if !errors.Is(err, io.EOF) {
		return fmt.Errorf("wait for udevd reply: got %d bytes: %w", n, err)
	}

	ticker := time.NewTicker(queuePollInterval)
	defer ticker.Stop()
	for {
		_, err = os.Stat(queuePath)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("check udev queue: %w", err)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("udev queue not empty: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}
