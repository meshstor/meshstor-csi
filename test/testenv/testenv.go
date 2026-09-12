// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

// Package testenv provides a shared envtest bootstrap for integration tests
// that need a real Kubernetes apiserver (SSA, list-map, CRD validation). The
// fake controller-runtime client does not model these semantics; tests that
// verify SSA field-manager behavior or CRD-level validation MUST use this
// helper instead.
//
// One apiserver+etcd serves the whole test binary. Booting a control plane
// costs seconds while the API calls a test actually makes cost milliseconds,
// so a per-test control plane spends ~99% of the run on teardown and reboot.
// Start wipes the CRs instead, which buys the same isolation for ~10ms.
package testenv

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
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

// The one control plane per test binary, booted on first Start and stopped by
// Main. Tests sharing it MUST stay sequential: they address fixtures by fixed
// names and Start wipes those names out from under any concurrent peer.
//
//nolint:gochecknoglobals // a control plane per test binary is process-wide by construction
var shared struct {
	once   sync.Once
	env    *envtest.Environment
	client client.Client
	err    error
}

// Start returns a controller-runtime client for the shared envtest apiserver,
// booting it on first use, and leaves the cluster empty of MeshStor CRs so the
// calling test opens on a clean slate regardless of what ran before it — even
// a test that panicked past its own cleanup.
//
// Test binaries that call Start MUST stop the control plane from TestMain:
//
//	func TestMain(m *testing.M) { testenv.Main(m) }
//
// Requires KUBEBUILDER_ASSETS to point at a directory containing
// kube-apiserver and etcd binaries. `make test` resolves this via
// setup-envtest; when running `go test` directly, set it manually:
//
//	KUBEBUILDER_ASSETS="$(setup-envtest use 1.34.x -p path)" go test ./...
func Start(t *testing.T) client.Client { //nolint:ireturn // controller-runtime client.Client is an interface by design
	t.Helper()
	shared.once.Do(boot)
	if shared.err != nil {
		t.Fatalf("envtest start: %v", shared.err)
	}

	err := wipe(shared.client)
	if err != nil {
		t.Fatalf("wipe envtest cluster: %v", err)
	}

	return shared.client
}

// Main runs the package's tests and then stops the shared control plane.
// Without it the apiserver and etcd children outlive the test binary. Go exits
// with the code m.Run recorded, so a caller needs no os.Exit of its own.
func Main(m *testing.M) {
	m.Run()
	if shared.env == nil {
		return
	}
	_ = shared.env.Stop()
}

// boot brings up the apiserver+etcd with the MeshStor CRDs loaded. It records
// its failure rather than aborting so every Start reports the same cause;
// sync.Once would otherwise leave later callers looking at a nil client.
func boot() {
	crdDir, err := repoCRDDir()
	if err != nil {
		shared.err = err

		return
	}

	env := &envtest.Environment{
		CRDDirectoryPaths: []string{
			filepath.Join(crdDir, "csi.meshstor.io_meshstorvolumes.yaml"),
			filepath.Join(crdDir, "csi.meshstor.io_meshstornodedevices.yaml"),
		},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := env.Start()
	if err != nil {
		shared.err = fmt.Errorf("start control plane: %w", err)

		return
	}
	shared.env = env

	scheme := runtime.NewScheme()
	err = k8sscheme.AddToScheme(scheme)
	if err != nil {
		shared.err = fmt.Errorf("add core scheme: %w", err)

		return
	}
	err = meshstorv1.AddToScheme(scheme)
	if err != nil {
		shared.err = fmt.Errorf("add meshstor scheme: %w", err)

		return
	}

	shared.client, shared.err = client.New(cfg, client.Options{Scheme: scheme})
}

// wipe deletes every MeshStor CR. Both kinds are cluster-scoped and carry no
// finalizers, so the delete is synchronous and the SSA field-manager history a
// previous test wrote dies with the object it was recorded on.
func wipe(cli client.Client) error {
	ctx := context.Background()
	err := cli.DeleteAllOf(ctx, &meshstorv1.MeshStorVolume{})
	if err != nil {
		return fmt.Errorf("delete volumes: %w", err)
	}
	err = cli.DeleteAllOf(ctx, &meshstorv1.MeshStorNodeDevice{})
	if err != nil {
		return fmt.Errorf("delete node devices: %w", err)
	}

	return nil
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
// field manager and force flag — the production intent path routes through
// k8s.Client.ApplyVolumeIntentPartition, which hardcodes those.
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

func repoCRDDir() (string, error) {
	abs, err := filepath.Abs(filepath.Join("..", "..", "config", "crd"))
	if err != nil {
		return "", fmt.Errorf("resolve CRD dir: %w", err)
	}

	return abs, nil
}
