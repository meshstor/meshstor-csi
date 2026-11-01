// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package csidriver //nolint:testpackage // it tests internal functions

import (
	"context"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/container-storage-interface/spec/lib/go/csi"
	"k8s.io/apimachinery/pkg/types"

	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/reconciler"
	"github.com/meshstor/meshstor-csi/internal/volumelock"
)

const (
	// promptWindow is how long a test waits for what must happen at once
	// (Probe returning) or must not happen at all (a node-side ensure).
	promptWindow = 200 * time.Millisecond
	// queuedTaskDeadline is how long a test waits for the worker to run a queued task.
	queuedTaskDeadline = 2 * time.Second
)

// The controller Probe queues the Secret ensure and returns without waiting
// for it, so API latency cannot fail the one-second livenessprobe.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestProbe_ControllerEnqueuesEnsureAndReturnsImmediately(t *testing.T) {
	authenticationSecret := types.NamespacedName{Namespace: "ns", Name: "s"}
	release := make(chan struct{})
	ensured := make(chan types.NamespacedName, 1)
	patches := gomonkey.ApplyMethodFunc(&k8s.Client{}, "EnsureNVMeoFAuthenticationSecret",
		func(_ context.Context, secretName types.NamespacedName) (bool, error) {
			// Never blocks: a broken Probe calling it twice must fail the test, not wedge the worker Stop waits for.
			select {
			case ensured <- secretName:
			default:
			}
			<-release

			return true, nil
		})
	t.Cleanup(patches.Reset)

	driver := NewDriver("unix:///tmp/unused.sock", "node-a", "controller", authenticationSecret)
	driver.k8sClient = &k8s.Client{}
	t.Cleanup(driver.Stop)
	// Stop waits for the worker, so the blocked ensure is released however the body exits.
	defer close(release)

	ctx := t.Context()
	probeDone := make(chan error, 1)
	go func() {
		_, err := driver.Probe(ctx, &csi.ProbeRequest{})
		probeDone <- err
	}()

	select {
	case err := <-probeDone:
		if err != nil {
			t.Fatalf("Probe: %v", err)
		}
	case <-time.After(promptWindow):
		t.Fatal("Probe waited on the Secret ensure")
	}

	select {
	case secretName := <-ensured:
		if secretName != authenticationSecret {
			t.Fatalf("ensured Secret %s, want %s", secretName, authenticationSecret)
		}
	case <-time.After(queuedTaskDeadline):
		t.Fatal("the queued Secret ensure never ran")
	}
}

// The node Probe reconciles the node and leaves the Secret to the controller,
// the only role allowed to create it.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestProbe_NodeDoesNotEnsureSecret(t *testing.T) {
	ensured := make(chan struct{}, 1)
	reconciled := make(chan struct{}, 1)
	patches := gomonkey.ApplyMethodFunc(&k8s.Client{}, "EnsureNVMeoFAuthenticationSecret",
		func(_ context.Context, _ types.NamespacedName) (bool, error) {
			// Never blocks, so a wrongly queued ensure cannot wedge the worker Stop waits for.
			select {
			case ensured <- struct{}{}:
			default:
			}

			return false, nil
		})
	patches.ApplyFunc(reconciler.ReconcileNode, func(_ context.Context, _ *k8s.Client, _ string, _ *volumelock.Map, _ types.NamespacedName) {
		reconciled <- struct{}{}
	})
	t.Cleanup(patches.Reset)

	driver := NewDriver("unix:///tmp/unused.sock", "node-a", "node", types.NamespacedName{Namespace: "ns", Name: "s"})
	driver.k8sClient = &k8s.Client{}
	t.Cleanup(driver.Stop)

	_, err := driver.Probe(t.Context(), &csi.ProbeRequest{})
	if err != nil {
		t.Fatalf("Probe: %v", err)
	}

	select {
	case <-reconciled:
	case <-time.After(queuedTaskDeadline):
		t.Fatal("the queued node reconcile never ran")
	}

	select {
	case <-ensured:
		t.Fatal("a node Probe ensured the Secret")
	case <-time.After(promptWindow):
	}
}
