// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

// Package testenv provides a shared envtest bootstrap for integration tests
// that need a real Kubernetes apiserver (SSA, list-map, CRD validation). The
// fake controller-runtime client does not model these semantics; tests that
// verify SSA field-manager behavior or CRD-level validation MUST use this
// helper instead.
package testenv

import (
	"context"
	"path/filepath"
	"testing"

	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8sscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
)

// Start boots an envtest apiserver+etcd with the MeshStor CRDs loaded,
// registers env.Stop via t.Cleanup, and returns a controller-runtime
// client with both the meshstor and core k8s schemes registered.
//
// Requires KUBEBUILDER_ASSETS to point at a directory containing
// kube-apiserver and etcd binaries. `make test` resolves this via
// setup-envtest; when running `go test` directly, set it manually:
//
//	KUBEBUILDER_ASSETS="$(setup-envtest use 1.34.x -p path)" go test ./...
func Start(t *testing.T) client.Client { //nolint:ireturn // controller-runtime client.Client is an interface by design
	t.Helper()
	crdDir := repoCRDDir(t)
	env := &envtest.Environment{
		CRDDirectoryPaths: []string{
			filepath.Join(crdDir, "csi.meshstor.io_meshstorvolumes.yaml"),
			filepath.Join(crdDir, "csi.meshstor.io_meshstornodedevices.yaml"),
		},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := env.Start()
	if err != nil {
		t.Fatalf("envtest start: %v", err)
	}
	t.Cleanup(func() { _ = env.Stop() })

	scheme := runtime.NewScheme()
	err = k8sscheme.AddToScheme(scheme)
	if err != nil {
		t.Fatalf("add core scheme: %v", err)
	}
	err = meshstorv1.AddToScheme(scheme)
	if err != nil {
		t.Fatalf("add meshstor scheme: %v", err)
	}
	cli, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatalf("new client: %v", err)
	}

	return cli
}

// SeedVolume creates a minimal MeshStorVolume: replicaCount=2,
// stripeWidth=1, NVMEoFNamespaceIDs=[1,2], capacity 1 GiB. The real
// apiserver strips the status subresource on Create; callers that need
// status pre-populated must issue a follow-up cli.Status().Update.
func SeedVolume(t *testing.T, cli client.Client, name string) {
	t.Helper()
	const (
		oneGiB       = 1 << 30
		replicaCount = 2
	)
	vol := &meshstorv1.MeshStorVolume{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: meshstorv1.MeshStorVolumeSpec{
			Capacity:           *resource.NewQuantity(oneGiB, resource.BinarySI),
			ReplicaCount:       replicaCount,
			StripeWidth:        1,
			NVMEoFNamespaceIDs: []uint32{1, 2},
		},
	}
	err := cli.Create(context.Background(), vol)
	if err != nil {
		t.Fatalf("seed volume %s: %v", name, err)
	}
}

// ApplyPartition issues a Server-Side Apply against status.partitions for
// the given volume under the specified field manager. `force` toggles
// client.ForceOwnership. Used by tests that need direct control over the
// field manager and force flag — production callers route through
// k8s.Client.ApplyVolumeIntentPartition /
// k8s.Client.ApplyVolumeObservedPartitions which hardcode those.
func ApplyPartition( //nolint:revive // force is a test-only knob for apply semantics, not a production control flag
	t *testing.T,
	cli client.Client,
	name, manager string,
	partition meshstorv1.MeshStorVolumePartition,
	force bool,
) error {
	t.Helper()
	obj := k8s.NewVolumeStatusApplyObj(name, []meshstorv1.MeshStorVolumePartition{partition})
	opts := []client.SubResourceApplyOption{client.FieldOwner(manager)}
	if force {
		opts = append(opts, client.ForceOwnership)
	}

	return cli.Status().Apply(context.Background(), client.ApplyConfigurationFromUnstructured(obj), opts...)
}

func repoCRDDir(t *testing.T) string {
	t.Helper()
	abs, err := filepath.Abs(filepath.Join("..", "..", "config", "crd"))
	if err != nil {
		t.Fatalf("resolve CRD dir: %v", err)
	}

	return abs
}
