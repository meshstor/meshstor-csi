// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume //nolint:testpackage // tests the unexported gates and stop check of the zeroing worker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/samber/lo"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/internal/nvmeof"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/goparted"
)

const (
	zeroingVolumeID         = "pvc-458809c8-9d47-495f-ba1e-14a844a4b810"
	zeroingNodeID           = "node-zeroing"
	zeroingParentName       = "nvme0n1"
	zeroingSizeBytes        = 1 << 30
	zeroingSectorSize       = 512
	zeroingForeignMDUUID    = "77777801-0000-4000-8000-000000000001"
	zeroingLinuxRAIDType    = "a19d880f-05fc-4d3b-a006-743f0f84911e"
	zeroingCallTimeout      = 5 * time.Second
	zeroingCallPollInterval = 5 * time.Millisecond
)

var errZeroingFake = errors.New("fake failure")

// zeroingPartitionCounter keeps partition UUIDs unique across tests: the job
// registry is package-global, so a reused UUID would hit another test's job.
//
//nolint:gochecknoglobals // test fixture counter
var zeroingPartitionCounter atomic.Int32

// newZeroingPartition returns a blank CREATING partition on zeroingParentName.
// Like a real scan entry it has no logical block size: a partition has no
// sysfs queue/ of its own.
func newZeroingPartition() blkid.DeviceInfo {
	index := zeroingPartitionCounter.Add(1)

	return blkid.DeviceInfo{
		Name:          fmt.Sprintf("%sp%d", zeroingParentName, index),
		ParentName:    zeroingParentName,
		DeviceType:    blkid.TypePartition,
		PartitionUUID: fmt.Sprintf("77777701-%04x-437d-a954-8235423f6c49", index),
		PartitionType: blkid.CreatingPartitionType,
		Size:          zeroingSizeBytes,
	}
}

func newZeroingCR(slots ...meshstorv1.MeshStorVolumePartition) *meshstorv1.MeshStorVolume {
	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = zeroingVolumeID
	volumeCR.Status.NodeName = zeroingNodeID
	volumeCR.Status.Partitions = slots

	return volumeCR
}

func zeroingSlot(partition blkid.DeviceInfo, state string) meshstorv1.MeshStorVolumePartition {
	return meshstorv1.MeshStorVolumePartition{NodeID: zeroingNodeID, PartitionUUID: partition.PartitionUUID, State: state}
}

func zeroingUpdate(partition blkid.DeviceInfo, state string) string {
	return fmt.Sprintf("%s %s %s %d", zeroingNodeID, partition.PartitionUUID, state, zeroingSizeBytes)
}

// fakeZeroingClient serves one in-memory CR to the caller and the worker
// goroutine and records every slot write.
// It also records every event the worker posts on the volume's PVC.
type fakeZeroingClient struct {
	mutex    sync.Mutex
	volumeCR *meshstorv1.MeshStorVolume
	getErr   error
	stampErr error
	stamps   []string
	updates  []string
	events   []string
}

func (f *fakeZeroingClient) RecordVolumeClaimEvent(_ context.Context, volumeID string, nodeID string, _ string, reason string, message string) {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	f.events = append(f.events, fmt.Sprintf("%s %s %s: %s", volumeID, nodeID, reason, message))
}

func (f *fakeZeroingClient) StampVolumeCreatingPartition(_ context.Context, _ string, nodeID string, partitionUUID string) (bool, error) {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	if f.stampErr != nil {
		return false, f.stampErr
	}
	f.stamps = append(f.stamps, nodeID+" "+partitionUUID)

	return true, nil
}

func (f *fakeZeroingClient) GetVolume(_ context.Context, _ string) (*meshstorv1.MeshStorVolume, error) {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	if f.getErr != nil {
		return nil, f.getErr
	}

	return f.volumeCR.DeepCopy(), nil
}

func (f *fakeZeroingClient) UpdateVolumeLocalPartition(
	_ context.Context,
	_ *meshstorv1.MeshStorVolume,
	nodeID string,
	partitionUUID string,
	state string,
	sizeBytes int64,
) (*meshstorv1.MeshStorVolume, error) {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	f.updates = append(f.updates, fmt.Sprintf("%s %s %s %d", nodeID, partitionUUID, state, sizeBytes))
	for index := range f.volumeCR.Status.Partitions {
		if f.volumeCR.Status.Partitions[index].PartitionUUID == partitionUUID {
			f.volumeCR.Status.Partitions[index].State = state
		}
	}

	return f.volumeCR.DeepCopy(), nil
}

func (f *fakeZeroingClient) setSlotState(partitionUUID string, state string) {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	for index := range f.volumeCR.Status.Partitions {
		if f.volumeCR.Status.Partitions[index].PartitionUUID == partitionUUID {
			f.volumeCR.Status.Partitions[index].State = state
		}
	}
}

func (f *fakeZeroingClient) slotUpdates() []string {
	f.mutex.Lock()
	defer f.mutex.Unlock()

	return slices.Clone(f.updates)
}

func (f *fakeZeroingClient) slotStamps() []string {
	f.mutex.Lock()
	defer f.mutex.Unlock()

	return slices.Clone(f.stamps)
}

func (f *fakeZeroingClient) postedEvents() []string {
	f.mutex.Lock()
	defer f.mutex.Unlock()

	return slices.Clone(f.events)
}

// zeroingHarness patches every device, export and MD call the zeroing worker
// makes and logs the ones that act on the partition, in order, so a test can
// assert which gates ran before which destructive step. A temp file stands in
// for each partition's /dev node.
type zeroingHarness struct {
	t                *testing.T
	mutex            sync.Mutex
	calls            []string
	scans            int
	partitions       []blkid.DeviceInfo
	holders          map[string][]string
	mdDevices        []blkid.DeviceInfo
	exported         bool
	exportErr        error
	driveSectorSize  uint16
	zeroedBlockSize  uint64
	superblock       blkid.MDSuperblock
	examineErr       error
	stopErr          error
	zeroErr          error
	zeroAwaitsCancel bool
	zeroChecksStop   bool // after onZero, ask keepGoing once, as the real zero does before each chunk
	flipErr          error
	onZero           func(partitionName string)
	zeroGates        map[string]chan struct{}
	files            map[string]*os.File
	partitionByFile  map[string]string
}

func newZeroingHarness(t *testing.T, partitions ...blkid.DeviceInfo) *zeroingHarness {
	t.Helper()
	harness := &zeroingHarness{
		t:               t,
		partitions:      partitions,
		holders:         map[string][]string{},
		driveSectorSize: zeroingSectorSize,
		superblock:      blkid.MDSuperblock{Events: blkid.EventsNone},
		zeroGates:       map[string]chan struct{}{},
		files:           map[string]*os.File{},
		partitionByFile: map[string]string{},
	}
	// Create the stand-in files before os.OpenFile is patched.
	directory := t.TempDir()
	for _, partition := range partitions {
		file, err := os.Create(filepath.Join(directory, partition.Name)) //nolint:gosec // a file in the test temp dir
		if err != nil {
			t.Fatalf("creating the stand-in for %s: %v", partition.Name, err)
		}
		harness.files[filepath.Join("/dev", partition.Name)] = file
		harness.partitionByFile[file.Name()] = partition.Name
	}

	patches := gomonkey.NewPatches()
	t.Cleanup(func() {
		harness.releaseAllZeroes()
		for _, partition := range partitions {
			waitZeroingIdle(t, partition.PartitionUUID)
		}
		patches.Reset()
		for _, file := range harness.files {
			_ = file.Close()
		}
	})
	harness.applyPatches(patches)

	return harness
}

//nolint:funlen,gocognit // one patch per collaborator of the worker
func (h *zeroingHarness) applyPatches(patches *gomonkey.Patches) {
	patches.ApplyFunc(blkid.ProcessDependencies, func(_ context.Context, parentName string) []blkid.DeviceInfo {
		h.mutex.Lock()
		defer h.mutex.Unlock()
		h.scans++

		return slices.DeleteFunc(slices.Clone(h.partitions), func(partition blkid.DeviceInfo) bool { return partition.ParentName != parentName })
	})
	patches.ApplyFunc(blkid.GetDeviceLogicalSectorSize, func(deviceName string) uint16 {
		if deviceName != zeroingParentName {
			h.t.Errorf("logical block size read from %s, want the drive %s: a partition has no sysfs queue/", deviceName, zeroingParentName)

			return 0
		}
		h.mutex.Lock()
		defer h.mutex.Unlock()

		return h.driveSectorSize
	})
	patches.ApplyFunc(blkid.GetDeviceZeroingMethod, func(_ context.Context, deviceName string) string {
		if deviceName != zeroingParentName {
			h.t.Errorf("zeroing method read from %s, want the drive %s: a partition has no sysfs queue/", deviceName, zeroingParentName)

			return ""
		}

		return blkid.ZeroingMethodOverwrite
	})
	patches.ApplyFunc(nvmeof.IsPartitionExported, func(_ string) (bool, error) {
		h.mutex.Lock()
		defer h.mutex.Unlock()

		return h.exported, h.exportErr
	})
	// The harness names its md arrays md126 and md127; sysfs has no such devices.
	patches.ApplyFunc(blkid.IsMDArrayName, func(name string) bool { return strings.HasPrefix(name, "md") })
	patches.ApplyFunc(blkid.GetDeviceHolders, func(deviceName string, includeHidden bool) []string {
		if !includeHidden {
			h.t.Errorf("holders of %s read without hidden holders", deviceName)
		}
		h.mutex.Lock()
		defer h.mutex.Unlock()

		return slices.Clone(h.holders[deviceName])
	})
	patches.ApplyFunc(devicecache.GetDevices, func(_ context.Context) ([]blkid.DeviceInfo, error) {
		h.mutex.Lock()
		defer h.mutex.Unlock()

		return slices.Clone(h.mdDevices), nil
	})
	patches.ApplyMethod(reflect.TypeFor[*blkid.DeviceInfo](), "ExamineMDSuperblock", func(_ *blkid.DeviceInfo, _ context.Context) (blkid.MDSuperblock, error) {
		h.mutex.Lock()
		defer h.mutex.Unlock()

		return h.superblock, h.examineErr
	})
	patches.ApplyFunc(mdraid.Stop, func(_ context.Context, deviceName string) error {
		h.record("stop:" + deviceName)
		h.mutex.Lock()
		defer h.mutex.Unlock()
		if h.stopErr != nil {
			return h.stopErr
		}
		for partitionName, holders := range h.holders {
			h.holders[partitionName] = slices.DeleteFunc(holders, func(holder string) bool { return holder == deviceName })
		}

		return nil
	})
	patches.ApplyFunc(goparted.ZeroSuperblock, func(_ context.Context, partitionName string, parentName string) error {
		if parentName != zeroingParentName {
			h.t.Errorf("ZeroSuperblock(%s) got parent %q", partitionName, parentName)
		}
		h.record("wipe:" + partitionName)

		return nil
	})
	patches.ApplyFunc(os.OpenFile, func(name string, flag int, _ os.FileMode) (*os.File, error) {
		h.record("open:" + name)
		if flag != os.O_RDWR|os.O_EXCL {
			h.t.Errorf("open of %s with flags %#x, want O_RDWR|O_EXCL", name, flag)
		}
		file, found := h.files[name]
		if !found {
			h.t.Errorf("unexpected open of %s while the zeroing patches are live", name)

			return nil, os.ErrNotExist
		}

		return file, nil
	})
	patches.ApplyFunc(goparted.ZeroPartitionBody, func(ctx context.Context, partitionFile *os.File, sizeBytes uint64, logicalBlockSize uint64, keepGoing func(uint64) bool) error {
		partitionName := h.partitionByFile[partitionFile.Name()]
		if sizeBytes != zeroingSizeBytes || logicalBlockSize != zeroingSectorSize {
			h.t.Errorf("zeroing %s with size %d and logical block size %d, want the fresh scan's size %d and the drive's block size %d",
				partitionName, sizeBytes, logicalBlockSize, zeroingSizeBytes, zeroingSectorSize)
		}
		h.record("zero:" + partitionName)
		h.mutex.Lock()
		h.zeroedBlockSize = logicalBlockSize
		gate := h.zeroGates[partitionName]
		onZero := h.onZero
		zeroErr := h.zeroErr
		awaitCancel := h.zeroAwaitsCancel
		checksStop := h.zeroChecksStop
		h.mutex.Unlock()
		if gate != nil {
			<-gate
		}
		if awaitCancel {
			<-ctx.Done()
		}
		if onZero != nil {
			onZero(partitionName)
		}
		if checksStop && !keepGoing(sizeBytes/2) {
			h.record("zero-stopped:" + partitionName)

			return goparted.ErrZeroingStopped
		}
		h.record("zero-done:" + partitionName)

		return zeroErr
	})
	patches.ApplyFunc(goparted.MarkPartitionReady, func(ctx context.Context, parentName string, partitionUUID string, sizeBytes uint64) error {
		if parentName != zeroingParentName || sizeBytes != zeroingSizeBytes {
			h.t.Errorf("flip of %s on %q with size %d, want %q and the fresh scan's %d", partitionUUID, parentName, sizeBytes, zeroingParentName, zeroingSizeBytes)
		}
		// The real flip checks the context under the device lock, before any write.
		if ctx.Err() != nil {
			h.record("flip-cancelled:" + partitionUUID)

			return ctx.Err()
		}
		h.record("flip:" + partitionUUID)
		h.mutex.Lock()
		defer h.mutex.Unlock()
		if h.flipErr != nil {
			return h.flipErr
		}
		for index := range h.partitions {
			if h.partitions[index].PartitionUUID == partitionUUID {
				h.partitions[index].PartitionType = zeroingLinuxRAIDType
			}
		}

		return nil
	})
}

func (h *zeroingHarness) record(call string) {
	h.mutex.Lock()
	defer h.mutex.Unlock()
	h.calls = append(h.calls, call)
}

func (h *zeroingHarness) callLog() []string {
	h.mutex.Lock()
	defer h.mutex.Unlock()

	return slices.Clone(h.calls)
}

func (h *zeroingHarness) scanCount() int {
	h.mutex.Lock()
	defer h.mutex.Unlock()

	return h.scans
}

func (h *zeroingHarness) set(change func(harness *zeroingHarness)) {
	h.mutex.Lock()
	defer h.mutex.Unlock()
	change(h)
}

// blockZero makes the partition's ZeroPartitionBody wait until releaseZero.
func (h *zeroingHarness) blockZero(partition blkid.DeviceInfo) {
	h.mutex.Lock()
	defer h.mutex.Unlock()
	h.zeroGates[partition.Name] = make(chan struct{})
}

func (h *zeroingHarness) releaseZero(partition blkid.DeviceInfo) {
	h.mutex.Lock()
	defer h.mutex.Unlock()
	gate, found := h.zeroGates[partition.Name]
	if found {
		close(gate)
		delete(h.zeroGates, partition.Name)
	}
}

func (h *zeroingHarness) releaseAllZeroes() {
	h.mutex.Lock()
	defer h.mutex.Unlock()
	for partitionName, gate := range h.zeroGates {
		close(gate)
		delete(h.zeroGates, partitionName)
	}
}

func (h *zeroingHarness) waitForCall(call string) {
	h.t.Helper()
	deadline := time.Now().Add(zeroingCallTimeout)
	for time.Now().Before(deadline) {
		if slices.Contains(h.callLog(), call) {
			return
		}
		time.Sleep(zeroingCallPollInterval)
	}
	h.t.Fatalf("call %q never happened; calls: %v", call, h.callLog())
}

// assertClosed checks that the worker gave up its claim on the partition.
func (h *zeroingHarness) assertClosed(partition blkid.DeviceInfo) {
	h.t.Helper()
	_, err := h.files[filepath.Join("/dev", partition.Name)].Stat()
	if !errors.Is(err, os.ErrClosed) {
		h.t.Fatalf("the claim on %s is still open (Stat error %v)", partition.Name, err)
	}
}

func waitZeroingIdle(t *testing.T, partitionUUID string) {
	t.Helper()
	deadline := time.Now().Add(zeroingCallTimeout)
	for time.Now().Before(deadline) {
		_, _, running := ZeroingProgress(partitionUUID)
		if !running {
			return
		}
		time.Sleep(zeroingCallPollInterval)
	}
	t.Errorf("zeroing job of %s still registered after %s", partitionUUID, zeroingCallTimeout)
}

func countCalls(calls []string, prefix string) int {
	count := 0
	for _, call := range calls {
		if strings.HasPrefix(call, prefix) {
			count++
		}
	}

	return count
}

//nolint:paralleltest // gomonkey patches package-level functions
func TestEnsureZeroing_ZeroesFlipsAndPromotes(t *testing.T) {
	partition := newZeroingPartition()
	harness := newZeroingHarness(t, partition)
	client := &fakeZeroingClient{volumeCR: newZeroingCR(zeroingSlot(partition, k8s.StateCreating))}

	// A stale caller view: the size used must come from the fresh scan.
	caller := partition
	caller.Size = 1
	err := EnsureZeroing(t.Context(), client, zeroingVolumeID, zeroingNodeID, caller)
	if err != nil {
		t.Fatalf("EnsureZeroing() error = %v", err)
	}
	waitZeroingIdle(t, partition.PartitionUUID)

	want := []string{
		"wipe:" + partition.Name,
		"open:/dev/" + partition.Name,
		"zero:" + partition.Name,
		"zero-done:" + partition.Name,
		"flip:" + partition.PartitionUUID,
	}
	if !slices.Equal(harness.callLog(), want) {
		t.Fatalf("calls = %v, want %v", harness.callLog(), want)
	}
	wantUpdates := []string{zeroingUpdate(partition, k8s.StateCreated)}
	if !slices.Equal(client.slotUpdates(), wantUpdates) {
		t.Fatalf("slot updates = %v, want %v", client.slotUpdates(), wantUpdates)
	}
	harness.assertClosed(partition)
}

// TestEnsureZeroing_PostsZeroingEvents: the worker tells the volume's PVC
// when it starts zeroing a partition, with the drive's zeroing method, and
// when the partition is zeroed, with how long it took. A failed zero posts
// no Zeroed event.
//
//nolint:paralleltest // gomonkey patches package-level functions
func TestEnsureZeroing_PostsZeroingEvents(t *testing.T) {
	started := fmt.Sprintf("%s %s Zeroing: Zeroing 1Gi on %s %s (Overwrite)", zeroingVolumeID, zeroingNodeID, zeroingNodeID, zeroingParentName)
	zeroedPrefix := fmt.Sprintf("%s %s Zeroed: Zeroed 1Gi on %s %s in ", zeroingVolumeID, zeroingNodeID, zeroingNodeID, zeroingParentName)
	run := func(t *testing.T, zeroErr error) *fakeZeroingClient {
		t.Helper()
		partition := newZeroingPartition()
		harness := newZeroingHarness(t, partition)
		harness.set(func(h *zeroingHarness) { h.zeroErr = zeroErr })
		client := &fakeZeroingClient{volumeCR: newZeroingCR(zeroingSlot(partition, k8s.StateCreating))}

		err := EnsureZeroing(t.Context(), client, zeroingVolumeID, zeroingNodeID, partition)
		if err != nil {
			t.Fatalf("EnsureZeroing() error = %v", err)
		}
		waitZeroingIdle(t, partition.PartitionUUID)

		return client
	}

	t.Run("zeroed", func(t *testing.T) {
		client := run(t, nil)
		events := client.postedEvents()
		if len(events) != 2 || events[0] != started || !strings.HasPrefix(events[1], zeroedPrefix) || !strings.HasSuffix(events[1], " MiB/s)") {
			t.Fatalf("events = %q, want %q then %q…MiB/s)", events, started, zeroedPrefix)
		}
	})
	t.Run("zero fails", func(t *testing.T) {
		client := run(t, unix.EIO)
		events := client.postedEvents()
		if !slices.Equal(events, []string{started}) {
			t.Fatalf("events = %q, want only %q", events, started)
		}
	})
}

// TestEnsureZeroing_UsesTheDrivesLogicalBlockSize: a scanned partition reads
// logical block size 0, because it has no sysfs queue/ of its own, so the
// worker takes the drive's. It zeroes in that size, and refuses before any
// destructive step when the drive's reads 0 too.
//
//nolint:paralleltest // gomonkey patches package-level functions
func TestEnsureZeroing_UsesTheDrivesLogicalBlockSize(t *testing.T) {
	t.Run("drive reads 512", func(t *testing.T) {
		partition := newZeroingPartition()
		if partition.LogicalSectorSize != 0 {
			t.Fatalf("fixture LogicalSectorSize = %d, want 0 like a real partition scan", partition.LogicalSectorSize)
		}
		harness := newZeroingHarness(t, partition)
		client := &fakeZeroingClient{volumeCR: newZeroingCR(zeroingSlot(partition, k8s.StateCreating))}

		err := EnsureZeroing(t.Context(), client, zeroingVolumeID, zeroingNodeID, partition)
		if err != nil {
			t.Fatalf("EnsureZeroing() error = %v", err)
		}
		waitZeroingIdle(t, partition.PartitionUUID)

		var zeroedBlockSize uint64
		harness.set(func(h *zeroingHarness) { zeroedBlockSize = h.zeroedBlockSize })
		if zeroedBlockSize != zeroingSectorSize {
			t.Fatalf("ZeroPartitionBody got logical block size %d, want the drive's %d; calls = %v", zeroedBlockSize, zeroingSectorSize, harness.callLog())
		}
	})
	t.Run("drive reads 0", func(t *testing.T) {
		partition := newZeroingPartition()
		harness := newZeroingHarness(t, partition)
		harness.set(func(h *zeroingHarness) { h.driveSectorSize = 0 })
		client := &fakeZeroingClient{volumeCR: newZeroingCR(zeroingSlot(partition, k8s.StateCreating))}

		err := EnsureZeroing(t.Context(), client, zeroingVolumeID, zeroingNodeID, partition)
		if !errors.Is(err, ErrZeroingRefused) || !strings.Contains(err.Error(), "drive "+zeroingParentName) {
			t.Fatalf("EnsureZeroing() error = %v, want an ErrZeroingRefused naming the drive %s", err, zeroingParentName)
		}
		if len(harness.callLog()) != 0 || len(client.slotUpdates()) != 0 {
			t.Fatalf("a partition of unknown block size was touched: calls = %v, updates = %v", harness.callLog(), client.slotUpdates())
		}
		_, _, running := ZeroingProgress(partition.PartitionUUID)
		if running {
			t.Fatal("a refused partition must not register a job")
		}
	})
}

// TestEnsureZeroing_ZeroesWhileSlotIsNew: a blank partition whose slot is
// absent (not recorded yet) or Created (recorded on an unknown type read) is
// one the exporter keeps unexported, so it is zeroed like a Creating one.
//
//nolint:paralleltest // gomonkey patches package-level functions
func TestEnsureZeroing_ZeroesWhileSlotIsNew(t *testing.T) {
	tests := []struct {
		name  string
		state string
	}{
		{name: "no slot yet"},
		{name: "created slot", state: k8s.StateCreated},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			partition := newZeroingPartition()
			harness := newZeroingHarness(t, partition)
			volumeCR := newZeroingCR()
			if tt.state != "" {
				volumeCR = newZeroingCR(zeroingSlot(partition, tt.state))
			}
			client := &fakeZeroingClient{volumeCR: volumeCR}

			err := EnsureZeroing(t.Context(), client, zeroingVolumeID, zeroingNodeID, partition)
			if err != nil {
				t.Fatalf("EnsureZeroing() error = %v", err)
			}
			waitZeroingIdle(t, partition.PartitionUUID)

			want := []string{
				"wipe:" + partition.Name,
				"open:/dev/" + partition.Name,
				"zero:" + partition.Name,
				"zero-done:" + partition.Name,
				"flip:" + partition.PartitionUUID,
			}
			if !slices.Equal(harness.callLog(), want) {
				t.Fatalf("calls = %v, want %v", harness.callLog(), want)
			}
			if len(client.slotUpdates()) != 0 {
				t.Fatalf("only a Creating slot is promoted, updates = %v", client.slotUpdates())
			}
		})
	}
}

//nolint:paralleltest // gomonkey patches package-level functions
func TestEnsureZeroing_SingleFlightPerPartition(t *testing.T) {
	partition := newZeroingPartition()
	harness := newZeroingHarness(t, partition)
	client := &fakeZeroingClient{volumeCR: newZeroingCR(zeroingSlot(partition, k8s.StateCreating))}
	harness.blockZero(partition)

	err := EnsureZeroing(t.Context(), client, zeroingVolumeID, zeroingNodeID, partition)
	if err != nil {
		t.Fatalf("first EnsureZeroing() error = %v", err)
	}
	harness.waitForCall("zero:" + partition.Name)
	scansBefore := harness.scanCount()
	err = EnsureZeroing(t.Context(), client, zeroingVolumeID, zeroingNodeID, partition)
	if err != nil {
		t.Fatalf("second EnsureZeroing() error = %v", err)
	}

	calls := harness.callLog()
	if countCalls(calls, "open:") != 1 || countCalls(calls, "zero:") != 1 {
		t.Fatalf("want one preparation and one zero, calls = %v", calls)
	}
	if harness.scanCount() != scansBefore {
		t.Fatal("the second call scanned the drive although a job is registered")
	}
	// Alone on its drive, the job is zeroing, not queued.
	percent, waiting, running := ZeroingProgress(partition.PartitionUUID)
	if !running || waiting || percent != 0 {
		t.Fatalf("ZeroingProgress() = (%d, %v, %v), want (0, false, true) while blocked", percent, waiting, running)
	}

	harness.releaseZero(partition)
	waitZeroingIdle(t, partition.PartitionUUID)
}

//nolint:paralleltest,funlen // gomonkey patches package-level functions; one drive's queue followed from wait to start
func TestEnsureZeroing_SerializesPerDrive(t *testing.T) {
	first := newZeroingPartition()
	second := newZeroingPartition()
	harness := newZeroingHarness(t, first, second)
	client := &fakeZeroingClient{volumeCR: newZeroingCR(zeroingSlot(first, k8s.StateCreating), zeroingSlot(second, k8s.StateCreating))}
	harness.blockZero(first)
	harness.blockZero(second)

	for _, partition := range []blkid.DeviceInfo{first, second} {
		err := EnsureZeroing(t.Context(), client, zeroingVolumeID, zeroingNodeID, partition)
		if err != nil {
			t.Fatalf("EnsureZeroing(%s) error = %v", partition.Name, err)
		}
	}
	// Either worker may win the drive; the other must wait for it.
	deadline := time.Now().Add(zeroingCallTimeout)
	for countCalls(harness.callLog(), "zero:") == 0 && time.Now().Before(deadline) {
		time.Sleep(zeroingCallPollInterval)
	}
	leader, queued := first, second
	if slices.Contains(harness.callLog(), "zero:"+second.Name) {
		leader, queued = second, first
	}
	harness.waitForCall("zero:" + leader.Name)
	time.Sleep(100 * time.Millisecond)
	if slices.Contains(harness.callLog(), "zero:"+queued.Name) {
		t.Fatalf("both zeroes run on one drive; calls = %v", harness.callLog())
	}
	// A job waiting for its drive reports queued, not zeroing at 0%.
	queuedDeadline := time.Now().Add(zeroingCallTimeout)
	percent, waiting, registered := ZeroingProgress(queued.PartitionUUID)
	for registered && !waiting && time.Now().Before(queuedDeadline) {
		time.Sleep(zeroingCallPollInterval)
		percent, waiting, registered = ZeroingProgress(queued.PartitionUUID)
	}
	if !registered {
		t.Fatal("the queued job must stay registered, holding its claim")
	}
	if !waiting || percent != 0 {
		t.Fatalf("ZeroingProgress(queued) = (%d, %v, true), want (0, true, true)", percent, waiting)
	}
	_, leaderWaiting, _ := ZeroingProgress(leader.PartitionUUID)
	if leaderWaiting {
		t.Fatal("the job zeroing the drive reports queued")
	}

	harness.releaseZero(leader)
	harness.waitForCall("zero:" + queued.Name)
	_, waiting, _ = ZeroingProgress(queued.PartitionUUID)
	if waiting {
		t.Fatal("a job that has started zeroing still reports queued")
	}
	calls := harness.callLog()
	if slices.Index(calls, "zero-done:"+leader.Name) > slices.Index(calls, "zero:"+queued.Name) {
		t.Fatalf("the queued zero started before the leader's returned; calls = %v", calls)
	}
	harness.releaseZero(queued)
	waitZeroingIdle(t, first.PartitionUUID)
	waitZeroingIdle(t, second.PartitionUUID)
	if len(client.slotUpdates()) != 2 {
		t.Fatalf("slot updates = %v, want both promoted", client.slotUpdates())
	}
}

// TestEnsureZeroing_RefusesExported: an exported partition that does not
// carry this volume's data is refused before any stop, wipe, open or zero.
//
//nolint:paralleltest // gomonkey patches package-level functions
func TestEnsureZeroing_RefusesExported(t *testing.T) {
	tests := []struct {
		name  string
		state string
		setup func(partition *blkid.DeviceInfo, harness *zeroingHarness)
	}{
		{name: "creating slot", state: k8s.StateCreating},
		{name: "created slot", state: k8s.StateCreated},
		{
			name:  "foreign holder is not stopped",
			state: k8s.StateCreating,
			setup: func(partition *blkid.DeviceInfo, harness *zeroingHarness) {
				partition.MDUUID = zeroingForeignMDUUID
				harness.holders[partition.Name] = []string{"md126"}
				harness.mdDevices = []blkid.DeviceInfo{{Name: "md126", MDUUID: zeroingForeignMDUUID}}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			partition := newZeroingPartition()
			harness := newZeroingHarness(t, partition)
			harness.set(func(h *zeroingHarness) { h.exported = true })
			if tt.setup != nil {
				tt.setup(&partition, harness)
				harness.set(func(h *zeroingHarness) { h.partitions = []blkid.DeviceInfo{partition} })
			}
			client := &fakeZeroingClient{volumeCR: newZeroingCR(zeroingSlot(partition, tt.state))}

			err := EnsureZeroing(t.Context(), client, zeroingVolumeID, zeroingNodeID, partition)
			if !errors.Is(err, ErrZeroingRefused) || !strings.Contains(err.Error(), "exported over NVMe-oF") {
				t.Fatalf("EnsureZeroing() error = %v, want an exported ErrZeroingRefused", err)
			}
			if len(harness.callLog()) != 0 || len(client.slotUpdates()) != 0 {
				t.Fatalf("an exported partition was touched: calls = %v, updates = %v", harness.callLog(), client.slotUpdates())
			}
		})
	}
}

// TestEnsureZeroing_RefusesUnknownExport: an unknown export state refuses
// even a partition that would be adopted, since nothing proves which case it is.
//
//nolint:paralleltest // gomonkey patches package-level functions
func TestEnsureZeroing_RefusesUnknownExport(t *testing.T) {
	tests := []struct {
		name   string
		mdUUID string
		state  string
	}{
		{name: "blank creating slot", state: k8s.StateCreating},
		{name: "same-volume superblock, mounted slot", mdUUID: volumeid.GetMDDeviceUUID(zeroingVolumeID), state: k8s.StateSynced},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			partition := newZeroingPartition()
			partition.MDUUID = tt.mdUUID
			harness := newZeroingHarness(t, partition)
			harness.set(func(h *zeroingHarness) {
				h.exported = true
				h.exportErr = errZeroingFake
			})
			client := &fakeZeroingClient{volumeCR: newZeroingCR(zeroingSlot(partition, tt.state))}

			err := EnsureZeroing(t.Context(), client, zeroingVolumeID, zeroingNodeID, partition)
			if !errors.Is(err, ErrZeroingRefused) {
				t.Fatalf("EnsureZeroing() error = %v, want ErrZeroingRefused", err)
			}
			if len(harness.callLog()) != 0 || len(client.slotUpdates()) != 0 {
				t.Fatalf("a partition with an unknown export state was touched: calls = %v, updates = %v", harness.callLog(), client.slotUpdates())
			}
		})
	}
}

// TestEnsureZeroing_AdoptsExportedSameVolumeMember: on an exporter a live
// member is always exported and has no local MD holder. One an older driver
// took while CREATING, now the source of a replacement (slot Replacing, not
// mounted), is adopted: flipped ready, never zeroed. Refusing it would leave
// it CREATING, and the exporter would unexport it mid-sync.
//
//nolint:paralleltest // gomonkey patches package-level functions
func TestEnsureZeroing_AdoptsExportedSameVolumeMember(t *testing.T) {
	partition := newZeroingPartition()
	partition.MDUUID = volumeid.GetMDDeviceUUID(zeroingVolumeID)
	harness := newZeroingHarness(t, partition)
	harness.set(func(h *zeroingHarness) { h.exported = true })
	client := &fakeZeroingClient{volumeCR: newZeroingCR(zeroingSlot(partition, k8s.StateReplacing))}

	err := EnsureZeroing(t.Context(), client, zeroingVolumeID, zeroingNodeID, partition)
	if err != nil {
		t.Fatalf("EnsureZeroing() error = %v", err)
	}
	want := []string{"flip:" + partition.PartitionUUID}
	if !slices.Equal(harness.callLog(), want) {
		t.Fatalf("calls = %v, want only the flip (never wipe, open or zero an exported member)", harness.callLog())
	}
	if len(client.slotUpdates()) != 0 {
		t.Fatalf("a Replacing slot must keep its state, updates = %v", client.slotUpdates())
	}
	_, _, running := ZeroingProgress(partition.PartitionUUID)
	if running {
		t.Fatal("an adopted partition must not register a zeroing job")
	}
}

//nolint:paralleltest // gomonkey patches package-level functions
func TestEnsureZeroing_RefusesNotCreating(t *testing.T) {
	partition := newZeroingPartition()
	ready := partition
	ready.PartitionType = zeroingLinuxRAIDType
	harness := newZeroingHarness(t, ready)
	client := &fakeZeroingClient{volumeCR: newZeroingCR(zeroingSlot(partition, k8s.StateCreating))}

	// The caller still believes the partition is CREATING; the fresh scan wins.
	err := EnsureZeroing(t.Context(), client, zeroingVolumeID, zeroingNodeID, partition)
	if !errors.Is(err, ErrZeroingRefused) {
		t.Fatalf("EnsureZeroing() error = %v, want ErrZeroingRefused", err)
	}
	if len(harness.callLog()) != 0 || len(client.slotUpdates()) != 0 {
		t.Fatalf("a ready partition was written: calls = %v, updates = %v", harness.callLog(), client.slotUpdates())
	}
}

//nolint:paralleltest // gomonkey patches package-level functions
func TestEnsureZeroing_AdoptsLiveSameVolumeMember(t *testing.T) {
	partition := newZeroingPartition()
	partition.MDUUID = volumeid.GetMDDeviceUUID(zeroingVolumeID)
	harness := newZeroingHarness(t, partition)
	harness.set(func(h *zeroingHarness) {
		h.holders[partition.Name] = []string{"md127"}
		h.mdDevices = []blkid.DeviceInfo{{Name: "md127", MDUUID: volumeid.GetMDDeviceUUID(zeroingVolumeID)}}
	})
	client := &fakeZeroingClient{volumeCR: newZeroingCR(zeroingSlot(partition, k8s.StateCreating))}

	err := EnsureZeroing(t.Context(), client, zeroingVolumeID, zeroingNodeID, partition)
	if err != nil {
		t.Fatalf("EnsureZeroing() error = %v", err)
	}
	want := []string{"flip:" + partition.PartitionUUID}
	if !slices.Equal(harness.callLog(), want) {
		t.Fatalf("calls = %v, want only the flip (never stop, wipe or zero a live member)", harness.callLog())
	}
	wantUpdates := []string{zeroingUpdate(partition, k8s.StateCreated)}
	if !slices.Equal(client.slotUpdates(), wantUpdates) {
		t.Fatalf("slot updates = %v, want %v", client.slotUpdates(), wantUpdates)
	}
	_, _, running := ZeroingProgress(partition.PartitionUUID)
	if running {
		t.Fatal("an adopted partition must not register a zeroing job")
	}
}

//nolint:paralleltest // gomonkey patches package-level functions
func TestEnsureZeroing_AdoptsWhenHolderIsThisVolumesArray(t *testing.T) {
	// The partition's own superblock read came back blank; its holder's array
	// UUID still proves this volume's array runs on it.
	partition := newZeroingPartition()
	harness := newZeroingHarness(t, partition)
	harness.set(func(h *zeroingHarness) {
		h.holders[partition.Name] = []string{"md127"}
		h.mdDevices = []blkid.DeviceInfo{{Name: "md127", MDUUID: volumeid.GetMDDeviceUUID(zeroingVolumeID)}}
	})
	client := &fakeZeroingClient{volumeCR: newZeroingCR(zeroingSlot(partition, k8s.StateCreating))}

	err := EnsureZeroing(t.Context(), client, zeroingVolumeID, zeroingNodeID, partition)
	if err != nil {
		t.Fatalf("EnsureZeroing() error = %v", err)
	}
	want := []string{"flip:" + partition.PartitionUUID}
	if !slices.Equal(harness.callLog(), want) {
		t.Fatalf("calls = %v, want only the flip (this volume's array must never be stopped)", harness.callLog())
	}
}

//nolint:paralleltest // gomonkey patches package-level functions
func TestEnsureZeroing_AdoptsMountedSlot(t *testing.T) {
	partition := newZeroingPartition()
	harness := newZeroingHarness(t, partition)
	client := &fakeZeroingClient{volumeCR: newZeroingCR(zeroingSlot(partition, k8s.StateSynced))}

	err := EnsureZeroing(t.Context(), client, zeroingVolumeID, zeroingNodeID, partition)
	if err != nil {
		t.Fatalf("EnsureZeroing() error = %v", err)
	}
	want := []string{"flip:" + partition.PartitionUUID}
	if !slices.Equal(harness.callLog(), want) {
		t.Fatalf("calls = %v, want only the flip", harness.callLog())
	}
	if len(client.slotUpdates()) != 0 {
		t.Fatalf("a mounted slot must keep its state, updates = %v", client.slotUpdates())
	}
}

//nolint:paralleltest // gomonkey patches package-level functions
func TestEnsureZeroing_StuckOnResidualSameVolumeSuperblock(t *testing.T) {
	partition := newZeroingPartition()
	partition.MDUUID = volumeid.GetMDDeviceUUID(zeroingVolumeID)
	harness := newZeroingHarness(t, partition)
	client := &fakeZeroingClient{volumeCR: newZeroingCR(zeroingSlot(partition, k8s.StateCreating))}

	err := EnsureZeroing(t.Context(), client, zeroingVolumeID, zeroingNodeID, partition)
	if !errors.Is(err, ErrZeroingRefused) || !strings.Contains(err.Error(), "stuck") {
		t.Fatalf("EnsureZeroing() error = %v, want a stuck ErrZeroingRefused", err)
	}
	if len(harness.callLog()) != 0 || len(client.slotUpdates()) != 0 {
		t.Fatalf("a partition carrying this volume's superblock was touched: calls = %v, updates = %v", harness.callLog(), client.slotUpdates())
	}
}

//nolint:paralleltest // gomonkey patches package-level functions
func TestEnsureZeroing_StopsForeignHolderBeforeWipe(t *testing.T) {
	partition := newZeroingPartition()
	partition.MDUUID = zeroingForeignMDUUID
	harness := newZeroingHarness(t, partition)
	harness.set(func(h *zeroingHarness) {
		h.holders[partition.Name] = []string{"md126"}
		h.mdDevices = []blkid.DeviceInfo{{Name: "md126", MDUUID: zeroingForeignMDUUID}}
	})
	client := &fakeZeroingClient{volumeCR: newZeroingCR(zeroingSlot(partition, k8s.StateCreating))}

	err := EnsureZeroing(t.Context(), client, zeroingVolumeID, zeroingNodeID, partition)
	if err != nil {
		t.Fatalf("EnsureZeroing() error = %v", err)
	}
	waitZeroingIdle(t, partition.PartitionUUID)
	want := []string{
		"stop:md126",
		"wipe:" + partition.Name,
		"open:/dev/" + partition.Name,
		"zero:" + partition.Name,
		"zero-done:" + partition.Name,
		"flip:" + partition.PartitionUUID,
	}
	if !slices.Equal(harness.callLog(), want) {
		t.Fatalf("calls = %v, want %v", harness.callLog(), want)
	}
}

//nolint:paralleltest // gomonkey patches package-level functions
func TestEnsureZeroing_ZeroErrorLeavesCreating(t *testing.T) {
	partition := newZeroingPartition()
	harness := newZeroingHarness(t, partition)
	harness.set(func(h *zeroingHarness) { h.zeroErr = unix.EIO })
	client := &fakeZeroingClient{volumeCR: newZeroingCR(zeroingSlot(partition, k8s.StateCreating))}

	err := EnsureZeroing(t.Context(), client, zeroingVolumeID, zeroingNodeID, partition)
	if err != nil {
		t.Fatalf("EnsureZeroing() error = %v", err)
	}
	waitZeroingIdle(t, partition.PartitionUUID)
	if countCalls(harness.callLog(), "flip:") != 0 || len(client.slotUpdates()) != 0 {
		t.Fatalf("a failed zero was marked ready: calls = %v, updates = %v", harness.callLog(), client.slotUpdates())
	}
	harness.assertClosed(partition)
}

// stampAtEveryStopCheck makes a worker stamp at each of its stop checks
// instead of every zeroingStampInterval, and forgets the partition's stamp
// mark when the test ends.
func stampAtEveryStopCheck(t *testing.T, partition blkid.DeviceInfo) {
	t.Helper()
	original := zeroingStampInterval
	zeroingStampInterval = 0
	t.Cleanup(func() {
		zeroingStampInterval = original
		zeroingJobsMutex.Lock()
		delete(zeroingStampedBytes, partition.PartitionUUID)
		zeroingJobsMutex.Unlock()
	})
}

// TestEnsureZeroing_StampsItsSlotOnlyForNewProgress: the worker's stamp is
// what keeps the volume owner counting a copy that is still being zeroed, so
// it must follow real progress. Three attempts that each fail half way get
// one stamp, for the first time the zero got there; the attempt that then
// gets through adds none for the same half, and forgets the mark.
//
//nolint:paralleltest // gomonkey patches package-level functions
func TestEnsureZeroing_StampsItsSlotOnlyForNewProgress(t *testing.T) {
	partition := newZeroingPartition()
	stampAtEveryStopCheck(t, partition)
	harness := newZeroingHarness(t, partition)
	harness.set(func(h *zeroingHarness) {
		h.zeroChecksStop = true
		h.zeroErr = unix.EIO
	})
	client := &fakeZeroingClient{volumeCR: newZeroingCR(zeroingSlot(partition, k8s.StateCreating))}
	attempt := func() {
		t.Helper()
		err := EnsureZeroing(t.Context(), client, zeroingVolumeID, zeroingNodeID, partition)
		if err != nil {
			t.Fatalf("EnsureZeroing() error = %v", err)
		}
		waitZeroingIdle(t, partition.PartitionUUID)
	}
	wantStamps := []string{zeroingNodeID + " " + partition.PartitionUUID}

	for range 3 {
		attempt()
	}
	if !slices.Equal(client.slotStamps(), wantStamps) {
		t.Fatalf("stamps after three attempts that failed at the same place = %v, want %v", client.slotStamps(), wantStamps)
	}

	harness.set(func(h *zeroingHarness) { h.zeroErr = nil })
	attempt()
	if !slices.Equal(client.slotStamps(), wantStamps) {
		t.Fatalf("stamps after the attempt that got through = %v, want still %v", client.slotStamps(), wantStamps)
	}
	if len(client.slotUpdates()) != 1 {
		t.Fatalf("slot updates = %v, want the promotion", client.slotUpdates())
	}
	zeroingJobsMutex.Lock()
	_, marked := zeroingStampedBytes[partition.PartitionUUID]
	zeroingJobsMutex.Unlock()
	if marked {
		t.Fatal("a zeroed partition kept its stamp mark")
	}
}

// slowZeroingClient answers after delay, as the API client does when many pods
// and partitions of the node share its request limit.
type slowZeroingClient struct {
	*fakeZeroingClient

	delay time.Duration
}

func (c *slowZeroingClient) GetVolume(ctx context.Context, name string) (*meshstorv1.MeshStorVolume, error) {
	time.Sleep(c.delay)

	return c.fakeZeroingClient.GetVolume(ctx, name)
}

func (c *slowZeroingClient) StampVolumeCreatingPartition(ctx context.Context, name string, nodeID string, partitionUUID string) (bool, error) {
	time.Sleep(c.delay)

	return c.fakeZeroingClient.StampVolumeCreatingPartition(ctx, name, nodeID, partitionUUID)
}

// TestEnsureZeroing_ZeroesBetweenSlowStopChecks: a stop check or a stamp that
// takes longer than zeroingStopCheckInterval must not make the next chunk check
// again. The zero would then write one chunk per API request, hours for what the
// drive does in seconds, and its waiting partitions would keep the API slow.
//
//nolint:paralleltest // gomonkey patches package-level functions
func TestEnsureZeroing_ZeroesBetweenSlowStopChecks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const chunks, chunkTime = 4000, 25 * time.Millisecond // 100 s for the drive alone
		partition := newZeroingPartition()
		newZeroingHarness(t, partition)
		patches := gomonkey.ApplyFunc(goparted.ZeroPartitionBody, func(_ context.Context, _ *os.File, _ uint64, _ uint64, keepGoing func(uint64) bool) error {
			for chunk := range uint64(chunks) {
				if !keepGoing(chunk + 1) {
					return goparted.ErrZeroingStopped
				}
				time.Sleep(chunkTime)
			}

			return nil
		})
		t.Cleanup(patches.Reset)
		client := &slowZeroingClient{fakeZeroingClient: &fakeZeroingClient{volumeCR: newZeroingCR(zeroingSlot(partition, k8s.StateCreating))}, delay: 4 * zeroingStopCheckInterval}

		startTime := time.Now()
		err := EnsureZeroing(t.Context(), client, zeroingVolumeID, zeroingNodeID, partition)
		if err != nil {
			t.Fatalf("EnsureZeroing() error = %v", err)
		}
		zeroingJobsMutex.Lock()
		job := zeroingJobs[partition.PartitionUUID]
		zeroingJobsMutex.Unlock()
		<-job.done

		// At most one check and one stamp for each interval of zeroing.
		intervals := int(chunks*chunkTime/zeroingStopCheckInterval) + 2
		limit := chunks*chunkTime + time.Duration(2*intervals)*client.delay
		if time.Since(startTime) > limit {
			t.Fatalf("the zero took %s, want at most %s", time.Since(startTime), limit)
		}
		if len(client.slotUpdates()) != 1 {
			t.Fatalf("slot updates = %v, want the promotion", client.slotUpdates())
		}
	})
}

// TestEnsureZeroing_AFailedStampDoesNotStopTheZero: the stamp is best effort,
// and one that was not written must be tried again at the same progress.
//
//nolint:paralleltest // gomonkey patches package-level functions
func TestEnsureZeroing_AFailedStampDoesNotStopTheZero(t *testing.T) {
	partition := newZeroingPartition()
	stampAtEveryStopCheck(t, partition)
	harness := newZeroingHarness(t, partition)
	harness.set(func(h *zeroingHarness) { h.zeroChecksStop = true })
	client := &fakeZeroingClient{volumeCR: newZeroingCR(zeroingSlot(partition, k8s.StateCreating)), stampErr: errZeroingFake}

	err := EnsureZeroing(t.Context(), client, zeroingVolumeID, zeroingNodeID, partition)
	if err != nil {
		t.Fatalf("EnsureZeroing() error = %v", err)
	}
	waitZeroingIdle(t, partition.PartitionUUID)
	if len(client.slotUpdates()) != 1 {
		t.Fatalf("slot updates = %v, want the promotion: a failed stamp must not stop the zeroing", client.slotUpdates())
	}

	zeroingJobsMutex.Lock()
	zeroingStampedBytes[partition.PartitionUUID] = 1
	zeroingJobsMutex.Unlock()
	stampZeroingProgress(t.Context(), client, zeroingVolumeID, zeroingNodeID, partition.PartitionUUID, 2, nil)
	zeroingJobsMutex.Lock()
	mark := zeroingStampedBytes[partition.PartitionUUID]
	zeroingJobsMutex.Unlock()
	if mark != 1 {
		t.Fatalf("stamp mark = %d after a stamp that was not written, want it left at 1", mark)
	}
}

//nolint:paralleltest // gomonkey patches package-level functions
func TestEnsureZeroing_NoFlipWhenDeletedAfterLastChunk(t *testing.T) {
	partition := newZeroingPartition()
	harness := newZeroingHarness(t, partition)
	client := &fakeZeroingClient{volumeCR: newZeroingCR(zeroingSlot(partition, k8s.StateCreating))}
	harness.set(func(h *zeroingHarness) {
		h.onZero = func(_ string) { client.setSlotState(partition.PartitionUUID, k8s.StateDeleting) }
	})

	err := EnsureZeroing(t.Context(), client, zeroingVolumeID, zeroingNodeID, partition)
	if err != nil {
		t.Fatalf("EnsureZeroing() error = %v", err)
	}
	waitZeroingIdle(t, partition.PartitionUUID)
	if countCalls(harness.callLog(), "flip:") != 0 || len(client.slotUpdates()) != 0 {
		t.Fatalf("a deleted slot's partition was marked ready: calls = %v, updates = %v", harness.callLog(), client.slotUpdates())
	}
	harness.assertClosed(partition)
}

// TestEnsureZeroing_StopsWhenSlotMovesPastNew: past the new slot states the
// exporter exports a CREATING partition, so a running zero whose slot moves
// to Missing stops at its next check, like the gate that refuses to start
// one, and the partition is never marked ready.
//
//nolint:paralleltest // gomonkey patches package-level functions
func TestEnsureZeroing_StopsWhenSlotMovesPastNew(t *testing.T) {
	partition := newZeroingPartition()
	harness := newZeroingHarness(t, partition)
	client := &fakeZeroingClient{volumeCR: newZeroingCR(zeroingSlot(partition, k8s.StateCreating))}
	harness.set(func(h *zeroingHarness) {
		h.zeroChecksStop = true
		h.onZero = func(_ string) { client.setSlotState(partition.PartitionUUID, k8s.StateMissing) }
	})

	err := EnsureZeroing(t.Context(), client, zeroingVolumeID, zeroingNodeID, partition)
	if err != nil {
		t.Fatalf("EnsureZeroing() error = %v", err)
	}
	waitZeroingIdle(t, partition.PartitionUUID)

	want := []string{
		"wipe:" + partition.Name,
		"open:/dev/" + partition.Name,
		"zero:" + partition.Name,
		"zero-stopped:" + partition.Name,
	}
	if !slices.Equal(harness.callLog(), want) {
		t.Fatalf("calls = %v, want %v", harness.callLog(), want)
	}
	if len(client.slotUpdates()) != 0 {
		t.Fatalf("a stopped job wrote its slot: updates = %v", client.slotUpdates())
	}
	harness.assertClosed(partition)
}

//nolint:paralleltest // gomonkey patches package-level functions
func TestEnsureZeroing_FlipRefusalLeavesPartition(t *testing.T) {
	partition := newZeroingPartition()
	harness := newZeroingHarness(t, partition)
	harness.set(func(h *zeroingHarness) { h.flipErr = goparted.ErrPartitionChanged })
	client := &fakeZeroingClient{volumeCR: newZeroingCR(zeroingSlot(partition, k8s.StateCreating))}

	err := EnsureZeroing(t.Context(), client, zeroingVolumeID, zeroingNodeID, partition)
	if err != nil {
		t.Fatalf("EnsureZeroing() error = %v", err)
	}
	waitZeroingIdle(t, partition.PartitionUUID)
	if countCalls(harness.callLog(), "flip:") != 1 || len(client.slotUpdates()) != 0 {
		t.Fatalf("a refused flip must not promote: calls = %v, updates = %v", harness.callLog(), client.slotUpdates())
	}
	harness.assertClosed(partition)
}

//nolint:paralleltest,funlen // gomonkey patches package-level functions; one row per gate
func TestEnsureZeroing_RefusesUnsafePreparation(t *testing.T) {
	tests := []struct {
		name    string
		setup   func(partition *blkid.DeviceInfo, harness *zeroingHarness, client *fakeZeroingClient)
		wantLog func(partition blkid.DeviceInfo) []string
	}{
		{
			name:  "unknown size",
			setup: func(partition *blkid.DeviceInfo, _ *zeroingHarness, _ *fakeZeroingClient) { partition.Size = 0 },
		},
		{
			name: "volume CR unreadable",
			setup: func(_ *blkid.DeviceInfo, _ *zeroingHarness, client *fakeZeroingClient) {
				client.getErr = status.Error(codes.Unavailable, "x")
			},
		},
		{
			name: "volume CR gone",
			setup: func(_ *blkid.DeviceInfo, _ *zeroingHarness, client *fakeZeroingClient) {
				client.getErr = status.Error(codes.NotFound, "x")
			},
		},
		{
			name: "slot being deleted",
			setup: func(partition *blkid.DeviceInfo, _ *zeroingHarness, client *fakeZeroingClient) {
				client.volumeCR = newZeroingCR(zeroingSlot(*partition, k8s.StateDeleting))
			},
		},
		{
			name: "volume being deleted",
			setup: func(_ *blkid.DeviceInfo, _ *zeroingHarness, client *fakeZeroingClient) {
				client.volumeCR.Status.Phase = k8s.PhaseDeleting
			},
		},
		{
			// Past the new slot states the exporter exports a CREATING
			// partition, so the zero writes would race the owner's recovery.
			name: "missing slot",
			setup: func(partition *blkid.DeviceInfo, _ *zeroingHarness, client *fakeZeroingClient) {
				client.volumeCR = newZeroingCR(zeroingSlot(*partition, k8s.StateMissing))
			},
		},
		{
			name: "replacing slot",
			setup: func(partition *blkid.DeviceInfo, _ *zeroingHarness, client *fakeZeroingClient) {
				client.volumeCR = newZeroingCR(zeroingSlot(*partition, k8s.StateReplacing))
			},
		},
		{
			name: "missing slot with a foreign holder is not stopped",
			setup: func(partition *blkid.DeviceInfo, harness *zeroingHarness, client *fakeZeroingClient) {
				partition.MDUUID = zeroingForeignMDUUID
				harness.holders[partition.Name] = []string{"md126"}
				harness.mdDevices = []blkid.DeviceInfo{{Name: "md126", MDUUID: zeroingForeignMDUUID}}
				client.volumeCR = newZeroingCR(zeroingSlot(*partition, k8s.StateMissing))
			},
		},
		{
			name: "holder array UUID unreadable",
			setup: func(partition *blkid.DeviceInfo, harness *zeroingHarness, _ *fakeZeroingClient) {
				harness.holders[partition.Name] = []string{"md126"}
			},
		},
		{
			name: "blank superblock read not certified",
			setup: func(_ *blkid.DeviceInfo, harness *zeroingHarness, _ *fakeZeroingClient) {
				harness.examineErr = blkid.ErrSuperblockUnreadable
			},
		},
		{
			name: "blank superblock read contradicted by mdadm",
			setup: func(_ *blkid.DeviceInfo, harness *zeroingHarness, _ *fakeZeroingClient) {
				harness.superblock = blkid.MDSuperblock{Events: 5}
			},
		},
		{
			name: "foreign holder does not stop",
			setup: func(partition *blkid.DeviceInfo, harness *zeroingHarness, _ *fakeZeroingClient) {
				partition.MDUUID = zeroingForeignMDUUID
				harness.holders[partition.Name] = []string{"md126"}
				harness.mdDevices = []blkid.DeviceInfo{{Name: "md126", MDUUID: zeroingForeignMDUUID}}
				harness.stopErr = errZeroingFake
			},
			wantLog: func(_ blkid.DeviceInfo) []string { return []string{"stop:md126"} },
		},
		{
			name: "still held after the exclusive open",
			setup: func(partition *blkid.DeviceInfo, harness *zeroingHarness, _ *fakeZeroingClient) {
				harness.holders[partition.Name] = []string{"dm-0"}
			},
			wantLog: func(partition blkid.DeviceInfo) []string {
				return []string{"wipe:" + partition.Name, "open:/dev/" + partition.Name}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			partition := newZeroingPartition()
			client := &fakeZeroingClient{volumeCR: newZeroingCR(zeroingSlot(partition, k8s.StateCreating))}
			harness := newZeroingHarness(t, partition)
			// No worker runs yet, so the setup may write the fixtures directly.
			tt.setup(&partition, harness, client)
			harness.set(func(h *zeroingHarness) { h.partitions = []blkid.DeviceInfo{partition} })

			err := EnsureZeroing(t.Context(), client, zeroingVolumeID, zeroingNodeID, partition)
			if !errors.Is(err, ErrZeroingRefused) {
				t.Fatalf("EnsureZeroing() error = %v, want ErrZeroingRefused", err)
			}
			var wantLog []string
			if tt.wantLog != nil {
				wantLog = tt.wantLog(partition)
			}
			if !slices.Equal(harness.callLog(), wantLog) {
				t.Fatalf("calls = %v, want %v", harness.callLog(), wantLog)
			}
			_, _, running := ZeroingProgress(partition.PartitionUUID)
			if running {
				t.Fatal("a refused partition must not register a job")
			}
		})
	}
}

//nolint:paralleltest // shares the package-level job registry with the gomonkey tests
func TestZeroingStopCheck_IgnoresTransientAPIError(t *testing.T) {
	partition := newZeroingPartition()
	deletingVolume := newZeroingCR(zeroingSlot(partition, k8s.StateCreating))
	deletingVolume.Status.Phase = k8s.PhaseDeleting
	tests := []struct {
		name   string
		client *fakeZeroingClient
		want   bool
	}{
		{name: "API unavailable", client: &fakeZeroingClient{getErr: status.Error(codes.Unavailable, "x")}, want: false},
		{name: "volume CR gone", client: &fakeZeroingClient{getErr: status.Error(codes.NotFound, "x")}, want: true},
		{name: "volume deleting", client: &fakeZeroingClient{volumeCR: deletingVolume}, want: true},
		{name: "slot deleting", client: &fakeZeroingClient{volumeCR: newZeroingCR(zeroingSlot(partition, k8s.StateDeleting))}, want: true},
		{name: "slot creating", client: &fakeZeroingClient{volumeCR: newZeroingCR(zeroingSlot(partition, k8s.StateCreating))}, want: false},
		{name: "slot created", client: &fakeZeroingClient{volumeCR: newZeroingCR(zeroingSlot(partition, k8s.StateCreated))}, want: false},
		{name: "no slot yet", client: &fakeZeroingClient{volumeCR: newZeroingCR()}, want: false},
		// Past the new states the exporter may export the partition.
		{name: "slot missing", client: &fakeZeroingClient{volumeCR: newZeroingCR(zeroingSlot(partition, k8s.StateMissing))}, want: true},
		{name: "slot replacing", client: &fakeZeroingClient{volumeCR: newZeroingCR(zeroingSlot(partition, k8s.StateReplacing))}, want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := zeroingShouldStop(t.Context(), tt.client, zeroingVolumeID, partition.PartitionUUID)
			if got != tt.want {
				t.Fatalf("zeroingShouldStop() = %v, want %v", got, tt.want)
			}
		})
	}
}

//nolint:paralleltest // shares the package-level job registry with the gomonkey tests
func TestPromoteZeroedPartition_OnlyFromCreating(t *testing.T) {
	partition := newZeroingPartition()
	other := newZeroingPartition()
	tests := []struct {
		name        string
		client      *fakeZeroingClient
		wantUpdates []string
	}{
		{name: "creating", client: &fakeZeroingClient{volumeCR: newZeroingCR(zeroingSlot(partition, k8s.StateCreating))}, wantUpdates: []string{zeroingUpdate(partition, k8s.StateCreated)}},
		{name: "deleting", client: &fakeZeroingClient{volumeCR: newZeroingCR(zeroingSlot(partition, k8s.StateDeleting))}},
		{name: "synced", client: &fakeZeroingClient{volumeCR: newZeroingCR(zeroingSlot(partition, k8s.StateSynced))}},
		{name: "absent", client: &fakeZeroingClient{volumeCR: newZeroingCR(zeroingSlot(other, k8s.StateCreating))}},
		{name: "volume CR gone", client: &fakeZeroingClient{getErr: status.Error(codes.NotFound, "x")}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := PromoteZeroedPartition(t.Context(), tt.client, zeroingVolumeID, zeroingNodeID, partition)
			if err != nil {
				t.Fatalf("PromoteZeroedPartition() error = %v", err)
			}
			if !slices.Equal(tt.client.slotUpdates(), tt.wantUpdates) {
				t.Fatalf("slot updates = %v, want %v", tt.client.slotUpdates(), tt.wantUpdates)
			}
		})
	}
}

func TestIsPartitionStillNew(t *testing.T) {
	t.Parallel()

	partition := newZeroingPartition()
	tests := []struct {
		name  string
		slots []meshstorv1.MeshStorVolumePartition
		want  bool
	}{
		{name: "no slot yet", want: true},
		{name: "only an empty Requested slot", slots: []meshstorv1.MeshStorVolumePartition{{NodeID: zeroingNodeID, State: k8s.StateRequested}}, want: true},
		{name: "creating", slots: []meshstorv1.MeshStorVolumePartition{zeroingSlot(partition, k8s.StateCreating)}, want: true},
		{name: "created", slots: []meshstorv1.MeshStorVolumePartition{zeroingSlot(partition, k8s.StateCreated)}, want: true},
		{name: "another partition's later slot", slots: []meshstorv1.MeshStorVolumePartition{zeroingSlot(newZeroingPartition(), k8s.StateSynced)}, want: true},
		{name: "missing", slots: []meshstorv1.MeshStorVolumePartition{zeroingSlot(partition, k8s.StateMissing)}},
		{name: "replacing", slots: []meshstorv1.MeshStorVolumePartition{zeroingSlot(partition, k8s.StateReplacing)}},
		{name: "synced", slots: []meshstorv1.MeshStorVolumePartition{zeroingSlot(partition, k8s.StateSynced)}},
		{name: "deleting", slots: []meshstorv1.MeshStorVolumePartition{zeroingSlot(partition, k8s.StateDeleting)}},
		{name: "created beside a later duplicate", slots: []meshstorv1.MeshStorVolumePartition{zeroingSlot(partition, k8s.StateCreated), zeroingSlot(partition, k8s.StateSynced)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := IsPartitionStillNew(tt.slots, partition.PartitionUUID)
			if got != tt.want {
				t.Fatalf("IsPartitionStillNew() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestHasCreatingPartition(t *testing.T) {
	t.Parallel()

	partition := newZeroingPartition()
	otherNodeSlot := zeroingSlot(partition, k8s.StateCreating)
	otherNodeSlot.NodeID = "node-other"
	tests := []struct {
		name     string
		volumeCR *meshstorv1.MeshStorVolume
		want     bool
	}{
		{name: "creating", volumeCR: newZeroingCR(zeroingSlot(partition, k8s.StateCreating)), want: true},
		{name: "created", volumeCR: newZeroingCR(zeroingSlot(partition, k8s.StateCreated))},
		{name: "deleting", volumeCR: newZeroingCR(zeroingSlot(partition, k8s.StateDeleting))},
		{name: "another node's slot", volumeCR: newZeroingCR(otherNodeSlot)},
		{name: "another partition's slot", volumeCR: newZeroingCR(zeroingSlot(newZeroingPartition(), k8s.StateCreating))},
		{name: "no slots", volumeCR: newZeroingCR()},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := HasCreatingPartition(tt.volumeCR, zeroingNodeID, partition.PartitionUUID)
			if got != tt.want {
				t.Fatalf("HasCreatingPartition() = %v, want %v", got, tt.want)
			}
		})
	}
}

//nolint:paralleltest // gomonkey patches package-level functions
func TestZeroLocalPartitions_StartsTheWorkerAndReadsAgain(t *testing.T) {
	t.Run("returns while the worker zeroes", func(t *testing.T) {
		partition := newZeroingPartition()
		harness := newZeroingHarness(t, partition)
		client := &fakeZeroingClient{volumeCR: newZeroingCR(zeroingSlot(partition, k8s.StateCreating))}
		harness.blockZero(partition)

		got := ZeroLocalPartitions(t.Context(), client, zeroingVolumeID, zeroingNodeID, []blkid.DeviceInfo{partition})
		if len(got) != 1 || !got[0].IsCreating() {
			t.Fatalf("ZeroLocalPartitions() = %+v, want the entry still CREATING", got)
		}
		harness.waitForCall("zero:" + partition.Name)
		_, _, running := ZeroingProgress(partition.PartitionUUID)
		if !running {
			t.Fatal("no worker registered for the CREATING partition")
		}

		harness.releaseZero(partition)
		waitZeroingIdle(t, partition.PartitionUUID)
	})
	t.Run("an adopted partition comes back ready", func(t *testing.T) {
		partition := newZeroingPartition()
		newZeroingHarness(t, partition)
		client := &fakeZeroingClient{volumeCR: newZeroingCR(zeroingSlot(partition, k8s.StateSynced))}

		got := ZeroLocalPartitions(t.Context(), client, zeroingVolumeID, zeroingNodeID, []blkid.DeviceInfo{partition})
		if len(got) != 1 || got[0].PartitionType != zeroingLinuxRAIDType {
			t.Fatalf("ZeroLocalPartitions() = %+v, want the adopted partition read ready", got)
		}
	})
}

//nolint:paralleltest // gomonkey patches package-level functions
func TestRefreshLocalPartitions(t *testing.T) {
	ready := blkid.DeviceInfo{Name: "nvme1n1p1", ParentName: "nvme1n1", PartitionUUID: "77777702-0000-437d-a954-8235423f6c49", PartitionType: zeroingLinuxRAIDType}
	t.Run("a partition zeroed since it was read comes back ready", func(t *testing.T) {
		partition := newZeroingPartition()
		harness := newZeroingHarness(t, partition)
		harness.set(func(h *zeroingHarness) { h.partitions[0].PartitionType = zeroingLinuxRAIDType })

		got := RefreshLocalPartitions(t.Context(), []blkid.DeviceInfo{ready, partition})
		if len(got) != 2 || got[0].PartitionUUID != ready.PartitionUUID || got[1].PartitionUUID != partition.PartitionUUID {
			t.Fatalf("RefreshLocalPartitions() = %+v, want both entries in order", got)
		}
		if got[1].PartitionType != zeroingLinuxRAIDType {
			t.Fatalf("RefreshLocalPartitions() entry type = %q, want the fresh Linux RAID read", got[1].PartitionType)
		}
		if harness.scanCount() != 1 {
			t.Fatalf("scans = %d, want one, of the drive that holds the CREATING partition", harness.scanCount())
		}
	})
	t.Run("an unknown read keeps the CREATING entry", func(t *testing.T) {
		partition := newZeroingPartition()
		harness := newZeroingHarness(t, partition)
		harness.set(func(h *zeroingHarness) { h.partitions[0].PartitionType = "" })

		got := RefreshLocalPartitions(t.Context(), []blkid.DeviceInfo{partition})
		if len(got) != 1 || !got[0].IsCreating() {
			t.Fatalf("RefreshLocalPartitions() = %+v, want the entry still CREATING", got)
		}
	})
	t.Run("nothing CREATING reads nothing", func(t *testing.T) {
		harness := newZeroingHarness(t)

		got := RefreshLocalPartitions(t.Context(), []blkid.DeviceInfo{ready})
		if len(got) != 1 || got[0].PartitionType != zeroingLinuxRAIDType {
			t.Fatalf("RefreshLocalPartitions() = %+v, want the ready entry as it was", got)
		}
		if harness.scanCount() != 0 {
			t.Fatalf("scans = %d, want none", harness.scanCount())
		}
	})
}

//nolint:paralleltest // gomonkey patches package-level functions
func TestStopZeroing_CancelsRunningJobAndSkipsFlip(t *testing.T) {
	partition := newZeroingPartition()
	harness := newZeroingHarness(t, partition)
	// Like the real ZeroPartitionBody between chunks: return ctx.Err() on cancel.
	harness.set(func(h *zeroingHarness) {
		h.zeroAwaitsCancel = true
		h.zeroErr = context.Canceled
	})
	client := &fakeZeroingClient{volumeCR: newZeroingCR(zeroingSlot(partition, k8s.StateCreating))}

	err := EnsureZeroing(t.Context(), client, zeroingVolumeID, zeroingNodeID, partition)
	if err != nil {
		t.Fatalf("EnsureZeroing() error = %v", err)
	}
	harness.waitForCall("zero:" + partition.Name)

	StopZeroing(zeroingCallTimeout)

	_, _, running := ZeroingProgress(partition.PartitionUUID)
	if running {
		t.Fatal("StopZeroing returned while the job was still registered")
	}
	if countCalls(harness.callLog(), "flip") != 0 || len(client.slotUpdates()) != 0 {
		t.Fatalf("a cancelled job reached the flip: calls = %v, updates = %v", harness.callLog(), client.slotUpdates())
	}
	harness.assertClosed(partition)
}

//nolint:paralleltest // gomonkey patches package-level functions
func TestStopZeroing_FlipGetsTheCancelledContext(t *testing.T) {
	// The last chunk returns just as the driver stops: the flip must get the
	// worker's cancelled context, which the real flip checks under the device
	// lock before any write.
	partition := newZeroingPartition()
	harness := newZeroingHarness(t, partition)
	harness.set(func(h *zeroingHarness) { h.zeroAwaitsCancel = true })
	client := &fakeZeroingClient{volumeCR: newZeroingCR(zeroingSlot(partition, k8s.StateCreating))}

	err := EnsureZeroing(t.Context(), client, zeroingVolumeID, zeroingNodeID, partition)
	if err != nil {
		t.Fatalf("EnsureZeroing() error = %v", err)
	}
	harness.waitForCall("zero:" + partition.Name)

	StopZeroing(zeroingCallTimeout)

	want := []string{
		"wipe:" + partition.Name,
		"open:/dev/" + partition.Name,
		"zero:" + partition.Name,
		"zero-done:" + partition.Name,
		"flip-cancelled:" + partition.PartitionUUID,
	}
	if !slices.Equal(harness.callLog(), want) {
		t.Fatalf("calls = %v, want %v", harness.callLog(), want)
	}
	if len(client.slotUpdates()) != 0 {
		t.Fatalf("a cancelled job promoted its slot: updates = %v", client.slotUpdates())
	}
	harness.assertClosed(partition)
}

//nolint:paralleltest // gomonkey patches package-level functions
func TestStopZeroing_ReturnsAtDeadline(t *testing.T) {
	partition := newZeroingPartition()
	harness := newZeroingHarness(t, partition)
	// A chunk stuck in the kernel does not see the cancel.
	harness.blockZero(partition)
	client := &fakeZeroingClient{volumeCR: newZeroingCR(zeroingSlot(partition, k8s.StateCreating))}

	err := EnsureZeroing(t.Context(), client, zeroingVolumeID, zeroingNodeID, partition)
	if err != nil {
		t.Fatalf("EnsureZeroing() error = %v", err)
	}
	harness.waitForCall("zero:" + partition.Name)

	startTime := time.Now()
	StopZeroing(50 * time.Millisecond)
	elapsed := time.Since(startTime)
	if elapsed < 50*time.Millisecond || elapsed > 500*time.Millisecond {
		t.Fatalf("StopZeroing(50ms) returned after %s", elapsed)
	}
	_, _, running := ZeroingProgress(partition.PartitionUUID)
	if !running {
		t.Fatal("the stuck job must still be registered at the deadline")
	}

	harness.releaseZero(partition)
	waitZeroingIdle(t, partition.PartitionUUID)
	if countCalls(harness.callLog(), "flip:") != 0 || len(client.slotUpdates()) != 0 {
		t.Fatalf("a job cancelled at stop flipped later: calls = %v, updates = %v", harness.callLog(), client.slotUpdates())
	}
}

//nolint:funlen,maintidx // table-driven test
func TestPendingZeroingMembers(t *testing.T) {
	t.Parallel()

	const (
		remoteNodeID        = "node-remote"
		remotePartitionUUID = "77777701-ffff-437d-a954-8235423f6c49"
		justNow             = 10 * time.Second
		pastTheWait         = 91 * time.Second
		longAgo             = 2 * time.Minute
	)
	now := time.Now()
	ready := newZeroingPartition()
	ready.PartitionType = zeroingLinuxRAIDType
	secondReady := newZeroingPartition()
	secondReady.PartitionType = zeroingLinuxRAIDType
	creating := newZeroingPartition()
	connectedRemote := []blkid.DeviceInfo{{Name: "nvme9n1", PartitionUUID: remotePartitionUUID}}
	// localSlot is this node's slot of partition, last written age ago; an
	// age of 0 leaves it without a stamp.
	localSlot := func(partition blkid.DeviceInfo, state string, age time.Duration) meshstorv1.MeshStorVolumePartition {
		slot := zeroingSlot(partition, state)
		if age > 0 {
			slot.UpdatedAt = &metav1.Time{Time: now.Add(-age)}
		}

		return slot
	}
	// remoteSlot is the remote node's slot, last written age ago. A Requested
	// slot has no partition yet.
	remoteSlot := func(state string, age time.Duration) meshstorv1.MeshStorVolumePartition {
		slot := meshstorv1.MeshStorVolumePartition{NodeID: remoteNodeID, NVMEoFNamespaceID: 2, State: state}
		if state != k8s.StateRequested {
			slot.PartitionUUID = remotePartitionUUID
		}
		if age > 0 {
			slot.UpdatedAt = &metav1.Time{Time: now.Add(-age)}
		}

		return slot
	}
	readyNodes := map[string]nodeinfo.NodeInfo{
		zeroingNodeID: {NodeID: zeroingNodeID, Ready: true},
		remoteNodeID:  {NodeID: remoteNodeID, Ready: true},
	}
	notReadyNodes := map[string]nodeinfo.NodeInfo{
		zeroingNodeID: {NodeID: zeroingNodeID, Ready: true},
		remoteNodeID:  {NodeID: remoteNodeID},
	}
	tests := []struct {
		name            string
		localPartitions []blkid.DeviceInfo
		slots           []meshstorv1.MeshStorVolumePartition
		connected       []blkid.DeviceInfo
		nodes           map[string]nodeinfo.NodeInfo
		formatted       bool
		want            int
	}{
		{
			name:            "local partition CREATING",
			localPartitions: []blkid.DeviceInfo{creating},
			slots:           []meshstorv1.MeshStorVolumePartition{localSlot(creating, k8s.StateCreating, justNow), remoteSlot(k8s.StateCreated, time.Minute)},
			connected:       connectedRemote,
			nodes:           readyNodes,
			want:            1,
		},
		{
			name:            "local partition CREATING and a remote copy still zeroing",
			localPartitions: []blkid.DeviceInfo{creating},
			slots:           []meshstorv1.MeshStorVolumePartition{localSlot(creating, k8s.StateCreating, justNow), remoteSlot(k8s.StateCreating, justNow)},
			nodes:           readyNodes,
			want:            2,
		},
		{
			name:            "remote copy still zeroing, local copy zeroed 10 s ago",
			localPartitions: []blkid.DeviceInfo{ready},
			slots:           []meshstorv1.MeshStorVolumePartition{localSlot(ready, k8s.StateCreated, justNow), remoteSlot(k8s.StateCreating, justNow)},
			nodes:           readyNodes,
			want:            1,
		},
		{
			name:            "remote copy still zeroing, local copy zeroed 91 s ago",
			localPartitions: []blkid.DeviceInfo{ready},
			slots:           []meshstorv1.MeshStorVolumePartition{localSlot(ready, k8s.StateCreated, pastTheWait), remoteSlot(k8s.StateCreating, justNow)},
			nodes:           readyNodes,
			want:            0,
		},
		{
			name:            "remote copy still zeroing that its node stopped stamping",
			localPartitions: []blkid.DeviceInfo{ready},
			slots: []meshstorv1.MeshStorVolumePartition{
				localSlot(ready, k8s.StateCreated, justNow),
				remoteSlot(k8s.StateCreating, k8s.MemberRequestedTimeoutDefaultValue*time.Second+time.Minute),
			},
			nodes: readyNodes,
			want:  0,
		},
		{
			name:            "remote copy still zeroing on a NotReady node",
			localPartitions: []blkid.DeviceInfo{ready},
			slots:           []meshstorv1.MeshStorVolumePartition{localSlot(ready, k8s.StateCreated, justNow), remoteSlot(k8s.StateCreating, justNow)},
			nodes:           notReadyNodes,
			want:            0,
		},
		{
			name:            "remote copy zeroed but not connected, local copy zeroed 10 s ago",
			localPartitions: []blkid.DeviceInfo{ready},
			slots:           []meshstorv1.MeshStorVolumePartition{localSlot(ready, k8s.StateCreated, justNow), remoteSlot(k8s.StateCreated, justNow)},
			nodes:           readyNodes,
			want:            1,
		},
		{
			name:            "remote copy zeroed and connected, local copy zeroed 10 s ago",
			localPartitions: []blkid.DeviceInfo{ready},
			slots:           []meshstorv1.MeshStorVolumePartition{localSlot(ready, k8s.StateCreated, justNow), remoteSlot(k8s.StateCreated, justNow)},
			connected:       connectedRemote,
			nodes:           readyNodes,
			want:            0,
		},
		{
			name:            "remote copy zeroed but not connected, local copy zeroed 91 s ago",
			localPartitions: []blkid.DeviceInfo{ready},
			slots:           []meshstorv1.MeshStorVolumePartition{localSlot(ready, k8s.StateCreated, pastTheWait), remoteSlot(k8s.StateCreated, justNow)},
			nodes:           readyNodes,
			want:            0,
		},
		{
			name:            "remote slot Requested 10 s ago, local copy zeroed two minutes ago",
			localPartitions: []blkid.DeviceInfo{ready},
			slots:           []meshstorv1.MeshStorVolumePartition{localSlot(ready, k8s.StateCreated, longAgo), remoteSlot(k8s.StateRequested, justNow)},
			nodes:           readyNodes,
			want:            1,
		},
		{
			name:            "a connected partition whose UUID could not be read stands for no Requested slot",
			localPartitions: []blkid.DeviceInfo{ready},
			slots:           []meshstorv1.MeshStorVolumePartition{localSlot(ready, k8s.StateCreated, longAgo), remoteSlot(k8s.StateRequested, justNow)},
			connected:       []blkid.DeviceInfo{{Name: "nvme9n1"}},
			nodes:           readyNodes,
			want:            1,
		},
		{
			name:            "remote slot Requested 91 s ago, local copy zeroed 10 s ago",
			localPartitions: []blkid.DeviceInfo{ready},
			slots:           []meshstorv1.MeshStorVolumePartition{localSlot(ready, k8s.StateCreated, justNow), remoteSlot(k8s.StateRequested, pastTheWait)},
			nodes:           readyNodes,
			want:            1,
		},
		{
			name:            "remote slot Requested 91 s ago, local copy zeroed two minutes ago",
			localPartitions: []blkid.DeviceInfo{ready},
			slots:           []meshstorv1.MeshStorVolumePartition{localSlot(ready, k8s.StateCreated, longAgo), remoteSlot(k8s.StateRequested, pastTheWait)},
			nodes:           readyNodes,
			want:            0,
		},
		{
			name:            "remote slot Requested 10 s ago on a NotReady node",
			localPartitions: []blkid.DeviceInfo{ready},
			slots:           []meshstorv1.MeshStorVolumePartition{localSlot(ready, k8s.StateCreated, longAgo), remoteSlot(k8s.StateRequested, justNow)},
			nodes:           notReadyNodes,
			want:            0,
		},
		{
			name:            "remote slot Requested with no UpdatedAt",
			localPartitions: []blkid.DeviceInfo{ready},
			slots:           []meshstorv1.MeshStorVolumePartition{localSlot(ready, k8s.StateCreated, longAgo), remoteSlot(k8s.StateRequested, 0)},
			nodes:           readyNodes,
			want:            0,
		},
		{
			name:            "remote slot Replacing",
			localPartitions: []blkid.DeviceInfo{ready},
			slots:           []meshstorv1.MeshStorVolumePartition{localSlot(ready, k8s.StateCreated, justNow), remoteSlot(k8s.StateReplacing, time.Minute)},
			nodes:           readyNodes,
			want:            0,
		},
		{
			name:            "this node's Creating slot is judged by its media",
			localPartitions: []blkid.DeviceInfo{ready},
			slots:           []meshstorv1.MeshStorVolumePartition{localSlot(ready, k8s.StateCreating, justNow), remoteSlot(k8s.StateCreated, time.Minute)},
			connected:       connectedRemote,
			nodes:           readyNodes,
			want:            0,
		},
		{
			name:            "this node's slot still Creating over zeroed media: the copy was zeroed just now",
			localPartitions: []blkid.DeviceInfo{ready},
			slots:           []meshstorv1.MeshStorVolumePartition{localSlot(ready, k8s.StateCreating, longAgo), remoteSlot(k8s.StateCreating, justNow)},
			nodes:           readyNodes,
			want:            1,
		},
		{
			name:            "this node's Created slot without a stamp gives no time to count from",
			localPartitions: []blkid.DeviceInfo{ready},
			slots:           []meshstorv1.MeshStorVolumePartition{localSlot(ready, k8s.StateCreated, 0), remoteSlot(k8s.StateCreating, justNow)},
			nodes:           readyNodes,
			want:            0,
		},
		{
			name:            "two columns: the local copy is zeroed when its last partition is",
			localPartitions: []blkid.DeviceInfo{ready, secondReady},
			slots: []meshstorv1.MeshStorVolumePartition{
				localSlot(ready, k8s.StateCreated, pastTheWait),
				localSlot(secondReady, k8s.StateCreated, justNow),
				remoteSlot(k8s.StateCreating, justNow),
			},
			nodes: readyNodes,
			want:  1,
		},
		{
			name:            "two columns: the partition zeroed last counts wherever its slot is listed",
			localPartitions: []blkid.DeviceInfo{ready, secondReady},
			slots: []meshstorv1.MeshStorVolumePartition{
				localSlot(ready, k8s.StateCreated, justNow),
				localSlot(secondReady, k8s.StateCreated, pastTheWait),
				remoteSlot(k8s.StateCreating, justNow),
			},
			nodes: readyNodes,
			want:  1,
		},
		{
			name:  "node without a local copy: a remote copy still zeroing does not hold the create",
			slots: []meshstorv1.MeshStorVolumePartition{remoteSlot(k8s.StateCreating, justNow)},
			nodes: readyNodes,
			want:  0,
		},
		{
			name:            "every pending member counts",
			localPartitions: []blkid.DeviceInfo{creating, ready},
			slots: []meshstorv1.MeshStorVolumePartition{
				localSlot(creating, k8s.StateCreating, justNow),
				localSlot(ready, k8s.StateCreated, longAgo),
				remoteSlot(k8s.StateRequested, justNow),
			},
			nodes: readyNodes,
			want:  2,
		},
		{
			name:            "everything ready",
			localPartitions: []blkid.DeviceInfo{ready},
			slots:           []meshstorv1.MeshStorVolumePartition{localSlot(ready, k8s.StateCreated, justNow), remoteSlot(k8s.StateCreated, time.Minute)},
			connected:       connectedRemote,
			nodes:           readyNodes,
			want:            0,
		},
		{
			name:            "nothing is pending on a formatted volume",
			localPartitions: []blkid.DeviceInfo{creating},
			slots: []meshstorv1.MeshStorVolumePartition{
				localSlot(creating, k8s.StateCreating, justNow),
				remoteSlot(k8s.StateCreating, time.Minute),
				remoteSlot(k8s.StateRequested, justNow),
			},
			nodes:     readyNodes,
			formatted: true,
			want:      0,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			volumeCR := newZeroingCR(tt.slots...)
			if tt.formatted {
				volumeCR.Spec.FormattedAt = &metav1.Time{Time: now.Add(-time.Hour)}
			}
			got := PendingZeroingMembers(volumeCR, tt.localPartitions, tt.connected, zeroingNodeID, tt.nodes, now)
			if got != tt.want {
				t.Fatalf("PendingZeroingMembers() = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestWithoutCreating(t *testing.T) {
	t.Parallel()

	ready := newZeroingPartition()
	ready.PartitionType = zeroingLinuxRAIDType
	creating := newZeroingPartition()
	unknown := newZeroingPartition()
	unknown.PartitionType = ""
	upperCaseCreating := newZeroingPartition()
	upperCaseCreating.PartitionType = strings.ToUpper(blkid.CreatingPartitionType)
	secondReady := newZeroingPartition()
	secondReady.PartitionType = zeroingLinuxRAIDType
	partitions := []blkid.DeviceInfo{ready, creating, unknown, upperCaseCreating, secondReady}
	original := slices.Clone(partitions)

	got := WithoutCreating(partitions)

	// An unknown type is not CREATING: only a positive read keeps a partition out.
	names := func(devices []blkid.DeviceInfo) []string {
		return lo.Map(devices, func(device blkid.DeviceInfo, _ int) string { return device.Name })
	}
	want := []blkid.DeviceInfo{ready, unknown, secondReady}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("WithoutCreating() = %v, want %v", names(got), names(want))
	}
	if !reflect.DeepEqual(partitions, original) {
		t.Fatalf("WithoutCreating() changed its input: %v, want %v", names(partitions), names(original))
	}
}
