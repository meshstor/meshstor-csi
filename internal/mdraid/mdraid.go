// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package mdraid

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/csilog"
)

// Create runs `mdadm --create` to create a new MD RAID device with the given
// partitions. The RAID level is determined by replicaCount and stripeWidth:
//
//   - stripeWidth=1              → RAID1 (mirror)
//   - replicaCount=1, stripeWidth≥2 → RAID10 (striped mirror, degraded)
//   - replicaCount≥2, stripeWidth≥2 → RAID10 (striped mirror)
//
// partitionPaths must be absolute paths (e.g. /dev/nvme0n1p1). If fewer
// partitions are provided than the RAID level requires, the remaining slots
// are filled with "missing" placeholders automatically.
//
// mdadm flag rationale:
//
//	--level=1|10                    selected by DetermineRAIDLevel.
//	--metadata=1.2                  modern v1.2 superblock near the start
//	                                of the device; enables names, UUIDs,
//	                                and bitmaps.
//	--raid-devices=N                total members, including "missing".
//	--bitmap=internal               MANDATORY on NVMe/TCP. A TCP stall
//	                                beyond nvme-tcp's request timeout
//	                                marks a member Faulty. Without a
//	                                bitmap, re-add triggers a full-device
//	                                resync — minutes to hours of fabric
//	                                load. With a bitmap, re-add resyncs
//	                                only dirty regions (seconds).
//	--bitmap-chunk=128M             NeilBrown's rule of thumb is
//	                                ~1 GiB/bit at ~1 GB/s sustained; 128
//	                                MiB is conservative and makes bitmap
//	                                sizing volume-size-independent.
//	                                Benchmarks show 64–128 MiB are within
//	                                noise, and going from 4 → 16 MiB cut
//	                                the sequential-write penalty from 27%
//	                                to 8.7%.
//	--consistency-policy=bitmap     implicitly selected with
//	                                --bitmap=internal; specify explicitly
//	                                for clarity. journal / ppl are
//	                                RAID4/5/6 only.
//	--failfast (not passed)         md fails a failfast member at one
//	                                controller reset of a busy drive and
//	                                at every read of a bad sector, which
//	                                md otherwise rewrites from another
//	                                copy. fast_io_fail_tmo=1 already
//	                                bounds a dropped remote copy's stall.
//	--chunk=64 (RAID10 only)        64 KiB chunk. The mdadm default of
//	                                512 KiB is too large for 100 GbE
//	                                NVMe/TCP. At 64 KiB (a) each 8 KiB
//	                                application page fits fully inside
//	                                one chunk and stays on one mirror
//	                                pair, (b) a 16 MiB WAL-segment
//	                                rewrite spans ~256 chunks
//	                                round-robined over both pairs,
//	                                maximising per-queue parallelism on
//	                                one 100 GbE link. Must be a power of
//	                                two and ≥ PAGE_SIZE. Pairs with the
//	                                XFS su=64k set in FormatXFS.
//	--layout=nK (RAID10 only)       "near=K" (classic 1+0): one logical
//	                                write → K parallel physical writes to
//	                                disjoint drives. f2 (far) gives 2×
//	                                sequential read on HDD but halves
//	                                writes and cannot be reshaped; o2
//	                                (offset) has no advantage over n2 on
//	                                NVMe. For fsync-heavy OLTP n2 is
//	                                unambiguously optimal.
//	--assume-clean                  skip the initial resync at creation
//	                                time. Safe here because every member
//	                                of a new array is a partition that
//	                                was zeroed in full before use.
//	--homehost=any                  allow assembly on any host; avoids
//	                                foreign-array warnings when a volume
//	                                relocates between nodes.
//	--uuid / <name>                 deterministic UUID derived from the
//	                                volume name; used to locate the array
//	                                across relocations.
//
// Options intentionally NOT set:
//
//	--write-behind, --write-mostly  both legs share one fabric with
//	                                symmetric latency — no asymmetry to
//	                                exploit. write-behind ALSO breaks
//	                                durability: a crash after fsync-ACK
//	                                but before the behind-leg completes
//	                                can lose committed data.
//	--write-zeroes                  mdadm 4.3+ alternative to
//	                                --assume-clean: zeroes each member
//	                                at --create. Not used: it falls back
//	                                to writes on targets without NVMe
//	                                WRITE ZEROES, it would run inside
//	                                NodeStage's deadline, and it only
//	                                covers --create. The driver zeroes
//	                                each member before creation instead.
//	--consistency-policy=journal    RAID5/6 only.
//	--consistency-policy=ppl        RAID5/6 only.
//	stripe_cache_size (sysfs)       does NOT exist for RAID1 or RAID10 —
//	                                the attribute is registered only in
//	                                drivers/md/raid5.c. Any guide
//	                                recommending it here is wrong.
//	group_thread_cnt (sysfs)        for RAID10 this IS worth setting to
//	                                the member count (avoids a single
//	                                mdX_raid10 kernel thread becoming a
//	                                CPU bottleneck > ~300k IOPS). Set via
//	                                host udev rule, not mdadm CLI — see
//	                                docs/getting-started/prerequisites.md.
func Create(ctx context.Context, deviceName string, uuid string, replicaCount int, stripeWidth int, subsystem string, bitmap string, partitionPaths []string) error {
	commandArgs, err := buildCreateArgs(deviceName, uuid, replicaCount, stripeWidth, subsystem, bitmap, partitionPaths)
	if err != nil {
		return err
	}

	cmd := exec.CommandContext(ctx, commandArgs[0], commandArgs[1:]...) //nolint:gosec // no user input
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("mdadm create failed: %s: %w", strings.TrimSuffix(string(output), "\n"), err)
	}
	devicecache.Invalidate(ctx)

	return nil
}

// buildCreateArgs constructs the argv for `mdadm --create`. Pure function
// for testability — Create wraps it and execs the result.
func buildCreateArgs(deviceName, uuid string, replicaCount, stripeWidth int, subsystem, bitmap string, partitionPaths []string) ([]string, error) {
	level, layout, raidDevices, err := DetermineRAIDLevel(replicaCount, stripeWidth)
	if err != nil {
		return nil, err
	}

	// Pad with "missing" placeholders up to the effective raid-devices count
	// (e.g. RAID10 degraded with replicaCount=1, stripeWidth=2 needs 4
	// devices but the caller may supply only 2 real partitions).
	allPaths := partitionPaths
	for len(allPaths) < raidDevices {
		allPaths = append(allPaths, "missing")
	}

	args := make([]string, 0, 20+len(allPaths)) //nolint:mnd // mdadm CLI arguments plus partitions
	args = append(args,
		"mdadm",
		"--subsys="+subsystem,
		"--verbose",
		"--create",
		"--level="+level,
		"--raid-devices="+strconv.Itoa(raidDevices),
		"--metadata=1.2",
		"--homehost=any",
		"--assume-clean",
		"--bitmap="+bitmap,
		"--bitmap-chunk=128M",
		"--consistency-policy=bitmap",
	)
	if layout != "" {
		// RAID10: set chunk=64K to match XFS su=64k. --chunk is silently
		// ignored on RAID1 (mdadm(8)).
		args = append(args, "--chunk=64", "--layout="+layout)
	}
	args = append(args, "--uuid", uuid)
	args = append(args, filepath.Join("/dev", deviceName))
	args = append(args, allPaths...)

	return args, nil
}

// Assemble runs `mdadm --assemble --run` to reassemble an existing RAID device
// from the given partitions. force adds `--force`, for the one raid10 start
// that the plain run refuses.
//
//nolint:revive // yes, force is control flag
func Assemble(ctx context.Context, deviceName string, partitionPaths []string, force bool) error {
	commandArgs := buildAssembleArgs(deviceName, partitionPaths, force)
	cmd := exec.CommandContext(ctx, commandArgs[0], commandArgs[1:]...) //nolint:gosec // no user input
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("mdadm assemble failed: %s: %w", strings.TrimSuffix(string(output), "\n"), err)
	}
	devicecache.Invalidate(ctx)

	return nil
}

// buildAssembleArgs constructs the argv for `mdadm --assemble`; force puts
// `--force` right after `--run`.
//
//nolint:revive // yes, force is control flag
func buildAssembleArgs(deviceName string, partitionPaths []string, force bool) []string {
	mdDevicePath := filepath.Join("/dev", deviceName)
	commandArgs := make([]string, 0, 6+1+len(partitionPaths)) //nolint:mnd // mdadm CLI arguments plus device plus partitions
	commandArgs = append(commandArgs, "mdadm", "--subsys="+subsysFromDeviceName(deviceName), "--verbose", "--assemble", "--run")
	if force {
		commandArgs = append(commandArgs, "--force")
	}
	commandArgs = append(commandArgs, mdDevicePath)

	return append(commandArgs, partitionPaths...)
}

// Stop runs `mdadm --stop` to deactivate an MD device.
func Stop(ctx context.Context, deviceName string) error {
	devicePath := filepath.Join("/dev", deviceName)
	commandArgs := []string{"mdadm", "--subsys=" + subsysFromDeviceName(deviceName), "--verbose", "--stop", devicePath}
	cmd := exec.CommandContext(ctx, commandArgs[0], commandArgs[1:]...) //nolint:gosec // no user input
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("mdadm stop failed: %s: %w", strings.TrimSuffix(string(output), "\n"), err)
	}
	devicecache.Invalidate(ctx)

	return nil
}

// ErrMDArrayNotProven is returned when sysfs gave no proof that the md array is not broken.
var ErrMDArrayNotProven = errors.New("md array is not proven alive")

// ReplaceMember runs `mdadm --replace` to replace a member in an MD device.
// The new member may be a non-member: the fork mdadm adds it, marks the old
// member want_replacement and pins the new one into the old member's slot
// inside one freeze, so it never sits in the array as an idle spare.
// The caller holds the volume lock: NodeGetVolumeStats reads a freeze
// without it as one a killed mdadm left behind.
// array_state can hide a break, and a replace into a broken md array makes it
// serve the new member's content, so the call first asks for proof.
func ReplaceMember(ctx context.Context, deviceName string, oldMemberName string, newMemberName string) error {
	if !blkid.IsMDDeviceProvenNotBroken(ctx, deviceName) {
		return fmt.Errorf("%w: %s", ErrMDArrayNotProven, deviceName)
	}
	mdDevicePath := filepath.Join("/dev", deviceName)
	oldMemberPath := filepath.Join("/dev", oldMemberName)
	newMemberPath := filepath.Join("/dev", newMemberName)
	commandArgs := []string{"mdadm", "--subsys=" + subsysFromDeviceName(deviceName), "--verbose", "--manage", mdDevicePath, "--replace", oldMemberPath, "--with", newMemberPath}
	cmd := exec.CommandContext(ctx, commandArgs[0], commandArgs[1:]...) //nolint:gosec // no user input
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("mdadm replace failed: %s: %w", strings.TrimSuffix(string(output), "\n"), err)
	}
	devicecache.Invalidate(ctx)

	return nil
}

// FailMember runs `mdadm --fail` to mark a member as faulty in an MD device.
func FailMember(ctx context.Context, deviceName string, memberName string) error {
	mdDevicePath := filepath.Join("/dev", deviceName)
	memberPath := filepath.Join("/dev", memberName)
	commandArgs := []string{"mdadm", "--subsys=" + subsysFromDeviceName(deviceName), "--verbose", "--manage", mdDevicePath, "--fail", memberPath}
	cmd := exec.CommandContext(ctx, commandArgs[0], commandArgs[1:]...) //nolint:gosec // no user input
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("mdadm fail failed: %s: %w", strings.TrimSuffix(string(output), "\n"), err)
	}
	devicecache.Invalidate(ctx)

	return nil
}

// FailDetachedMembers runs `mdadm --fail detached`: mdadm marks faulty every
// member whose block device no longer opens, and refuses a column's last
// in_sync member. md itself learns of a vanished device only from failed I/O.
func FailDetachedMembers(ctx context.Context, deviceName string) error {
	mdDevicePath := filepath.Join("/dev", deviceName)
	commandArgs := []string{"mdadm", "--subsys=" + subsysFromDeviceName(deviceName), "--verbose", mdDevicePath, "--fail", "detached"}
	cmd := exec.CommandContext(ctx, commandArgs[0], commandArgs[1:]...) //nolint:gosec // no user input
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("mdadm fail detached failed: %s: %w", strings.TrimSuffix(string(output), "\n"), err)
	}
	devicecache.Invalidate(ctx)

	return nil
}

// RemoveMember runs `mdadm --remove` to remove a member from an MD device.
// The bare kernel name (e.g. "nvme2n1") is passed instead of "/dev/nvme2n1" so
// that mdadm takes its sysfs path (/sys/block/{md,ms}N/{md,ms}/dev-<name>/state) and
// succeeds even when the underlying block device node has already disappeared
// (e.g. after an NVMe-oF disconnect leaves a faulty member with no /dev node).
func RemoveMember(ctx context.Context, deviceName string, memberName string) error {
	mdDevicePath := filepath.Join("/dev", deviceName)
	commandArgs := []string{"mdadm", "--subsys=" + subsysFromDeviceName(deviceName), "--verbose", "--remove", mdDevicePath, memberName}
	cmd := exec.CommandContext(ctx, commandArgs[0], commandArgs[1:]...) //nolint:gosec // no user input
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("mdadm remove failed: %s: %w", strings.TrimSuffix(string(output), "\n"), err)
	}
	devicecache.Invalidate(ctx)

	return nil
}

// ErrGrowResyncInProgress indicates that mdadm --grow failed because the
// array is currently performing a resync or recovery (EBUSY from kernel).
// The caller should retry after the sync completes.
var ErrGrowResyncInProgress = errors.New("mdadm grow failed: array is resyncing")

// Grow runs `mdadm --grow --size=max` to expand the RAID array to use the
// full size of its component devices. This should be called after all member
// partitions have been grown.
//
// Returns ErrGrowResyncInProgress if the array is currently performing
// resync/recovery (EBUSY from kernel). The caller should retry after the
// sync completes.
// The caller holds the volume lock: NodeGetVolumeStats reads a freeze
// without it as one a killed mdadm left behind.
func Grow(ctx context.Context, deviceName string) error {
	mdDevicePath := filepath.Join("/dev", deviceName)
	commandArgs := []string{"mdadm", "--subsys=" + subsysFromDeviceName(deviceName), "--verbose", "--grow", mdDevicePath, "--size=max"}
	cmd := exec.CommandContext(ctx, commandArgs[0], commandArgs[1:]...) //nolint:gosec // no user input
	output, err := cmd.CombinedOutput()
	outputStr := strings.TrimSuffix(string(output), "\n")
	if err != nil {
		if strings.Contains(outputStr, "performing resync/recovery") {
			return fmt.Errorf("%w: %s", ErrGrowResyncInProgress, outputStr)
		}

		return fmt.Errorf("mdadm grow failed: %s: %w", outputStr, err)
	}
	csilog.LogInfoS(ctx, "mdadm grow finished", "mdDevice", deviceName, "output", outputStr)
	devicecache.Invalidate(ctx)

	return nil
}

// AddMember runs `mdadm --manage --add` (or --re-add) to add a single
// partition to an existing MD device. When slot >= 0 it pins the added member
// into that raid role via `--add --slot N`; mdadm fails closed if the slot is
// occupied or out of range. slot == -1 lets the kernel pick the lowest free
// slot (the legacy behavior, byte-for-byte unchanged argv).
// The caller holds the volume lock: NodeGetVolumeStats reads a freeze
// without it as one a killed mdadm left behind.
// array_state can hide a break, and an add into a broken md array makes it
// serve the new member's content, so the call first asks for proof.
//
//nolint:revive // yes, reAdd is control flag
func AddMember(ctx context.Context, deviceName string, partitionPath string, reAdd bool, slot int) error {
	if !blkid.IsMDDeviceProvenNotBroken(ctx, deviceName) {
		return fmt.Errorf("%w: %s", ErrMDArrayNotProven, deviceName)
	}
	// md catches a re-add (mdadm tries one inside an unpinned --add too) up by
	// the running bitmap alone; a pinned add clears the saved slot: a full copy.
	if reAdd || slot < 0 {
		err := mergeMemberBitmap(ctx, deviceName, partitionPath)
		if err != nil {
			return fmt.Errorf("merge the bitmap of %s into %s: %w", partitionPath, deviceName, err)
		}
	}
	commandArgs := buildAddArgs(deviceName, partitionPath, reAdd, slot)
	cmd := exec.CommandContext(ctx, commandArgs[0], commandArgs[1:]...) //nolint:gosec // no user input
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("mdadm add failed: %s: %w", strings.TrimSuffix(string(output), "\n"), err)
	}
	devicecache.Invalidate(ctx)

	return nil
}

// buildAddArgs constructs the argv for `mdadm --manage --add`/`--re-add`. Pure
// function for testability — AddMember wraps it and execs the result. When
// slot >= 0 it inserts `--slot N` immediately before partitionPath: mdadm binds
// --slot to the next device and requires it to precede that device.
//
//nolint:revive // yes, reAdd is control flag
func buildAddArgs(deviceName, partitionPath string, reAdd bool, slot int) []string {
	mdDevicePath := filepath.Join("/dev", deviceName)
	addFlag := "--add"
	if reAdd {
		addFlag = "--re-add"
	}
	args := []string{"mdadm", "--subsys=" + subsysFromDeviceName(deviceName), "--verbose", "--manage", addFlag, mdDevicePath}
	if slot >= 0 {
		args = append(args, "--slot", strconv.Itoa(slot))
	}
	args = append(args, partitionPath)

	return args
}

var errMemberDidNotAppear = errors.New("member did not appear in MD device within timeout")

// WaitForMember blocks until the named partition appears as a member of the
// given MD/MS device by polling sysfs. Returns nil once the member directory
// /sys/block/<mdDevice>/<md|ms>/dev-<memberName> exists.
func WaitForMember(ctx context.Context, mdDeviceName string, memberName string) error {
	deadline := time.Now().Add(5 * time.Second) //nolint:mnd // bound for a member that never appears; a real add surfaces it synchronously
	memberDir := filepath.Join("/sys/block", mdDeviceName, blkid.MDSysfsSubdir(mdDeviceName), "dev-"+memberName)

	for {
		_, err := os.Stat(memberDir)
		if err == nil {
			return nil
		}

		if time.Now().After(deadline) {
			return fmt.Errorf("%w: %s in %s", errMemberDidNotAppear, memberName, mdDeviceName)
		}

		csilog.LogInfoS(ctx, "waiting for member to appear in MD device",
			"memberName", memberName, "mdDevice", mdDeviceName)
		devicecache.Invalidate(ctx)

		if ctx.Err() != nil {
			return ctx.Err()
		}

		time.Sleep(time.Second) //nolint:mnd // poll interval for member addition

		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
}
