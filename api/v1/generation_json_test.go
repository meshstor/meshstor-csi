// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package v1_test

import (
	"encoding/json"
	"strings"
	"testing"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
)

// The pointer type is load-bearing: nil must OMIT the field
// (SSA non-owner no-op) while ptr(0) must EMIT an explicit zero.
func TestGenerationJSONThreeWayDistinction(t *testing.T) {
	t.Parallel()

	nilEntry := meshstorv1.MeshStorVolumePartition{NodeID: "n1", NVMEoFNamespaceID: 1}
	raw, err := json.Marshal(nilEntry)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(raw), "generation") {
		t.Fatalf("nil Generation must be omitted, got: %s", raw)
	}

	zero := int64(0)
	zeroEntry := meshstorv1.MeshStorVolumePartition{NodeID: "n1", NVMEoFNamespaceID: 1, Generation: &zero}
	raw, err = json.Marshal(zeroEntry)
	if err != nil {
		t.Fatalf("marshal zero: %v", err)
	}
	if !strings.Contains(string(raw), `"generation":0`) {
		t.Fatalf("ptr(0) must emit explicit zero, got: %s", raw)
	}
}
