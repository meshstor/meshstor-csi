// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package mdraid

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/csilog"
)

// bitmapSetBitsLimit keeps each write to bitmap_set_bits under one page: the
// attribute takes one page per write() and reports no error for the rest.
const bitmapSetBitsLimit = 4000

// ErrBitmapExportIncomplete is returned when `mdadm --examine-bitmap --export`
// fails or leaves out one of the fields the bitmap merge reads.
var ErrBitmapExportIncomplete = errors.New("mdadm bitmap export is incomplete")

var (
	errBadChunkList      = errors.New("malformed chunk list entry")
	errBitmapMismatch    = errors.New("partition bitmap does not fit the md array's bitmap")
	errNoInSyncMember    = errors.New("md array has no in-sync member to read its bitmap from")
	errBitmapNotMerged   = errors.New("md array bitmap does not hold the chunks of the returning partition")
	errMDArrayNotSettled = errors.New("md array is syncing or holds a member that is not in sync")
	errWrongMemberBitmap = errors.New("member bitmap is not the md array's")
)

// BitmapExport holds the fields of a member's on-disk bitmap that the merge
// reads. DirtyChunks is printed as mdadm prints it ("0 5-6 289"), "" when empty.
type BitmapExport struct {
	UUID          string
	ChunkBytes    uint64
	ChunkCount    uint64
	EventsCleared int
	DirtyChunks   string
}

// bitmapExportTimeout bounds one bitmap read: an mdadm stuck in a read of a
// device that does not answer is given up, as the superblock examine does.
//
//nolint:gochecknoglobals // tunable from tests
var bitmapExportTimeout = 5 * time.Second

// ExamineBitmapExport runs `mdadm --examine-bitmap --export` on a partition
// and returns its bitmap fields. force examines a partition that a running md
// array holds open.
//
//nolint:revive // yes, force is control flag
func ExamineBitmapExport(ctx context.Context, mdDeviceName string, partitionPath string, force bool) (BitmapExport, error) {
	commandArgs := []string{"mdadm", "--subsys=" + subsysFromDeviceName(mdDeviceName), "--examine-bitmap", "--export"}
	if force {
		commandArgs = append(commandArgs, "--force")
	}
	commandArgs = append(commandArgs, partitionPath)

	// A child stuck in a D-state read outlives its SIGKILL, so at the bound the
	// call returns and leaves the wait behind.
	exportCtx, cancel := context.WithTimeout(ctx, bitmapExportTimeout)
	defer cancel()
	type exportResult struct {
		output []byte
		err    error
	}
	results := make(chan exportResult, 1)
	go func() {
		cmd := exec.CommandContext(exportCtx, commandArgs[0], commandArgs[1:]...) //nolint:gosec // no user input
		output, err := cmd.Output()
		results <- exportResult{output: output, err: err}
	}()
	var result exportResult
	select {
	case result = <-results:
	case <-exportCtx.Done():
		return BitmapExport{}, fmt.Errorf("%w: mdadm examine-bitmap %s did not finish: %w", ErrBitmapExportIncomplete, partitionPath, exportCtx.Err())
	}
	var exitErr *exec.ExitError
	if errors.As(result.err, &exitErr) {
		return BitmapExport{}, fmt.Errorf("%w: mdadm examine-bitmap %s: %w: %s", ErrBitmapExportIncomplete, partitionPath, result.err, strings.TrimSpace(string(exitErr.Stderr)))
	}
	if result.err != nil {
		return BitmapExport{}, fmt.Errorf("%w: mdadm examine-bitmap %s: %w", ErrBitmapExportIncomplete, partitionPath, result.err)
	}

	return parseBitmapExport(result.output)
}

// parseBitmapExport reads the MD_BITMAP_* fields out of the KEY=value lines of
// the export; a missing field is ErrBitmapExportIncomplete.
func parseBitmapExport(output []byte) (BitmapExport, error) {
	var export BitmapExport
	seen := map[string]bool{}
	for line := range strings.SplitSeq(string(output), "\n") {
		key, value, found := strings.Cut(strings.TrimSpace(line), "=")
		if !found {
			continue
		}
		value = strings.Trim(value, "'")
		var err error
		switch key {
		case "MD_BITMAP_UUID":
			export.UUID = value
		case "MD_BITMAP_CHUNK_BYTES":
			export.ChunkBytes, err = strconv.ParseUint(value, 10, 64)
		case "MD_BITMAP_CHUNK_COUNT":
			export.ChunkCount, err = strconv.ParseUint(value, 10, 64)
		case "MD_BITMAP_EVENTS_CLEARED":
			export.EventsCleared, err = strconv.Atoi(value)
		case "MD_BITMAP_DIRTY_CHUNKS":
			export.DirtyChunks = value
		default:
			continue
		}
		if err != nil {
			return BitmapExport{}, fmt.Errorf("%w: %s=%q: %w", ErrBitmapExportIncomplete, key, value, err)
		}
		seen[key] = true
	}
	for _, key := range []string{"MD_BITMAP_UUID", "MD_BITMAP_CHUNK_BYTES", "MD_BITMAP_CHUNK_COUNT", "MD_BITMAP_EVENTS_CLEARED", "MD_BITMAP_DIRTY_CHUNKS"} {
		if !seen[key] {
			return BitmapExport{}, fmt.Errorf("%w: %s is missing", ErrBitmapExportIncomplete, key)
		}
	}

	return export, nil
}

type chunkRange struct{ first, last uint64 }

// parseChunkList turns "0 5-6 289" into ranges; a malformed entry is an error.
func parseChunkList(list string) ([]chunkRange, error) {
	var ranges []chunkRange
	for entry := range strings.FieldsSeq(list) {
		firstText, lastText, isRange := strings.Cut(entry, "-")
		first, err := strconv.ParseUint(firstText, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("%w %q: %w", errBadChunkList, entry, err)
		}
		last := first
		if isRange {
			last, err = strconv.ParseUint(lastText, 10, 64)
			if err != nil || last < first {
				return nil, fmt.Errorf("%w %q", errBadChunkList, entry)
			}
		}
		ranges = append(ranges, chunkRange{first: first, last: last})
	}

	return ranges, nil
}

// ChunksCovered reports whether every chunk listed in want is listed in have.
func ChunksCovered(have string, want string) (bool, error) {
	haveRanges, err := parseChunkList(have)
	if err != nil {
		return false, err
	}
	wantRanges, err := parseChunkList(want)
	if err != nil {
		return false, err
	}

	slices.SortFunc(haveRanges, func(left, right chunkRange) int {
		if left.first < right.first {
			return -1
		}
		if left.first > right.first {
			return 1
		}

		return 0
	})
	merged := make([]chunkRange, 0, len(haveRanges))
	for _, haveRange := range haveRanges {
		count := len(merged)
		if count > 0 && haveRange.first <= merged[count-1].last+1 {
			merged[count-1].last = max(merged[count-1].last, haveRange.last)

			continue
		}
		merged = append(merged, haveRange)
	}

	for _, wantRange := range wantRanges {
		found := slices.ContainsFunc(merged, func(haveRange chunkRange) bool {
			return haveRange.first <= wantRange.first && wantRange.last <= haveRange.last
		})
		if !found {
			return false, nil
		}
	}

	return true, nil
}

// splitChunkList cuts a chunk list into pieces of at most limit bytes, each
// ending between two entries.
//
//nolint:unparam // the one production caller passes bitmapSetBitsLimit
func splitChunkList(chunks string, limit int) []string {
	var pieces []string
	piece := ""
	for entry := range strings.FieldsSeq(chunks) {
		if piece != "" && len(piece)+1+len(entry) > limit {
			pieces = append(pieces, piece)
			piece = ""
		}
		if piece != "" {
			piece += " "
		}
		piece += entry
	}
	if piece != "" {
		pieces = append(pieces, piece)
	}

	return pieces
}

// MDAttributePath is the sysfs path of an md array's attribute.
func MDAttributePath(mdDeviceName string, attribute string) string {
	return filepath.Join(blkid.SysfsClassPath, mdDeviceName, blkid.MDSysfsSubdir(mdDeviceName), attribute)
}

// SetBitmapBits writes a chunk list to an existing bitmap_set_bits attribute
// piece by piece. It never creates the file, so a stopped md array is an error.
func SetBitmapBits(attributePath string, chunks string) error {
	for _, piece := range splitChunkList(chunks, bitmapSetBitsLimit) {
		attribute, err := os.OpenFile(attributePath, os.O_WRONLY|os.O_TRUNC, 0) //nolint:gosec // sysfs path built by MDAttributePath
		if err != nil {
			return fmt.Errorf("open %s: %w", attributePath, err)
		}
		_, err = attribute.WriteString(piece)
		closeErr := attribute.Close()
		if err != nil {
			return fmt.Errorf("write %s: %w", attributePath, err)
		}
		if closeErr != nil {
			return fmt.Errorf("close %s: %w", attributePath, closeErr)
		}
	}

	return nil
}

// mergeMemberBitmap sets every chunk the partition's own bitmap marks dirty in
// the running md array's bitmap and reads it back. md catches a returning
// member up from the running bitmap alone, so it would never copy a chunk only
// the member wrote while apart. A partition md will not catch up by bitmap (no
// data, a spare role, below the events cleared mark) has nothing to merge.
//
//nolint:cyclop,funlen,gocognit,gocyclo // one step per read, each refusal returned
func mergeMemberBitmap(ctx context.Context, mdDeviceName string, partitionPath string) error {
	// mdadm cannot list a lockless bitmap's chunks: such an md array re-adds as before.
	if strings.Contains(readSysfsLine(MDAttributePath(mdDeviceName, "bitmap_type")), "[llbitmap]") {
		csilog.LogWarningS(ctx, "md array has a lockless bitmap; the returning partition's own writes are not merged", "partition", partitionPath, "mdDevice", mdDeviceName)

		return nil
	}
	partition := blkid.DeviceInfo{Name: filepath.Base(partitionPath)}
	superblock, err := partition.ExamineMDSuperblock(ctx)
	if err != nil {
		return fmt.Errorf("read the md superblock of %s: %w", partitionPath, err)
	}
	if superblock.IsEmpty() {
		return nil
	}
	if superblock.GetSuperblockSlot() < 0 {
		csilog.LogInfoS(ctx, "the returning partition has no active role and holds no data; nothing to merge", "partition", partitionPath, "mdDevice", mdDeviceName, "role", superblock.Role)

		return nil
	}
	partitionBitmap, err := ExamineBitmapExport(ctx, mdDeviceName, partitionPath, false)
	if err != nil {
		return err
	}

	devices, err := devicecache.GetDevices(ctx)
	if err != nil {
		return fmt.Errorf("read devices: %w", err)
	}
	deviceByName := make(map[string]blkid.DeviceInfo, len(devices))
	for _, device := range devices {
		deviceByName[device.Name] = device
	}
	mdDevice := deviceByName[mdDeviceName]
	// A local in-sync member before a remote one, the lowest name within each;
	// never the returning partition, whose name a dead member may still carry.
	memberName := ""
	for name, state := range mdDevice.MDMembers {
		if name == partition.Name || !HasMemberStateFlag(state, MemberStateInSync) {
			continue
		}
		local := deviceByName[name].NVMEoFQualifiedName == ""
		chosenLocal := memberName != "" && deviceByName[memberName].NVMEoFQualifiedName == ""
		if memberName == "" || (local && !chosenLocal) || (local == chosenLocal && name < memberName) {
			memberName = name
		}
	}
	if memberName == "" {
		return fmt.Errorf("%w: %s", errNoInSyncMember, mdDeviceName)
	}
	memberPath := filepath.Join("/dev", memberName)
	arrayBitmap, err := ExamineBitmapExport(ctx, mdDeviceName, memberPath, true)
	if err != nil {
		return err
	}
	if blkid.NormalizeMDUUID(arrayBitmap.UUID) != blkid.NormalizeMDUUID(mdDevice.MDUUID) {
		return fmt.Errorf("%w: %s reads bitmap %s, md array %s is %q", errWrongMemberBitmap, memberPath, arrayBitmap.UUID, mdDeviceName, mdDevice.MDUUID)
	}
	// Another md array's partition: mdadm adds it as a new member, a full copy.
	if partitionBitmap.UUID != arrayBitmap.UUID {
		csilog.LogInfoS(ctx, "the returning partition belongs to another md array; nothing to merge",
			"partition", partitionPath, "mdDevice", mdDeviceName, "partitionBitmapUUID", partitionBitmap.UUID, "arrayBitmapUUID", arrayBitmap.UUID)

		return nil
	}
	// md refuses a bitmap catch-up below the events cleared mark: a full copy follows.
	if superblock.Events < arrayBitmap.EventsCleared {
		csilog.LogInfoS(ctx, "the returning partition is older than the md array's bitmap; nothing to merge",
			"partition", partitionPath, "mdDevice", mdDeviceName, "events", superblock.Events, "eventsCleared", arrayBitmap.EventsCleared)

		return nil
	}

	// md changes the chunk size only when the md array grows, and refuses the
	// re-add of a member that missed the grow. A chunk past the end moves the
	// resync offset past the md array's end.
	if partitionBitmap.ChunkBytes != arrayBitmap.ChunkBytes {
		return fmt.Errorf("%w: %s has %d-byte chunks, md array %s %d-byte ones", errBitmapMismatch, partitionPath, partitionBitmap.ChunkBytes, mdDeviceName, arrayBitmap.ChunkBytes)
	}
	ranges, err := parseChunkList(partitionBitmap.DirtyChunks)
	if err != nil {
		return err
	}
	for _, dirtyRange := range ranges {
		if dirtyRange.last >= arrayBitmap.ChunkCount {
			return fmt.Errorf("%w: %s lists chunk %d, md array %s has %d", errBitmapMismatch, partitionPath, dirtyRange.last, mdDeviceName, arrayBitmap.ChunkCount)
		}
	}
	chunks := partitionBitmap.DirtyChunks
	if len(ranges) == 0 {
		csilog.LogInfoS(ctx, "the returning partition wrote nothing on its own; nothing to merge", "partition", partitionPath, "mdDevice", mdDeviceName)

		return nil
	}
	// The write leaves a resync owed, and a raid10 resync takes a member still
	// being rebuilt as its source: every member must be in sync or failed, or
	// the re-add waits for a later call. A resync over such members reads none
	// that is being rebuilt, and md seats no partition until it ends. Once a
	// resync is owed sync_action reads resync during a rebuild too, so only the
	// members can tell.
	syncActionPath := MDAttributePath(mdDeviceName, "sync_action")
	syncAction := readSysfsLine(syncActionPath)
	if syncAction != MDActionIdle && syncAction != MDActionResync {
		return fmt.Errorf("%w: %s reads sync_action %q", errMDArrayNotSettled, mdDeviceName, syncAction)
	}
	liveMembers, _ := blkid.MDDeviceMembersFromDir(filepath.Dir(syncActionPath))
	for name, state := range liveMembers {
		if !HasMemberStateFlag(state, MemberStateInSync) && !IsMemberFaulty(state) {
			return fmt.Errorf("%w: member %s of %s reads %q", errMDArrayNotSettled, name, mdDeviceName, state)
		}
	}
	err = SetBitmapBits(MDAttributePath(mdDeviceName, "bitmap_set_bits"), chunks)
	if err != nil {
		return err
	}
	// The attribute reports no parse error, so only a read-back proves the bits.
	readBack, err := ExamineBitmapExport(ctx, mdDeviceName, memberPath, true)
	if err != nil {
		return err
	}
	if readBack.UUID != arrayBitmap.UUID || readBack.ChunkBytes != arrayBitmap.ChunkBytes {
		return fmt.Errorf("%w: %s read back bitmap %s of %d-byte chunks", errWrongMemberBitmap, memberPath, readBack.UUID, readBack.ChunkBytes)
	}
	covered, err := ChunksCovered(readBack.DirtyChunks, chunks)
	if err != nil {
		return err
	}
	if !covered {
		return fmt.Errorf("%w: %s set %q, %s reads %q", errBitmapNotMerged, mdDeviceName, chunks, memberPath, readBack.DirtyChunks)
	}
	csilog.LogInfoS(ctx, "merged the returning partition's bitmap into the md array", "partition", partitionPath, "mdDevice", mdDeviceName, "chunks", chunks)

	return nil
}
