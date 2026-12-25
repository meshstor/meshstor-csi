// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/samber/lo"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/internal/nvmeof"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/csilog"
	"github.com/meshstor/meshstor-csi/pkg/goparted"
)

// zeroingStopCheckInterval bounds each worker to one volume CR read per
// interval while it zeroes or waits for its drive.
const zeroingStopCheckInterval = 5 * time.Second

// zeroingStampInterval is how often a live worker stamps its CR slot
// (stampZeroingProgress). Four stamps fit the shortest memberRequestedTimeout,
// so the volume owner gives a copy up only when several in a row are missing.
//
//nolint:gochecknoglobals // tunable from tests
var zeroingStampInterval = k8s.MemberRequestedTimeoutMinimumValue * time.Second / 4

var ErrZeroingRefused = errors.New("partition refused for zeroing")

// ZeroingClient is the part of k8s.Client the zeroing worker uses: the direct
// volume CR read behind its gates and stop check, and the slot write that
// promotes a zeroed partition.
// The worker also posts the events that show the zeroing on the volume's PVC.
type ZeroingClient interface {
	GetVolume(ctx context.Context, name string) (*meshstorv1.MeshStorVolume, error)
	UpdateVolumeLocalPartition(ctx context.Context, volumeCR *meshstorv1.MeshStorVolume, nodeID string, partitionUUID string, state string, sizeBytes int64) (*meshstorv1.MeshStorVolume, error)
	StampVolumeCreatingPartition(ctx context.Context, name string, nodeID string, partitionUUID string) (bool, error)
	RecordVolumeClaimEvent(ctx context.Context, volumeID string, nodeID string, eventType string, reason string, message string)
}

// The reasons of the events a zeroing worker posts on the volume's PVC: one
// when it starts zeroing a partition and one when the partition is zeroed.
const (
	zeroingEventReason = "Zeroing"
	zeroedEventReason  = "Zeroed"
)

// zeroedEventElapsedRounding is how finely the Zeroed event reports how long
// the zeroing took.
const zeroedEventElapsedRounding = 10 * time.Millisecond

// zeroingJob is one registered zeroing worker. It is a type rather than plain
// functions because three parties share it for the worker's whole life: the
// registry (one worker per partition), the worker goroutine, and the callers
// that wait for it or report its progress. The partition's O_EXCL file is
// deliberately not in it: only the worker goroutine holds the file, so no
// other path can close the claim.
type zeroingJob struct {
	cancel      context.CancelFunc
	done        chan struct{}
	queued      atomic.Bool // waiting for its drive, behind another partition's zero
	zeroedBytes atomic.Uint64
	sizeBytes   uint64
}

//nolint:gochecknoglobals // workers outlive the call that starts them, so the registry is process-wide
var (
	zeroingJobsMutex    sync.Mutex
	zeroingJobs         = map[string]*zeroingJob{}
	zeroingStampedBytes = map[string]uint64{} // partition UUID → how far its zeroing had got at its last stamp, kept across failed attempts
	zeroingDriveSlots   sync.Map              // parent drive name → chan struct{} (capacity 1): one zero stream per drive
)

// EnsureZeroing makes sure the CREATING partition is zeroed or adopted. A
// partition with a registered worker is left to it. Otherwise the caller runs
// the gates of prepareForZeroing, which either adopt the partition (flip it to
// ready without zeroing, because it may hold this volume's data) or claim it
// for a background worker that zeroes it, flips it to ready and promotes its
// CR slot. A refused partition stays CREATING; the error wraps
// ErrZeroingRefused and the next call retries. The caller must hold the
// volume lock: it makes the registry check and the registration one step.
func EnsureZeroing(ctx context.Context, k8sClient ZeroingClient, volumeID string, nodeID string, partition blkid.DeviceInfo) error {
	_, _, running := ZeroingProgress(partition.PartitionUUID)
	if running {
		return nil
	}

	partitionFile, fresh, adopt, err := prepareForZeroing(ctx, k8sClient, volumeID, partition)
	if err != nil {
		return err
	}
	if adopt {
		err = goparted.MarkPartitionReady(ctx, fresh.ParentName, fresh.PartitionUUID, fresh.Size)
		if err != nil {
			return fmt.Errorf("adopting %s as ready: %w", fresh.Name, err)
		}
		devicecache.Invalidate(ctx)
		csilog.LogInfoS(ctx, "adopted partition as ready without zeroing: it may hold this volume's data",
			"partition", nvmeof.NicePartitionName(fresh, nodeID), "device", fresh.Name)

		return PromoteZeroedPartition(ctx, k8sClient, volumeID, nodeID, fresh)
	}

	// The worker outlives the caller's call. It keeps the caller's log fields
	// but gets its own device cache: the caller's is not safe to touch from
	// another goroutine.
	workerCtx, cancel := context.WithCancel(devicecache.NewContext(context.WithoutCancel(ctx))) //nolint:gosec // the worker calls job.cancel when it unregisters
	job := &zeroingJob{cancel: cancel, done: make(chan struct{}), sizeBytes: fresh.Size}
	zeroingJobsMutex.Lock()
	zeroingJobs[fresh.PartitionUUID] = job
	zeroingJobsMutex.Unlock()

	go runZeroingJob(workerCtx, k8sClient, volumeID, nodeID, fresh, partitionFile, job)

	return nil
}

// prepareForZeroing runs the zeroing gates in order. Every gate fails
// closed with ErrZeroingRefused before anything destructive the later gates
// do. The one exception to the order: an exported partition is refused only
// after the same-volume check, because on an exporter a live member is always
// exported, and adopting one only flips its type, never zeroes it. It returns
// the partition's fresh scan entry, whose size the caller zeroes
// and flips, and either adopt (the partition may hold this volume's data:
// flip it to ready, never zero it) or the partition opened O_RDWR|O_EXCL,
// the worker's claim: nothing can add, mount or wipe it while the file is open.
//
//nolint:revive,funlen,gocyclo,gocognit // function-result-limit: the caller needs the fresh entry as well as the claim; the gates read best in one place, in order
func prepareForZeroing(ctx context.Context, k8sClient ZeroingClient, volumeID string, partition blkid.DeviceInfo) (*os.File, blkid.DeviceInfo, bool, error) {
	// 1. A fresh media read, not the device cache, must positively say CREATING.
	if partition.PartitionUUID == "" || partition.ParentName == "" {
		return nil, blkid.DeviceInfo{}, false, fmt.Errorf("%w: %s has no partition UUID or parent drive", ErrZeroingRefused, partition.Name)
	}
	fresh, found := lo.Find(blkid.ProcessDependencies(ctx, partition.ParentName), func(candidate blkid.DeviceInfo) bool {
		return candidate.PartitionUUID == partition.PartitionUUID
	})
	if !found {
		return nil, blkid.DeviceInfo{}, false, fmt.Errorf("%w: %s not found on %s in a fresh scan", ErrZeroingRefused, partition.PartitionUUID, partition.ParentName)
	}
	if !fresh.IsCreating() {
		return nil, blkid.DeviceInfo{}, false, fmt.Errorf("%w: %s reads type %q, not CREATING", ErrZeroingRefused, fresh.Name, fresh.PartitionType)
	}
	// A partition has no sysfs queue/ of its own, so its scan reads logical
	// block size 0: use the drive's, for this check and for the zeroing.
	fresh.LogicalSectorSize = blkid.GetDeviceLogicalSectorSize(fresh.ParentName)
	if fresh.Size == 0 || fresh.LogicalSectorSize == 0 {
		return nil, blkid.DeviceInfo{}, false, fmt.Errorf("%w: %s reads size %d, logical block size %d of its drive %s",
			ErrZeroingRefused, fresh.Name, fresh.Size, fresh.LogicalSectorSize, fresh.ParentName)
	}

	// 2. No remote node may be reading what is zeroed; an unknown export state
	// refuses outright. An exported partition counts as live for check 3 and
	// is refused right after it unless check 3 adopts it.
	exported, err := nvmeof.IsPartitionExported(fresh.PartitionUUID)
	if err != nil {
		return nil, blkid.DeviceInfo{}, false, fmt.Errorf("%w: export state of %s unknown: %w", ErrZeroingRefused, fresh.Name, err)
	}

	// 3. Same-volume check: never zero what may hold this volume's data (an
	// older driver adopts a CREATING partition after a downgrade).
	mdDeviceUUID := volumeid.GetMDDeviceUUID(volumeID)
	if mdDeviceUUID == "" {
		return nil, blkid.DeviceInfo{}, false, fmt.Errorf("%w: volume ID %q has no MD UUID", ErrZeroingRefused, volumeID)
	}
	volumeCR, err := k8sClient.GetVolume(ctx, volumeID)
	if err != nil {
		return nil, blkid.DeviceInfo{}, false, fmt.Errorf("%w: volume CR %s unreadable: %w", ErrZeroingRefused, volumeID, err)
	}
	if isPartitionBeingDeleted(volumeCR, fresh.PartitionUUID) {
		return nil, blkid.DeviceInfo{}, false, fmt.Errorf("%w: volume %s or the slot of %s is being deleted", ErrZeroingRefused, volumeID, fresh.Name)
	}
	mounted := slices.ContainsFunc(volumeCR.Status.Partitions, func(slot meshstorv1.MeshStorVolumePartition) bool {
		return slot.PartitionUUID == fresh.PartitionUUID && slices.Contains(k8s.MountedPartitionStates, slot.State)
	})
	same := fresh.MDUUID != "" && volumeid.IsMDUUIDMatch(fresh.MDUUID, mdDeviceUUID)
	mdHolders := lo.Filter(blkid.GetDeviceHolders(fresh.Name, true), func(holder string, _ int) bool {
		return blkid.IsMDArrayName(holder)
	})
	if len(mdHolders) > 0 {
		// The partition's own superblock read can fail; its holder's array
		// UUID says for certain whether this volume's array runs on it.
		devicecache.Invalidate(ctx)
		deviceByName, scanErr := deviceInfoByName(ctx)
		if scanErr != nil {
			return nil, blkid.DeviceInfo{}, false, fmt.Errorf("%w: arrays holding %s unreadable: %w", ErrZeroingRefused, fresh.Name, scanErr)
		}
		for _, holder := range mdHolders {
			mdDevice, isKnown := deviceByName[holder]
			if !isKnown || mdDevice.MDUUID == "" {
				return nil, blkid.DeviceInfo{}, false, fmt.Errorf("%w: array UUID of %s, which holds %s, unreadable", ErrZeroingRefused, holder, fresh.Name)
			}
			same = same || volumeid.IsMDUUIDMatch(mdDevice.MDUUID, mdDeviceUUID)
		}
	}
	live := mounted || len(mdHolders) > 0 || exported
	if same || mounted {
		if live {
			return nil, fresh, true, nil
		}

		return nil, blkid.DeviceInfo{}, false, fmt.Errorf("%w: stuck: residual same-volume superblock on %s, which nothing uses", ErrZeroingRefused, fresh.Name)
	}
	if exported {
		return nil, blkid.DeviceInfo{}, false, fmt.Errorf("%w: %s is exported over NVMe-oF", ErrZeroingRefused, fresh.Name)
	}
	// Zero only what the exporter keeps unexported: past the new slot states
	// it exports a CREATING partition, and the exclusive open does not stop
	// the NVMe-oF target, so the zero writes would race the owner's recovery.
	if !IsPartitionStillNew(volumeCR.Status.Partitions, fresh.PartitionUUID) {
		return nil, blkid.DeviceInfo{}, false, fmt.Errorf("%w: the slot of %s is past Created, so the exporter may export it", ErrZeroingRefused, fresh.Name)
	}
	// A blank read is wiped only once mdadm and a direct read of the
	// superblock region certify it blank: a silently failed read would hide
	// this volume's superblock.
	if fresh.MDUUID == "" {
		superblock, examineErr := fresh.ExamineMDSuperblock(ctx)
		if examineErr != nil {
			return nil, blkid.DeviceInfo{}, false, fmt.Errorf("%w: MD superblock of %s unreadable: %w", ErrZeroingRefused, fresh.Name, examineErr)
		}
		if superblock.Events != blkid.EventsNone {
			return nil, blkid.DeviceInfo{}, false, fmt.Errorf("%w: blkid reads %s blank but mdadm finds an MD superblock", ErrZeroingRefused, fresh.Name)
		}
	}

	// 4. Every MD holder left is a foreign array.
	for _, holder := range mdHolders {
		err = mdraid.Stop(ctx, holder)
		if err != nil {
			return nil, blkid.DeviceInfo{}, false, fmt.Errorf("%w: stopping foreign array %s on %s: %w", ErrZeroingRefused, holder, fresh.Name, err)
		}
	}

	// 5. wipefs takes its own exclusive open, so it runs before ours.
	err = goparted.ZeroSuperblock(ctx, fresh.Name, fresh.ParentName)
	if err != nil {
		return nil, blkid.DeviceInfo{}, false, fmt.Errorf("%w: wiping signatures of %s: %w", ErrZeroingRefused, fresh.Name, err)
	}

	// 6. The exclusive open is the claim; no holder may remain before the first write.
	partitionFile, err := os.OpenFile(filepath.Join("/dev", fresh.Name), os.O_RDWR|os.O_EXCL, 0) //nolint:gosec // the path is /dev/<partition name from sysfs>
	if err != nil {
		return nil, blkid.DeviceInfo{}, false, fmt.Errorf("%w: exclusive open of %s: %w", ErrZeroingRefused, fresh.Name, err)
	}
	holders := blkid.GetDeviceHolders(fresh.Name, true)
	if len(holders) > 0 {
		refusal := fmt.Errorf("%w: %s is held by %v after the exclusive open", ErrZeroingRefused, fresh.Name, holders)

		return nil, blkid.DeviceInfo{}, false, errors.Join(refusal, partitionFile.Close())
	}

	return partitionFile, fresh, false, nil
}

// runZeroingJob is the worker goroutine. It owns partitionFile, the claim
// taken by prepareForZeroing, and is the only code that closes it. On any
// error or stop it closes the file, unregisters and leaves the type
// CREATING, so the next EnsureZeroing starts over from offset 0.
//
//nolint:funlen // the worker's steps read best in order
func runZeroingJob(ctx context.Context, k8sClient ZeroingClient, volumeID string, nodeID string, partition blkid.DeviceInfo, partitionFile *os.File, job *zeroingJob) {
	logFields := []any{"partition", nvmeof.NicePartitionName(partition, nodeID), "device", partition.Name}
	fileOpen := true
	failed := false
	defer func() {
		if fileOpen {
			closeErr := partitionFile.Close()
			if closeErr != nil {
				csilog.LogErrorS(ctx, closeErr, "failed to close the zeroing claim", logFields...)
			}
		}
		zeroingJobsMutex.Lock()
		delete(zeroingJobs, partition.PartitionUUID)
		if !failed {
			delete(zeroingStampedBytes, partition.PartitionUUID)
		}
		zeroingJobsMutex.Unlock()
		job.cancel()
		close(job.done)
	}()

	driveSlot, acquired := acquireZeroingDriveSlot(ctx, k8sClient, volumeID, nodeID, partition, job, logFields)
	if !acquired {
		csilog.LogInfoS(ctx, "stopped waiting to zero partition: the volume or its slot is being deleted, the slot is past Created, or the driver is stopping", logFields...)

		return
	}
	defer func() { <-driveSlot }()

	csilog.LogInfoS(ctx, "zeroing partition", append(logFields, "sizeBytes", job.sizeBytes)...)
	sizeText := resource.NewQuantity(int64(job.sizeBytes), resource.BinarySI).String() //nolint:gosec // a partition size fits int64
	message := fmt.Sprintf("Zeroing %s on %s %s", sizeText, nodeID, partition.ParentName)
	zeroingMethod := blkid.GetDeviceZeroingMethod(ctx, partition.ParentName)
	if zeroingMethod != "" {
		message += " (" + zeroingMethod + ")"
	}
	k8sClient.RecordVolumeClaimEvent(ctx, volumeID, nodeID, corev1.EventTypeNormal, zeroingEventReason, message)
	startTime := time.Now()
	lastStopCheck := time.Time{}
	lastStamp := startTime
	keepGoing := func(zeroedBytes uint64) bool {
		job.zeroedBytes.Store(zeroedBytes)
		if time.Since(lastStopCheck) < zeroingStopCheckInterval {
			return true
		}
		if zeroingShouldStop(ctx, k8sClient, volumeID, partition.PartitionUUID) {
			return false
		}
		if time.Since(lastStamp) >= zeroingStampInterval {
			lastStamp = time.Now()
			stampZeroingProgress(ctx, k8sClient, volumeID, nodeID, partition.PartitionUUID, zeroedBytes, logFields)
		}
		// The interval starts after both API requests. On a busy node one takes longer
		// than the interval, and every single chunk would then wait for the next check.
		lastStopCheck = time.Now()

		return true
	}
	err := goparted.ZeroPartitionBody(ctx, partitionFile, job.sizeBytes, uint64(partition.LogicalSectorSize), keepGoing)
	if errors.Is(err, goparted.ErrZeroingStopped) || errors.Is(err, context.Canceled) {
		csilog.LogInfoS(ctx, "stopped zeroing partition: the volume or its slot is being deleted, the slot is past Created, or the driver is stopping", logFields...)

		return
	}
	if err != nil {
		failed = true
		csilog.LogErrorS(ctx, err, "failed to zero partition; it stays CREATING and is retried", logFields...)

		return
	}
	job.zeroedBytes.Store(job.sizeBytes)

	// The last chunk may have run after a delete: a deleted volume's partition is never marked ready.
	if zeroingShouldStop(ctx, k8sClient, volumeID, partition.PartitionUUID) {
		csilog.LogInfoS(ctx, "zeroed partition left CREATING: the volume or its slot is being deleted, or the slot is past Created", logFields...)

		return
	}

	err = goparted.MarkPartitionReady(ctx, partition.ParentName, partition.PartitionUUID, job.sizeBytes)
	if err != nil {
		// ErrPartitionChanged is not destructive: the entry is not the one
		// zeroed, so it is left as it is and the reconcile tick converges it.
		failed = true
		csilog.LogErrorS(ctx, err, "failed to mark zeroed partition ready; it stays CREATING", logFields...)

		return
	}
	fileOpen = false
	err = partitionFile.Close()
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to close the zeroing claim", logFields...)
	}
	devicecache.Invalidate(ctx)

	const bytesPerMiB = 1 << 20
	elapsed := max(time.Since(startTime), time.Millisecond)
	throughput := float64(job.sizeBytes) / bytesPerMiB / elapsed.Seconds()
	csilog.LogInfoS(ctx, "zeroed partition and marked it ready", append(logFields,
		"elapsed", fmt.Sprintf("%.3fs", elapsed.Seconds()),
		"throughput", fmt.Sprintf("%.1f MiB/s", throughput))...)

	err = PromoteZeroedPartition(ctx, k8sClient, volumeID, nodeID, partition)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to promote zeroed partition; the reconcile tick promotes it", logFields...)
	}
	// Posted last, after the flip and the promotion: a slow API server can
	// hold a caller waiting for this worker to its wait budget and the
	// drive's next zero for as long as one event may take, but the
	// partition is ready.
	k8sClient.RecordVolumeClaimEvent(ctx, volumeID, nodeID, corev1.EventTypeNormal, zeroedEventReason,
		fmt.Sprintf("Zeroed %s on %s %s in %s (%.1f MiB/s)", sizeText, nodeID, partition.ParentName, elapsed.Round(zeroedEventElapsedRounding), throughput))
}

// StopZeroing cancels every registered zeroing worker and waits for them
// until one shared timeout, so the process exit cannot cut a worker's GPT
// flip in half. A cancelled worker stops while queued for its drive, before
// its next chunk, or at the flip, which re-checks the context under the
// device lock, and leaves the partition CREATING; a flip already past that
// check completes inside the wait. Workers still running at the deadline are
// logged and abandoned. Call it only once nothing can start a new worker.
func StopZeroing(timeout time.Duration) {
	zeroingJobsMutex.Lock()
	jobs := maps.Clone(zeroingJobs)
	zeroingJobsMutex.Unlock()

	for _, job := range jobs {
		job.cancel()
	}
	waitCtx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	for _, job := range jobs {
		select {
		case <-job.done:
		case <-waitCtx.Done():
		}
	}

	stillRunning := make([]string, 0)
	for partitionUUID, job := range jobs {
		select {
		case <-job.done:
		default:
			stillRunning = append(stillRunning, partitionUUID)
		}
	}
	if len(stillRunning) > 0 {
		csilog.LogWarningS(waitCtx, "zeroing workers still running at driver stop", "partitionUUIDs", stillRunning, "timeout", timeout)
	}
}

// acquireZeroingDriveSlot queues the worker for the one zero stream of its
// parent drive and returns the slot to release. A queued worker holds its
// claim, which keeps the delete path from removing the partition, so it
// checks for a delete every zeroingStopCheckInterval and leaves the queue
// (false) rather than wait out a sibling's long zero. While the drive is
// busy the job reports queued, so a caller does not read its 0% as a stuck
// zero.
func acquireZeroingDriveSlot(
	ctx context.Context,
	k8sClient ZeroingClient,
	volumeID string,
	nodeID string,
	partition blkid.DeviceInfo,
	job *zeroingJob,
	logFields []any,
) (chan struct{}, bool) {
	slotValue, _ := zeroingDriveSlots.LoadOrStore(partition.ParentName, make(chan struct{}, 1))
	driveSlot, isSlot := slotValue.(chan struct{})
	if !isSlot {
		return nil, false
	}

	select {
	case driveSlot <- struct{}{}:
		return driveSlot, true
	default:
	}
	job.queued.Store(true)
	defer job.queued.Store(false)
	csilog.LogInfoS(ctx, "waiting to zero partition: another partition is zeroing on its drive", append(logFields, "drive", partition.ParentName)...)

	ticker := time.NewTicker(zeroingStopCheckInterval)
	defer ticker.Stop()
	lastStamp := time.Now()
	for {
		select {
		case driveSlot <- struct{}{}:
			return driveSlot, true
		case <-ctx.Done():
			return nil, false
		case <-ticker.C:
			if zeroingShouldStop(ctx, k8sClient, volumeID, partition.PartitionUUID) {
				return nil, false
			}
			// Waiting its turn is alive too: the drive is zeroing another partition.
			if time.Since(lastStamp) >= zeroingStampInterval {
				lastStamp = time.Now()
				_, err := k8sClient.StampVolumeCreatingPartition(ctx, volumeID, nodeID, partition.PartitionUUID)
				if err != nil {
					csilog.LogWarningS(ctx, "failed to stamp the zeroing partition's slot; the next interval tries again", append(logFields, "error", err)...)
				}
			}
		}
	}
}

// stampZeroingProgress is a zeroing worker's sign of life on its CR slot. It
// stamps the slot only when the worker has zeroed further than at the
// partition's last stamp, in this attempt or an earlier one: a zero that
// starts over and fails at the same place again stops stamping, and the
// volume owner then gives the copy up (k8s.IsStaleCreating), as it does for a
// node that is gone or a worker that cannot start.
func stampZeroingProgress(ctx context.Context, k8sClient ZeroingClient, volumeID string, nodeID string, partitionUUID string, zeroedBytes uint64, logFields []any) {
	zeroingJobsMutex.Lock()
	stampedBytes := zeroingStampedBytes[partitionUUID]
	zeroingJobsMutex.Unlock()
	if zeroedBytes <= stampedBytes {
		return
	}
	stamped, err := k8sClient.StampVolumeCreatingPartition(ctx, volumeID, nodeID, partitionUUID)
	if err != nil {
		csilog.LogWarningS(ctx, "failed to stamp the zeroing partition's slot; the next interval tries again", append(logFields, "error", err)...)
	}
	if !stamped {
		return
	}
	zeroingJobsMutex.Lock()
	zeroingStampedBytes[partitionUUID] = zeroedBytes
	zeroingJobsMutex.Unlock()
}

// zeroingShouldStop reports whether a worker must stop: the volume CR is
// confirmed gone (NotFound from a direct API read), the volume or this
// partition's slot is being deleted, or the slot is past the new states, so
// the exporter may export the partition (IsPartitionStillNew, the gate's
// rule). Any other read error keeps the worker going, so an API blip does not
// restart a long zero from offset 0.
func zeroingShouldStop(ctx context.Context, k8sClient ZeroingClient, volumeID string, partitionUUID string) bool {
	volumeCR, err := k8sClient.GetVolume(ctx, volumeID)
	if status.Code(err) == codes.NotFound {
		return true
	}
	if err != nil {
		csilog.LogWarningS(ctx, "zeroing stop check cannot read the volume CR; zeroing continues", "partitionUUID", partitionUUID, "error", err)

		return false
	}

	return isPartitionBeingDeleted(volumeCR, partitionUUID) || !IsPartitionStillNew(volumeCR.Status.Partitions, partitionUUID)
}

// isPartitionBeingDeleted reports whether the volume, or the slot of
// partitionUUID, is marked for deletion: the delete path removes such a
// partition, so it is never zeroed, adopted or promoted.
func isPartitionBeingDeleted(volumeCR *meshstorv1.MeshStorVolume, partitionUUID string) bool {
	if volumeCR.Status.Phase == k8s.PhaseDeleting {
		return true
	}

	return slices.ContainsFunc(volumeCR.Status.Partitions, func(slot meshstorv1.MeshStorVolumePartition) bool {
		return slot.PartitionUUID == partitionUUID && slot.State == k8s.StateDeleting
	})
}

// PromoteZeroedPartition moves this node's CR slot of partition from
// Creating to Created once the partition reads ready. Any other slot state,
// an absent slot, a deleting volume and a gone CR are left alone, so it is
// safe to call on every tick. The caller must have seen the partition flipped
// to ready.
func PromoteZeroedPartition(ctx context.Context, k8sClient ZeroingClient, volumeID string, nodeID string, partition blkid.DeviceInfo) error {
	volumeCR, err := k8sClient.GetVolume(ctx, volumeID)
	if status.Code(err) == codes.NotFound {
		return nil
	}
	if err != nil {
		return err
	}
	if isPartitionBeingDeleted(volumeCR, partition.PartitionUUID) {
		return nil
	}
	if !HasCreatingPartition(volumeCR, nodeID, partition.PartitionUUID) {
		return nil
	}
	if partition.Size == 0 {
		csilog.LogWarningS(ctx, "not promoting a zeroed partition of unknown size", "partition", nvmeof.NicePartitionName(partition, nodeID))

		return nil
	}

	_, err = k8sClient.UpdateVolumeLocalPartition(ctx, volumeCR, nodeID, partition.PartitionUUID, k8s.StateCreated, int64(partition.Size)) //nolint:gosec // a partition size fits int64

	return err
}

// IsPartitionStillNew reports whether no CR slot of partitionUUID is past the
// new states: the slot is absent, Requested, Creating or Created, so no later
// state says the partition may be an array member. It is the one rule for
// both the worker and the exporter: only such a partition may be zeroed, and
// the exporter keeps exactly such a CREATING partition unexported, so a
// partition being zeroed is never exported.
func IsPartitionStillNew(crPartitions []meshstorv1.MeshStorVolumePartition, partitionUUID string) bool {
	newSlotStates := []string{k8s.StateRequested, k8s.StateCreating, k8s.StateCreated}

	return !slices.ContainsFunc(crPartitions, func(slot meshstorv1.MeshStorVolumePartition) bool {
		return slot.PartitionUUID == partitionUUID && !slices.Contains(newSlotStates, slot.State)
	})
}

// HasCreatingPartition reports whether nodeID's slot of partitionUUID in
// volumeCR is Creating, the only slot state a zeroed partition is promoted
// from.
func HasCreatingPartition(volumeCR *meshstorv1.MeshStorVolume, nodeID string, partitionUUID string) bool {
	return slices.ContainsFunc(volumeCR.Status.Partitions, func(slot meshstorv1.MeshStorVolumePartition) bool {
		return slot.NodeID == nodeID && slot.PartitionUUID == partitionUUID && slot.State == k8s.StateCreating
	})
}

// ZeroLocalPartitions starts or resumes the zeroing of every CREATING
// partition in partitions and returns them read again
// (RefreshLocalPartitions), so the caller sees one adopted as ready. The
// workers run on after the call: a caller that waits for them waits where
// it waits for the remote members.
func ZeroLocalPartitions(ctx context.Context, k8sClient ZeroingClient, volumeID string, nodeID string, partitions []blkid.DeviceInfo) []blkid.DeviceInfo {
	for _, partition := range partitions {
		if !partition.IsCreating() {
			continue
		}
		err := EnsureZeroing(ctx, k8sClient, volumeID, nodeID, partition)
		if err != nil {
			csilog.LogWarningS(ctx, "partition not zeroed", "partition", nvmeof.NicePartitionName(partition, nodeID), "error", err)
		}
	}

	return RefreshLocalPartitions(ctx, partitions)
}

// RefreshLocalPartitions reads the drives that hold a CREATING partition of
// partitions again and returns partitions with each element found there
// replaced by its fresh scan entry, so a caller that read them before a zero
// ended sees which are ready now. A fresh entry whose type is unknown does
// not replace the old one: an unknown read must not make a still-CREATING
// partition look ready. With nothing CREATING it returns partitions as they
// are.
func RefreshLocalPartitions(ctx context.Context, partitions []blkid.DeviceInfo) []blkid.DeviceInfo {
	parentNames := make([]string, 0)
	for _, partition := range partitions {
		if partition.IsCreating() && !slices.Contains(parentNames, partition.ParentName) {
			parentNames = append(parentNames, partition.ParentName)
		}
	}
	if len(parentNames) == 0 {
		return partitions
	}
	devicecache.Invalidate(ctx)

	freshByUUID := make(map[string]blkid.DeviceInfo)
	for _, parentName := range parentNames {
		for _, fresh := range blkid.ProcessDependencies(ctx, parentName) {
			if fresh.PartitionUUID != "" && fresh.PartitionType != "" {
				freshByUUID[fresh.PartitionUUID] = fresh
			}
		}
	}
	refreshed := slices.Clone(partitions)
	for index := range refreshed {
		fresh, found := freshByUUID[refreshed[index].PartitionUUID]
		if found {
			refreshed[index] = fresh
		}
	}

	return refreshed
}

// WithoutCreating returns, in order and as a new slice, the partitions whose
// media does not read CREATING: a partition not zeroed yet must never reach
// an MD assemble, add or revive. An unknown type is kept: leaving out a
// member whose type read failed could assemble the array from staler copies.
func WithoutCreating(partitions []blkid.DeviceInfo) []blkid.DeviceInfo {
	return lo.Reject(partitions, func(partition blkid.DeviceInfo, _ int) bool {
		return partition.IsCreating()
	})
}

// PendingZeroingMembers counts the members a new array waits for before it
// is created: local partitions whose media reads CREATING, as the array
// starts on this node's copy, and the remote copies on their way
// (isComingRemotePartition) that are not among connectedPartitions, matched
// by partition UUID. A remote copy holds the create until
// PartitionConnectionTimeout after this node's copy was zeroed
// (localCopyZeroedAt), and a Requested one until that long after its request
// when that came later. Past that the array is created without it, and it
// joins the running array once it is zeroed and exported. On a node that
// holds no zeroed copy only a Requested slot counts, by its request alone.
// On a formatted volume nothing is pending: it starts on the copies it has,
// and a member still zeroing joins its running array once it is zeroed.
func PendingZeroingMembers(
	volumeCR *meshstorv1.MeshStorVolume,
	localPartitions []blkid.DeviceInfo,
	connectedPartitions []blkid.DeviceInfo,
	localNodeID string,
	nodes map[string]nodeinfo.NodeInfo,
	now time.Time,
) int {
	if !volumeCR.Spec.FormattedAt.IsZero() {
		return 0
	}
	pendingCount := lo.CountBy(localPartitions, func(partition blkid.DeviceInfo) bool {
		return partition.IsCreating()
	})
	zeroedAt := localCopyZeroedAt(volumeCR, localPartitions, localNodeID, now)
	for _, slot := range volumeCR.Status.Partitions {
		if !isComingRemotePartition(slot, volumeCR, localNodeID, nodes, now) {
			continue
		}
		connected := slot.PartitionUUID != "" && slices.ContainsFunc(connectedPartitions, func(partition blkid.DeviceInfo) bool {
			return partition.PartitionUUID == slot.PartitionUUID
		})
		if connected {
			continue
		}
		waitedSince := zeroedAt
		if isPartitionRequestedAfter(slot, waitedSince) {
			waitedSince = slot.UpdatedAt.Time
		}
		if now.Sub(waitedSince) < PartitionConnectionTimeout {
			pendingCount++
		}
	}

	return pendingCount
}

// localCopyZeroedAt returns when this node's copy of a new array was zeroed:
// the latest promotion of its Created slots, as the copy is whole when its
// last partition is. It is now while a partition of localPartitions still
// reads CREATING, as the copy is zeroed no earlier than now, and while a slot
// still reads Creating over media that reads zeroed, as its promotion is
// still to be recorded and will carry no earlier stamp. It is the zero time
// when the node holds no zeroed copy to count from: no slot of its own, or
// none Created with a stamp.
func localCopyZeroedAt(volumeCR *meshstorv1.MeshStorVolume, localPartitions []blkid.DeviceInfo, localNodeID string, now time.Time) time.Time {
	stillZeroing := slices.ContainsFunc(localPartitions, func(partition blkid.DeviceInfo) bool {
		return partition.IsCreating()
	})
	if stillZeroing {
		return now
	}

	var zeroedAt time.Time
	for _, slot := range volumeCR.Status.Partitions {
		if slot.NodeID != localNodeID {
			continue
		}
		zeroedJustNow := slot.State == k8s.StateCreating && slices.ContainsFunc(localPartitions, func(partition blkid.DeviceInfo) bool {
			return partition.PartitionUUID == slot.PartitionUUID && partition.IsZeroed()
		})
		if zeroedJustNow {
			return now
		}
		if slot.State == k8s.StateCreated && slot.UpdatedAt != nil && slot.UpdatedAt.After(zeroedAt) {
			zeroedAt = slot.UpdatedAt.Time
		}
	}

	return zeroedAt
}

// ZeroingProgress reports how far the registered worker of partitionUUID has
// zeroed, in percent, whether it is still queued behind another partition's
// zero on its drive, and whether one is registered.
func ZeroingProgress(partitionUUID string) (int, bool, bool) {
	zeroingJobsMutex.Lock()
	job, running := zeroingJobs[partitionUUID]
	zeroingJobsMutex.Unlock()
	if !running {
		return 0, false, false
	}
	if job.sizeBytes == 0 {
		return 0, job.queued.Load(), true
	}

	const fullPercent = 100

	return int(job.zeroedBytes.Load() * fullPercent / job.sizeBytes), job.queued.Load(), true //nolint:gosec // at most fullPercent
}
