// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"
	crlog "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/meshstor/meshstor-csi/internal/csidriver"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
)

// serviceAccountNamespaceFile holds the pod's own namespace; kubelet mounts it
// next to the token the in-cluster API client needs anyway.
const serviceAccountNamespaceFile = "/var/run/secrets/kubernetes.io/serviceaccount/namespace"

//nolint:funlen // it is just long, not complex
func main() {
	// Bridge controller-runtime's global logger to klog so K8s API warning
	// headers (and anything else that logs via controller-runtime) are emitted
	// instead of producing a one-shot "log.SetLogger(...) was never called" stack trace.
	crlog.SetLogger(klog.NewKlogr())

	endpoint := flag.String("endpoint", "unix://tmp/csi.sock", "CSI Endpoint")
	version := flag.Bool("version", false, "Print the version and exit.")
	nodeID := flag.String("nodeid", "", "Node ID")
	role := flag.String("role", "", "Role: controller or node")
	namespace := flag.String("namespace", "", "Namespace of the NVMe-oF authentication Secret; defaults to the pod's own namespace from the service account mount")
	authenticationSecretName := flag.String("nvmeof-auth-secret", "", "Name of the Secret holding the NVMe-oF DH-HMAC-CHAP keys (created by the controller when absent)")
	const defaultRelocationReserve uint = 10
	defaultRelocationReservePercent := flag.Uint(
		"default-relocation-reserve-percent",
		defaultRelocationReserve,
		"Default minimum free-space percent reserved for relocation. Per-node annotation "+
			"meshstor.io/relocation-reserve-percent overrides this. 0 disables the gate.",
	)
	defaultRebuildSpeedLimit := flag.String(
		"default-rebuild-speed-limit",
		"3Gi",
		"Default average speed md may sync each MeshStor array at, as a quantity in bits per second (3Gi is 384 MiB/s). "+
			"Per-node annotation meshstor.io/rebuild-speed-limit overrides this. 0 leaves md's own limit.",
	)
	const defaultRebuildSyncDepth uint = 4
	rebuildSyncDepth := flag.Uint(
		"rebuild-sync-io-depth",
		defaultRebuildSyncDepth,
		"md sync_io_depth written on every MeshStor array: how much sync I/O md keeps in flight while the array serves application I/O. 0 leaves md's own depth.",
	)

	flag.Parse()

	clampedReserve := *defaultRelocationReservePercent
	if clampedReserve > uint(nodeinfo.MaxRelocationReservePercent) {
		klog.Warningf("--default-relocation-reserve-percent=%d clamped to %d",
			clampedReserve, nodeinfo.MaxRelocationReservePercent)
		clampedReserve = uint(nodeinfo.MaxRelocationReservePercent)
	}
	nodeinfo.SetDefaultRelocationReservePercent(uint8(clampedReserve)) //nolint:gosec // clamped to MaxRelocationReservePercent above

	rebuildSpeedLimit, err := nodeinfo.ParseRebuildSpeedLimit(*defaultRebuildSpeedLimit)
	if err != nil {
		klog.Fatalf("invalid --default-rebuild-speed-limit=%q: %v", *defaultRebuildSpeedLimit, err)
	}
	nodeinfo.SetDefaultRebuildSpeedLimit(rebuildSpeedLimit)
	nodeinfo.SetRebuildSyncDepth(*rebuildSyncDepth)

	if *role == "" {
		fileInfo, err := os.Stat("/sys/kernel/config/nvmet")
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			klog.Fatalf("failed to stat /sys/kernel/config/nvmet: %v", err)
		}
		if err == nil && fileInfo.IsDir() {
			*role = "node"
		} else {
			*role = "controller"
		}
	} else if *role != "controller" && *role != "node" {
		klog.Fatalf("invalid role: %s (must be 'controller' or 'node')", *role)
	}

	if *nodeID == "" {
		klog.Fatalln("nodeID must be provided")
	}

	if *version {
		info, err := csidriver.GetVersionJSON()
		if err != nil {
			klog.Fatalln(err)
		}

		fmt.Println(info) //nolint:forbidigo,revive // it is ok to print version info to stdout
		os.Exit(0)
	}

	// Both roles need the Secret: the controller creates it, nodes read its keys.
	// Its namespace is the pod's own, read from the service account mount the
	// in-cluster API client depends on anyway; --namespace overrides it for a
	// run outside a cluster. Its name belongs to the release
	// (<fullname>-nvmeof-auth), so no compiled-in default can be right; failing
	// here beats nodes that refuse every export and connect for a missing Secret.
	if *namespace == "" {
		podNamespace, err := os.ReadFile(serviceAccountNamespaceFile)
		if err != nil {
			klog.Fatalf("--namespace not given and %s is unreadable: %v", serviceAccountNamespaceFile, err)
		}
		*namespace = strings.TrimSpace(string(podNamespace))
		if *namespace == "" {
			klog.Fatalf("--namespace not given and %s is empty", serviceAccountNamespaceFile)
		}
	}
	if *authenticationSecretName == "" {
		klog.Fatalln("--nvmeof-auth-secret must be provided")
	}

	driver := csidriver.NewDriver(*endpoint, *nodeID, *role, types.NamespacedName{Namespace: *namespace, Name: *authenticationSecretName})

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan)

	stopped := make(chan struct{})
	go handleSignals(sigChan, driver, stopped)

	err = driver.Run()
	if err != nil {
		klog.Fatalln(err)
	}
	// Only Stop ends Run without an error, and Serve returns as soon as its
	// GracefulStop does: wait for Stop's remaining drains (the reconciler
	// tick, the zeroing workers) before the process exits.
	<-stopped
}

func isIgnoredSignal(sig os.Signal) bool {
	switch sig {
	case syscall.SIGCHLD, syscall.SIGURG, syscall.SIGPIPE:
		return true
	default:
		return false
	}
}

// handleSignals stops the driver on the first termination signal and then
// closes stopped, which main waits on before it exits.
func handleSignals(sigChan <-chan os.Signal, driver *csidriver.Driver, stopped chan<- struct{}) {
	for sig := range sigChan {
		if isIgnoredSignal(sig) {
			continue
		}

		klog.InfoS("Received signal", "signal", sig)

		if !isTerminationSignal(sig) {
			continue
		}

		klog.InfoS("Initiating graceful shutdown, waiting for in-flight gRPC calls to complete", "signal", sig)
		driver.Stop()
		close(stopped)

		return
	}
}

func isTerminationSignal(sig os.Signal) bool {
	switch sig {
	case syscall.SIGINT, syscall.SIGTERM, syscall.SIGQUIT:
		return true
	default:
		return false
	}
}
