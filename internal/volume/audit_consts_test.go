// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume //nolint:testpackage // shared fixture constants for the mirror-column tests

// Mirror-column fixture UUIDs: 777777YY-.... — column 1 (A/B copies) and column 2
// (A/B copies). Used by replacement_anti_affinity_test.go to build members whose
// physical column volumeid.MirrorColumn can actually decode.
const (
	testColumn1AUUID = "77777701-a1a1-44a4-9b2a-07d927c803a7"
	testColumn1BUUID = "77777701-b1b1-44a4-9b2a-07d927c803a7"
	testColumn2AUUID = "77777702-a2a2-44a4-9b2a-07d927c803a7"
	testColumn2BUUID = "77777702-b2b2-44a4-9b2a-07d927c803a7"
)
