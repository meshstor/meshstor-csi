// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume

import "errors"

var (
	ErrMDDeviceNotFound          = errors.New("no healthy MD device found")
	ErrInvalidNode               = errors.New("local node is not found")
	ErrGetMDUUIDFailed           = errors.New("failed to get MD UUID")
	ErrVolumeCRNotFound          = errors.New("volume CR not found")
	ErrNoPartitionsFound         = errors.New("no partitions found")
	ErrExamineMDSuperblockFailed = errors.New("failed to examine partition MD superblock")
	ErrForceUnmountNotSupported  = errors.New("force unmount is not supported")
	ErrUnmountMDDeviceFailed     = errors.New("failed to unmount MD device")
	ErrGeometryUnreadable        = errors.New("array geometry unreadable: no slot maps to a column")
	ErrMemberUnplaceable         = errors.New("array member cannot be placed on a node")
	ErrDemotionFailed            = errors.New("lowering the failed partitions' ranks failed; the md array is kept running")
	ErrExpansionSpareCreating    = errors.New("expansion spare is still being zeroed")
	ErrMDMembersNotReady         = errors.New("not every MD member is present, in sync and at the new size")
	ErrMDDeviceNotGrown          = errors.New("MD device did not reach the new size")
	ErrBadBlockLog               = errors.New("partition carries a bad-block log")
	ErrPartitionStillExported    = errors.New("partition is still exported over NVMe-oF")
	ErrStaleMDDeviceServesPod    = errors.New("another node has used it since, and a pod on this node (it can be this one) still holds the outdated data")
	ErrMDDeviceServesPod         = errors.New("another pod on this node still uses the md array")
)
