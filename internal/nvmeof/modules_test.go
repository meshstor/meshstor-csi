// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package nvmeof_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/agiledragon/gomonkey/v2"

	"github.com/meshstor/meshstor-csi/internal/network"
	"github.com/meshstor/meshstor-csi/internal/nvmeof"
)

// setSysModulePath points nvmeof.SysModulePath at a temp dir containing a
// subdirectory for each "loaded" module name, mimicking /sys/module.
func setSysModulePath(t *testing.T, loaded ...string) {
	t.Helper()
	dir := t.TempDir()
	for _, name := range loaded {
		err := os.Mkdir(filepath.Join(dir, name), 0o750)
		if err != nil {
			t.Fatalf("mkdir %s: %v", name, err)
		}
	}
	original := nvmeof.SysModulePath
	nvmeof.SysModulePath = dir
	t.Cleanup(func() { nvmeof.SysModulePath = original })
}

// patchRDMALinks makes network.GetRDMAInterfaces report the given links,
// standing in for "an RDMA card is present" when the slice is non-empty.
func patchRDMALinks(t *testing.T, links ...string) {
	t.Helper()
	patches := gomonkey.ApplyFunc(network.GetRDMAInterfaces,
		func(context.Context) ([]string, error) { return links, nil })
	t.Cleanup(func() { patches.Reset() })
}

//nolint:paralleltest // mutates SysModulePath global and patches functions
func TestEnsureRequiredModulesLoaded_TCPPresentNoRDMA(t *testing.T) {
	patchRDMALinks(t)
	setSysModulePath(t, "nvmet_tcp", "nvme_tcp")

	err := nvmeof.EnsureRequiredModulesLoaded(context.Background())
	if err != nil {
		t.Fatalf("expected nil with tcp modules present and no RDMA, got %v", err)
	}
}

//nolint:paralleltest // mutates SysModulePath global and patches functions
func TestEnsureRequiredModulesLoaded_MissingTCPModule(t *testing.T) {
	patchRDMALinks(t)
	setSysModulePath(t, "nvme_tcp") // nvmet_tcp absent

	err := nvmeof.EnsureRequiredModulesLoaded(context.Background())
	if err == nil {
		t.Fatal("expected error naming the missing nvmet_tcp module, got nil")
	}
	if !strings.Contains(err.Error(), "nvmet_tcp") {
		t.Fatalf("error should name nvmet_tcp, got: %v", err)
	}
	if strings.Contains(err.Error(), "nvme_tcp,") || strings.Contains(err.Error(), "nvmet_rdma") {
		t.Fatalf("error should list only the missing module, got: %v", err)
	}
}

//nolint:paralleltest // mutates SysModulePath global and patches functions
func TestEnsureRequiredModulesLoaded_RDMARequiredWhenLinkPresent(t *testing.T) {
	patchRDMALinks(t, "mlx5_0")                  // RDMA card present
	setSysModulePath(t, "nvmet_tcp", "nvme_tcp") // rdma transport modules absent

	err := nvmeof.EnsureRequiredModulesLoaded(context.Background())
	if err == nil {
		t.Fatal("expected error naming the missing RDMA modules, got nil")
	}
	for _, want := range []string{"nvmet_rdma", "nvme_rdma"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error should name %s, got: %v", want, err)
		}
	}
}

//nolint:paralleltest // mutates SysModulePath global and patches functions
func TestEnsureRequiredModulesLoaded_RDMANotRequiredWithoutLink(t *testing.T) {
	patchRDMALinks(t)                            // no RDMA card
	setSysModulePath(t, "nvmet_tcp", "nvme_tcp") // rdma modules absent, but not required

	err := nvmeof.EnsureRequiredModulesLoaded(context.Background())
	if err != nil {
		t.Fatalf("expected nil (RDMA modules not required without a link), got %v", err)
	}
}

//nolint:paralleltest // mutates SysModulePath global and patches functions
func TestEnsureRequiredModulesLoaded_RDMAAllPresent(t *testing.T) {
	patchRDMALinks(t, "mlx5_0")
	setSysModulePath(t, "nvmet_tcp", "nvme_tcp", "nvmet_rdma", "nvme_rdma")

	err := nvmeof.EnsureRequiredModulesLoaded(context.Background())
	if err != nil {
		t.Fatalf("expected nil with all required modules present, got %v", err)
	}
}

// TestEnsureRequiredModulesLoaded_TCPMissingAlwaysFails proves that a missing
// nvmet_tcp or nvme_tcp always produces an error (which crashes the node
// plugin), regardless of whether an RDMA link is present and regardless of
// which RDMA modules happen to be loaded.
//
//nolint:paralleltest // mutates SysModulePath global and patches functions
func TestEnsureRequiredModulesLoaded_TCPMissingAlwaysFails(t *testing.T) {
	cases := []struct {
		name        string
		rdmaLinks   []string
		loaded      []string
		wantMissing []string
	}{
		{
			name:        "no rdma, nvmet_tcp missing",
			loaded:      []string{"nvme_tcp"},
			wantMissing: []string{"nvmet_tcp"},
		},
		{
			name:        "no rdma, nvme_tcp missing",
			loaded:      []string{"nvmet_tcp"},
			wantMissing: []string{"nvme_tcp"},
		},
		{
			name:        "no rdma, both tcp missing",
			loaded:      nil,
			wantMissing: []string{"nvmet_tcp", "nvme_tcp"},
		},
		{
			name:        "rdma present, nvmet_tcp missing while rdma modules loaded",
			rdmaLinks:   []string{"mlx5_0"},
			loaded:      []string{"nvme_tcp", "nvmet_rdma", "nvme_rdma"},
			wantMissing: []string{"nvmet_tcp"},
		},
		{
			name:        "rdma present, nvme_tcp missing while rdma modules loaded",
			rdmaLinks:   []string{"mlx5_0"},
			loaded:      []string{"nvmet_tcp", "nvmet_rdma", "nvme_rdma"},
			wantMissing: []string{"nvme_tcp"},
		},
		{
			name:        "rdma present, only rdma modules loaded (both tcp missing)",
			rdmaLinks:   []string{"mlx5_0"},
			loaded:      []string{"nvmet_rdma", "nvme_rdma"},
			wantMissing: []string{"nvmet_tcp", "nvme_tcp"},
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			patchRDMALinks(t, testCase.rdmaLinks...)
			setSysModulePath(t, testCase.loaded...)

			err := nvmeof.EnsureRequiredModulesLoaded(context.Background())
			if err == nil {
				t.Fatal("expected a crash-inducing error when a TCP module is missing, got nil")
			}
			for _, want := range testCase.wantMissing {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("error must name missing module %q, got: %v", want, err)
				}
			}
		})
	}
}
