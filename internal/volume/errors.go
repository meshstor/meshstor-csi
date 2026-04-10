// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume

import "errors"

var (
	ErrMDDeviceNotFound         = errors.New("no healthy MD device found")
	ErrInvalidNode              = errors.New("local node is not found")
	ErrGetMDUUIDFailed          = errors.New("failed to get MD UUID")
	ErrVolumeCRNotFound         = errors.New("volume CR not found")
	ErrNoPartitionsFound        = errors.New("no partitions found")
	ErrGetMDEventsCounterFailed = errors.New("failed to get partition MD events counter")
	ErrMDDeviceMounted          = errors.New("broken MD device is still mounted")
	ErrForceUnmountNotSupported = errors.New("force unmount is not supported")
	ErrUnmountMDDeviceFailed    = errors.New("failed to unmount MD device")
	ErrNotEnoughReplacements    = errors.New("not enough replacement partitions for undersized members")
)
