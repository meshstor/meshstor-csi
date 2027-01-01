// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package csidriver //nolint:testpackage // it tests internal functions

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"k8s.io/apimachinery/pkg/types"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/internal/nvmeof"
	"github.com/meshstor/meshstor-csi/pkg/goparted"
)

const reprobeNodeID = "node-a"

var errReprobeTest = errors.New("injected")

// patchSelectedDrives gives the local node two selected drives: nvme0n1 with
// room and nvme1n1 with none, which a selection for a size leaves out. It
// records every partprobe and counts the udev settles; probeErrs fails the
// partprobe of the drives it names.
func patchSelectedDrives(t *testing.T, listErr error, probeErrs map[string]error) (*[]string, *int) {
	t.Helper()
	probed := &[]string{}
	settled := new(int)

	patches := gomonkey.ApplyFunc(nodeinfo.ListNodes,
		func(_ context.Context, _ *k8s.Client, localNodeID string) (map[string]nodeinfo.NodeInfo, error) {
			return map[string]nodeinfo.NodeInfo{localNodeID: {NodeID: localNodeID, IsLocal: true}}, listErr
		})
	patches.ApplyMethodFunc(nodeinfo.NodeInfo{}, "GetSelectedDevices",
		func(_ context.Context, capacityBytes uint64) ([]meshstorv1.MeshStorNodeDevice, error) {
			devices := []meshstorv1.MeshStorNodeDevice{{Spec: meshstorv1.MeshStorNodeDeviceSpec{Device: "nvme0n1"}}}
			if capacityBytes == 0 {
				devices = append(devices, meshstorv1.MeshStorNodeDevice{Spec: meshstorv1.MeshStorNodeDeviceSpec{Device: "nvme1n1"}})
			}

			return devices, nil
		})
	patches.ApplyFunc(goparted.ProbeDevice, func(_ context.Context, parentName string) error {
		*probed = append(*probed, parentName)

		return probeErrs[parentName]
	})
	patches.ApplyFunc(goparted.UdevSettle, func(_ context.Context) error {
		*settled++

		return nil
	})
	// The names are those of real drives, so no test may reach the real one.
	patches.ApplyFunc(goparted.EnlargePartitionTable, func(_ context.Context, _ string) (bool, error) { return false, nil })
	t.Cleanup(patches.Reset)

	return probed, settled
}

// A driver killed between a partition table write and its reprobe leaves an
// entry the kernel does not list. The entry may have taken its drive's last
// free space, so a drive with no room is reprobed too.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestReprobeSelectedDevices_ReprobesEverySelectedDriveEvenAFullOne(t *testing.T) {
	probed, settled := patchSelectedDrives(t, nil, nil)

	reprobeSelectedDevices(context.Background(), &k8s.Client{}, reprobeNodeID)

	if !slices.Equal(*probed, []string{"nvme0n1", "nvme1n1"}) {
		t.Fatalf("partprobe ran on %v, want it on both selected drives [nvme0n1 nvme1n1]", *probed)
	}
	if *settled != 1 {
		t.Fatalf("udev settled %d times after the reprobes, want once", *settled)
	}
}

//nolint:paralleltest // gomonkey patches process-global state
func TestReprobeSelectedDevices_FailedReprobeDoesNotStopTheNextDrive(t *testing.T) {
	probed, _ := patchSelectedDrives(t, nil, map[string]error{"nvme0n1": errReprobeTest})

	reprobeSelectedDevices(context.Background(), &k8s.Client{}, reprobeNodeID)

	if !slices.Contains(*probed, "nvme1n1") {
		t.Fatalf("partprobe ran on %v: the failure on nvme0n1 stopped the reprobe of nvme1n1", *probed)
	}
}

// Every selected drive gets a table with room for 255 partitions before the
// first create. udev handles the write like any other, so it settles after it.
// A drive that refuses does not stop the next one.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestReprobeSelectedDevices_EnlargesEveryPartitionTable(t *testing.T) {
	_, settled := patchSelectedDrives(t, nil, nil)
	enlarged := []string{}
	patches := gomonkey.ApplyFunc(goparted.EnlargePartitionTable, func(_ context.Context, deviceName string) (bool, error) {
		if *settled != 0 {
			t.Errorf("udev settled before the table of %s was written", deviceName)
		}
		enlarged = append(enlarged, deviceName)

		return false, errReprobeTest
	})
	defer patches.Reset()

	reprobeSelectedDevices(context.Background(), &k8s.Client{}, reprobeNodeID)

	if !slices.Equal(enlarged, []string{"nvme0n1", "nvme1n1"}) {
		t.Fatalf("the tables of %v were enlarged, want both selected drives [nvme0n1 nvme1n1]", enlarged)
	}
}

// A drive whose reprobe failed may hold a partition the kernel does not list,
// and the kernel's list is one of the checks before the table is written.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestReprobeSelectedDevices_FailedReprobeLeavesThePartitionTable(t *testing.T) {
	patchSelectedDrives(t, nil, map[string]error{"nvme0n1": errReprobeTest})
	enlarged := []string{}
	patches := gomonkey.ApplyFunc(goparted.EnlargePartitionTable, func(_ context.Context, deviceName string) (bool, error) {
		enlarged = append(enlarged, deviceName)

		return true, nil
	})
	defer patches.Reset()

	reprobeSelectedDevices(context.Background(), &k8s.Client{}, reprobeNodeID)

	if !slices.Equal(enlarged, []string{"nvme1n1"}) {
		t.Fatalf("the tables of %v were enlarged, want only that of nvme1n1", enlarged)
	}
}

//nolint:paralleltest // gomonkey patches process-global state
func TestReprobeSelectedDevices_UnreadableNodeListReprobesNothing(t *testing.T) {
	probed, _ := patchSelectedDrives(t, errReprobeTest, nil)

	reprobeSelectedDevices(context.Background(), &k8s.Client{}, reprobeNodeID)

	if len(*probed) != 0 {
		t.Fatalf("partprobe ran on %v although the node's drive selection was not read", *probed)
	}
}

// The retry of a create the kill cut arrives as soon as the socket is bound,
// so the reprobe has to be over by then. So has the measurement of the nodes:
// the first NodeStageVolume may place a partition.
//
//nolint:funlen,paralleltest // one start, step by step; gomonkey patches process-global state
func TestRun_NodeReprobesSelectedDrivesBeforeItListens(t *testing.T) {
	socketPath := filepath.Join(t.TempDir(), "csi.sock")
	reprobedNodes := make(chan string, 1)
	listeningAtReprobe := make(chan bool, 1)

	patches := gomonkey.ApplyFunc(nvmeof.EnsureRequiredModulesLoaded, func() error { return nil })
	patches.ApplyFunc(reprobeSelectedDevices, func(_ context.Context, _ *k8s.Client, nodeID string) {
		_, statErr := os.Stat(socketPath)
		listeningAtReprobe <- statErr == nil
		reprobedNodes <- nodeID
	})
	measuredNodes := make(chan map[string]nodeinfo.NodeInfo, 1)
	listeningAtMeasurement := make(chan bool, 1)
	patches.ApplyFunc(nodeinfo.ListNodes, func(_ context.Context, _ *k8s.Client, _ string) (map[string]nodeinfo.NodeInfo, error) {
		return map[string]nodeinfo.NodeInfo{"node-b": {NodeID: "node-b", Ready: true}}, nil
	})
	patches.ApplyFunc(nodeinfo.WaitForNetworkLatency, func(_ context.Context, nodes map[string]nodeinfo.NodeInfo) {
		_, statErr := os.Stat(socketPath)
		listeningAtMeasurement <- statErr == nil
		measuredNodes <- nodes
	})
	defer patches.Reset()

	driver := NewDriver("unix://"+socketPath, reprobeNodeID, roleNode, types.NamespacedName{})
	driver.k8sClient = &k8s.Client{}
	runErr := make(chan error, 1)
	go func() { runErr <- driver.Run() }()

	select {
	case nodeID := <-reprobedNodes:
		if nodeID != reprobeNodeID {
			t.Errorf("reprobe ran for node %q, want %q", nodeID, reprobeNodeID)
		}
		if <-listeningAtReprobe {
			t.Error("the socket was already bound when the reprobe ran")
		}
	case err := <-runErr:
		t.Fatalf("Run returned before any reprobe: %v", err)
	case <-time.After(5 * time.Second):
		t.Error("Run did not reprobe the selected drives within 5 s of its start")
	}

	select {
	case nodes := <-measuredNodes:
		if _, found := nodes["node-b"]; !found {
			t.Errorf("the latency was measured for %v, want node-b", nodes)
		}
		if <-listeningAtMeasurement {
			t.Error("the socket was already bound when the nodes were measured")
		}
	case <-time.After(5 * time.Second):
		t.Error("Run did not measure the nodes within 5 s of the reprobe")
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		_, statErr := os.Stat(socketPath)
		if statErr == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	driver.Stop()
	select {
	case <-runErr:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after Stop")
	}
}

// A stop signal can arrive while the node start still measures the nodes. The
// driver must not serve after it: nothing would stop it again.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestRun_StopDuringTheStartEndsIt(t *testing.T) {
	measuring := make(chan struct{})
	stopped := make(chan struct{})
	patches := gomonkey.ApplyFunc(nvmeof.EnsureRequiredModulesLoaded, func() error { return nil })
	patches.ApplyFunc(reprobeSelectedDevices, func(_ context.Context, _ *k8s.Client, _ string) {})
	patches.ApplyFunc(nodeinfo.ListNodes, func(_ context.Context, _ *k8s.Client, _ string) (map[string]nodeinfo.NodeInfo, error) {
		return map[string]nodeinfo.NodeInfo{}, nil
	})
	patches.ApplyFunc(nodeinfo.WaitForNetworkLatency, func(_ context.Context, _ map[string]nodeinfo.NodeInfo) {
		close(measuring)
		<-stopped
	})
	defer patches.Reset()

	driver := NewDriver("unix://"+filepath.Join(t.TempDir(), "csi.sock"), reprobeNodeID, roleNode, types.NamespacedName{})
	driver.k8sClient = &k8s.Client{}
	runErr := make(chan error, 1)
	go func() { runErr <- driver.Run() }()

	<-measuring
	driver.Stop()
	close(stopped)

	select {
	case err := <-runErr:
		if err != nil {
			t.Fatalf("Run() err = %v, want none after a stop", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run still serves 5 s after the stop")
	}
}
