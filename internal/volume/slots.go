// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume

import (
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

// slotsNeedingExpansion returns the per-node column indices YY in
// [1, stripeWidth] for which no partition in `present` both decodes to that YY
// and reaches targetSize. "Satisfied" is purely on-disk partition size: the
// provider has no MD array, and on the owner the partition may not have joined
// it yet. A partition whose UUID does not decode to a valid YY
// (PartitionUUIDSeq returns ok=false) contributes to no slot — fail-closed.
func slotsNeedingExpansion(present []blkid.DeviceInfo, targetSize uint64, stripeWidth int) []int {
	atTarget := make(map[int]bool, len(present))
	for _, p := range present {
		yy, ok := volumeid.PartitionUUIDSeq(p.PartitionUUID)
		if ok && p.Size >= targetSize {
			atTarget[yy] = true
		}
	}

	var need []int
	for yy := 1; yy <= stripeWidth; yy++ {
		if !atTarget[yy] {
			need = append(need, yy)
		}
	}

	return need
}
