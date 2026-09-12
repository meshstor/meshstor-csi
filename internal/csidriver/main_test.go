// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package csidriver_test

import (
	"testing"

	"github.com/meshstor/meshstor-csi/test/testenv"
)

// TestMain stops the envtest control plane this binary shares. testenv.Start
// boots it lazily on first use and nothing else owns its lifetime, so without
// this the apiserver and etcd children outlive the test run.
func TestMain(m *testing.M) {
	testenv.Main(m)
}
