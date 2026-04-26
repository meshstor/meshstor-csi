// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package mdraid

import (
	"errors"
	"fmt"
)

var ErrInvalidRAIDParameters = errors.New("invalid RAID parameters")

// DetermineRAIDLevel returns the mdadm RAID level, the optional layout string,
// and the total number of raid-devices based on the volume's replicaCount
// and stripeWidth.
//
// Mapping:
//
//	replicaCount=1,  stripeWidth=1  → RAID1 (single-device, degraded: 1 real + 1 missing)
//	replicaCount≥2,  stripeWidth=1  → RAID1 (mirror)
//	replicaCount=1,  stripeWidth≥2  → RAID10 (striped mirror, degraded with 2 effective replicas)
//	replicaCount≥2,  stripeWidth≥2  → RAID10 (striped mirror)
//
// When replicaCount=1 and stripeWidth≥2, RAID10 is used instead of RAID0
// so that volume relocation to another node can leverage native MD resync:
// new local partitions fill the "missing" mirror slots, data syncs from
// remote members, then remote partitions are removed.
//
//nolint:revive // function-result-limit: we need 4 results here
func DetermineRAIDLevel(replicaCount, stripeWidth int) (string, string, int, error) {
	if replicaCount <= 0 || stripeWidth <= 0 {
		return "", "", 0, fmt.Errorf("%w: replicaCount=%d, stripeWidth=%d", ErrInvalidRAIDParameters, replicaCount, stripeWidth)
	}

	//nolint:mnd // Use at least 2 replicas so the array can resync data when a volume relocates to another node.
	effectiveReplicaCount := max(replicaCount, 2)

	if stripeWidth == 1 {
		return "1", "", effectiveReplicaCount, nil
	}

	return "10", fmt.Sprintf("n%d", effectiveReplicaCount), effectiveReplicaCount * stripeWidth, nil
}
