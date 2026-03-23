// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package mdraid

import (
	"errors"
	"fmt"
)

var ErrInvalidRAIDParameters = errors.New("invalid RAID parameters")

// DetermineRAIDLevel returns the mdadm RAID level, the optional layout string,
// and the total number of raid-devices based on the volume's numberOfCopies
// and drivesPerCopy.
//
// Mapping:
//
//	numberOfCopies=1,  drivesPerCopy=1  → RAID1 (single-device, degraded: 1 real + 1 missing)
//	numberOfCopies≥2,  drivesPerCopy=1  → RAID1 (mirror)
//	numberOfCopies=1,  drivesPerCopy≥2  → RAID10 (striped mirror, degraded with 2 effective copies)
//	numberOfCopies≥2,  drivesPerCopy≥2  → RAID10 (striped mirror)
//
// When numberOfCopies=1 and drivesPerCopy≥2, RAID10 is used instead of RAID0
// so that volume relocation to another node can leverage native MD resync:
// new local partitions fill the "missing" mirror slots, data syncs from
// remote members, then remote partitions are removed.
//
//nolint:revive // function-result-limit: we need 4 results here
func DetermineRAIDLevel(numberOfCopies, drivesPerCopy int) (string, string, int, error) {
	if numberOfCopies <= 0 || drivesPerCopy <= 0 {
		return "", "", 0, fmt.Errorf("%w: numberOfCopies=%d, drivesPerCopy=%d", ErrInvalidRAIDParameters, numberOfCopies, drivesPerCopy)
	}

	//nolint:mnd // Use at least 2 copies so the array can resync data when a volume relocates to another node.
	effectiveCopies := max(numberOfCopies, 2)

	if drivesPerCopy == 1 {
		return "1", "", effectiveCopies, nil
	}

	return "10", fmt.Sprintf("n%d", effectiveCopies), effectiveCopies * drivesPerCopy, nil
}
