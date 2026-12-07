// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package mdraid //nolint:testpackage // tests unexported parseBitmapExport, splitChunkList and mergeMemberBitmap

import (
	"cmp"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"

	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/csilog"
)

const capturedBitmapExport = `   MD_BITMAP_UUID=77777061:61614000:80000000:00000061
   MD_BITMAP_EVENTS=1
   MD_BITMAP_EVENTS_CLEARED=0
   MD_BITMAP_CHUNK_BYTES=4194304
   MD_BITMAP_SYNC_SECTORS=612352
   MD_BITMAP_CHUNK_COUNT=75
   MD_BITMAP_DIRTY_COUNT=75
   MD_BITMAP_DIRTY_CHUNKS='0-74'
`

func TestParseBitmapExport(t *testing.T) {
	t.Parallel()

	got, err := parseBitmapExport([]byte(capturedBitmapExport))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	want := BitmapExport{UUID: "77777061:61614000:80000000:00000061", ChunkBytes: 4194304, ChunkCount: 75, EventsCleared: 0, DirtyChunks: "0-74"}
	if got != want {
		t.Fatalf("parse = %+v, want %+v", got, want)
	}

	for _, line := range []string{"   MD_BITMAP_DIRTY_CHUNKS='0-74'\n", "   MD_BITMAP_CHUNK_COUNT=75\n"} {
		_, err = parseBitmapExport([]byte(strings.ReplaceAll(capturedBitmapExport, line, "")))
		if !errors.Is(err, ErrBitmapExportIncomplete) {
			t.Fatalf("without %q: err = %v, want ErrBitmapExportIncomplete", strings.TrimSpace(line), err)
		}
	}

	emptyDirty := strings.ReplaceAll(capturedBitmapExport, "'0-74'", "''")
	got, err = parseBitmapExport([]byte(emptyDirty))
	if err != nil {
		t.Fatalf("empty dirty list: %v", err)
	}
	if got.DirtyChunks != "" {
		t.Fatalf("DirtyChunks = %q, want empty", got.DirtyChunks)
	}
}

// A refused examine names mdadm's own reason, which it prints on stderr.
//
//nolint:paralleltest // t.Setenv replaces PATH for the whole process
func TestExamineBitmapExport_ErrorCarriesMdadmStderr(t *testing.T) {
	binDir := t.TempDir()
	script := "#!/bin/sh\necho 'mdadm: invalid bitmap magic 0x0, the bitmap file appears to be corrupted' >&2\nexit 1\n"
	err := os.WriteFile(filepath.Join(binDir, "mdadm"), []byte(script), 0o700) //nolint:gosec // a test-only executable in a temporary directory
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir)

	_, err = ExamineBitmapExport(t.Context(), "md101", "/dev/nvme0n1p1", false)
	if !errors.Is(err, ErrBitmapExportIncomplete) || !strings.Contains(err.Error(), "invalid bitmap magic") {
		t.Fatalf("err = %v, want ErrBitmapExportIncomplete carrying mdadm's stderr", err)
	}
}

func TestChunksCovered(t *testing.T) {
	t.Parallel()

	cases := []struct {
		have    string
		want    string
		covered bool
		wantErr bool
	}{
		{have: "0-9 20", want: "3 5-6 20", covered: true},
		{have: "0-9", want: "9-10", covered: false},
		{have: "0-4 5-9", want: "3-7", covered: true},
		{have: "", want: "", covered: true},
		{have: "x", want: "1", wantErr: true},
		{have: "1", want: "2-", wantErr: true},
	}
	for _, testCase := range cases {
		covered, err := ChunksCovered(testCase.have, testCase.want)
		if (err != nil) != testCase.wantErr {
			t.Fatalf("ChunksCovered(%q, %q) err = %v, wantErr %v", testCase.have, testCase.want, err, testCase.wantErr)
		}
		if covered != testCase.covered {
			t.Fatalf("ChunksCovered(%q, %q) = %v, want %v", testCase.have, testCase.want, covered, testCase.covered)
		}
	}
}

func TestSplitChunkList(t *testing.T) {
	t.Parallel()

	entries := make([]string, 0, 5451)
	for i := range 5451 {
		entries = append(entries, strconv.Itoa(i*3+100000))
	}
	list := strings.Join(entries, " ")

	pieces := splitChunkList(list, bitmapSetBitsLimit)
	if len(pieces) < 2 {
		t.Fatalf("got %d pieces, want several", len(pieces))
	}
	for _, piece := range pieces {
		if len(piece) >= 4096 {
			t.Fatalf("piece of %d bytes, want under 4096", len(piece))
		}
		if strings.HasPrefix(piece, " ") || strings.HasSuffix(piece, " ") || piece == "" {
			t.Fatalf("piece %q starts or ends outside an entry", piece)
		}
	}
	if joined := strings.Join(pieces, " "); joined != list {
		t.Fatal("pieces joined differ from the input")
	}
	if got := splitChunkList("", bitmapSetBitsLimit); len(got) != 0 {
		t.Fatalf("empty list gave %v, want no pieces", got)
	}
}

func TestSetBitmapBits_WritesEveryPieceAndCreatesNothing(t *testing.T) {
	t.Parallel()

	entries := make([]string, 0, 1500)
	for i := range 1500 {
		entries = append(entries, strconv.Itoa(i*3+100000))
	}
	list := strings.Join(entries, " ")
	pieces := splitChunkList(list, bitmapSetBitsLimit)

	attributePath := filepath.Join(t.TempDir(), "bitmap_set_bits")
	err := os.WriteFile(attributePath, nil, 0o600)
	if err != nil {
		t.Fatalf("create attribute stand-in: %v", err)
	}
	err = SetBitmapBits(attributePath, list)
	if err != nil {
		t.Fatalf("SetBitmapBits: %v", err)
	}
	content, err := os.ReadFile(attributePath) //nolint:gosec // test temp file
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if string(content) != pieces[len(pieces)-1] {
		t.Fatalf("file holds %q, want the last piece %q", content, pieces[len(pieces)-1])
	}

	missingPath := filepath.Join(t.TempDir(), "missing")
	err = SetBitmapBits(missingPath, list)
	if err == nil {
		t.Fatal("SetBitmapBits on a missing path returned nil")
	}
	_, err = os.Stat(missingPath)
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("SetBitmapBits created the file: stat err = %v", err)
	}
}

// mergeFixture fakes the reads mergeMemberBitmap makes: the md array's bitmap
// type, the partition's superblock, the scan's md array and members, both
// bitmap exports and the sysfs write; it keeps the log messages. Right before
// the write sysfs gives syncAction ("" stands for idle) and liveMembers (nil
// stands for members).
type mergeFixture struct {
	syncAction      string
	liveMembers     map[string]string
	bitmapType      string
	superblock      blkid.MDSuperblock
	superblockErr   error
	members         map[string]string
	remote          []string // member names imported over NVMe-oF
	partitionExport BitmapExport
	partitionErr    error
	arrayExport     BitmapExport
	arrayErr        error
	readBack        BitmapExport
	setErr          error
	written         []string
	exported        []string
	logged          []string
}

//nolint:funlen // one fake per read mergeMemberBitmap makes
func (fixture *mergeFixture) patch(t *testing.T) *gomonkey.Patches {
	t.Helper()
	patches := gomonkey.ApplyFunc(readSysfsLine, func(path string) string {
		if path == MDAttributePath("md127", "bitmap_type") {
			return fixture.bitmapType
		}
		if path == MDAttributePath("md127", "sync_action") {
			return cmp.Or(fixture.syncAction, MDActionIdle)
		}

		return ""
	})
	patches.ApplyFunc(blkid.MDDeviceMembersFromDir, func(mdDir string) (map[string]string, map[string]int) {
		if mdDir != "/sys/class/block/md127/md" {
			t.Errorf("member states read from %q, want the md array's own directory", mdDir)
		}
		if fixture.liveMembers != nil {
			return fixture.liveMembers, nil
		}

		return fixture.members, nil
	})
	patches.ApplyMethod(reflect.TypeFor[*blkid.DeviceInfo](), "ExamineMDSuperblock",
		func(_ *blkid.DeviceInfo, _ context.Context) (blkid.MDSuperblock, error) {
			return fixture.superblock, fixture.superblockErr
		})
	patches.ApplyFunc(devicecache.GetDevices, func(_ context.Context) ([]blkid.DeviceInfo, error) {
		devices := make([]blkid.DeviceInfo, 0, 2+len(fixture.members))
		devices = append(devices,
			blkid.DeviceInfo{Name: "md126", MDUUID: "88888061-6161-4000-8000-000000000061", MDMembers: map[string]string{"nvme7n1p1": "in_sync"}},
			blkid.DeviceInfo{Name: "md127", MDUUID: "77777061-6161-4000-8000-000000000061", MDMembers: fixture.members})
		for name := range fixture.members {
			device := blkid.DeviceInfo{Name: name}
			if slices.Contains(fixture.remote, name) {
				device.NVMEoFQualifiedName = "nqn.2025-12.io.meshstor:tcp:node-other:node-this"
			}
			devices = append(devices, device)
		}

		return devices, nil
	})
	patches.ApplyFunc(ExamineBitmapExport, func(_ context.Context, _ string, partitionPath string, force bool) (BitmapExport, error) {
		fixture.exported = append(fixture.exported, partitionPath+" force="+strconv.FormatBool(force))
		if !force {
			return fixture.partitionExport, fixture.partitionErr
		}
		if len(fixture.written) > 0 {
			return fixture.readBack, nil
		}

		return fixture.arrayExport, fixture.arrayErr
	})
	patches.ApplyFunc(SetBitmapBits, func(attributePath string, chunks string) error {
		fixture.written = append(fixture.written, attributePath+": "+chunks)

		return fixture.setErr
	})
	patches.ApplyFunc(csilog.LogInfoS, func(_ context.Context, message string, _ ...any) {
		fixture.logged = append(fixture.logged, message)
	})
	patches.ApplyFunc(csilog.LogWarningS, func(_ context.Context, message string, _ ...any) {
		fixture.logged = append(fixture.logged, message)
	})

	return patches
}

//nolint:funlen,maintidx,paralleltest // table of fixtures; gomonkey patches are process-wide
func TestMergeMemberBitmap(t *testing.T) {
	const arrayUUID = "77777061:61614000:80000000:00000061"
	const chunk = 128 << 20
	// nvme10n1 sorts first but is remote: the local nvme1n1p3 is read.
	inSync := map[string]string{"nvme10n1": "in_sync", "nvme1n1p3": "in_sync", "nvme2n1": "faulty"}
	remote := []string{"nvme10n1"}
	ran := blkid.MDSuperblock{Events: 90, Role: "Active device 0"}
	bitmap := func(chunks string) BitmapExport {
		return BitmapExport{UUID: arrayUUID, ChunkBytes: chunk, ChunkCount: 8, EventsCleared: 40, DirtyChunks: chunks}
	}
	otherArray := bitmap("2")
	otherArray.UUID = "88888061:61614000:80000000:00000061"
	clearedPast := bitmap("0")
	clearedPast.EventsCleared = 91
	otherChunk := bitmap("0 2 5-7")
	otherChunk.ChunkBytes = 64 << 20
	partitionRead := "/dev/nvme5n1 force=false"
	memberRead := "/dev/nvme1n1p3 force=true"
	written := "/sys/class/block/md127/md/bitmap_set_bits: 2 5-6"
	// A re-add that merges nothing says why, so its log tells the case apart.
	noRole := "the returning partition has no active role and holds no data; nothing to merge"
	lockless := "md array has a lockless bitmap; the returning partition's own writes are not merged"
	otherOwner := "the returning partition belongs to another md array; nothing to merge"
	belowCleared := "the returning partition is older than the md array's bitmap; nothing to merge"
	clean := "the returning partition wrote nothing on its own; nothing to merge"
	merged := "merged the returning partition's bitmap into the md array"
	cases := []struct {
		name         string
		fixture      mergeFixture
		wantErr      bool
		wantWritten  []string
		wantExported []string
		wantLogged   []string
	}{
		{
			name:    "a blank partition has nothing to merge",
			fixture: mergeFixture{superblock: blkid.MDSuperblock{Events: blkid.EventsNone}, members: inSync, remote: remote},
		},
		{
			name:    "a superblock that never ran has nothing to merge",
			fixture: mergeFixture{superblock: blkid.MDSuperblock{Events: 0, Role: "Active device 0"}, members: inSync, remote: remote},
		},
		{
			name:       "a spare role holds no data and has nothing to merge",
			fixture:    mergeFixture{superblock: blkid.MDSuperblock{Events: 5, Role: "spare"}, members: inSync, remote: remote},
			wantLogged: []string{noRole},
		},
		{
			name:       "an md array with a lockless bitmap is not merged",
			fixture:    mergeFixture{bitmapType: "none bitmap [llbitmap]", superblock: ran, members: inSync, remote: remote},
			wantLogged: []string{lockless},
		},
		{
			name:    "an unreadable superblock refuses",
			fixture: mergeFixture{superblock: blkid.MDSuperblock{Events: blkid.EventsUnknown}, superblockErr: blkid.ErrSuperblockUnreadable, members: inSync},
			wantErr: true,
		},
		{
			name:         "an unreadable partition bitmap refuses",
			fixture:      mergeFixture{bitmapType: "none [bitmap] llbitmap", superblock: ran, members: inSync, remote: remote, partitionErr: ErrBitmapExportIncomplete},
			wantErr:      true,
			wantExported: []string{partitionRead},
		},
		{
			name:         "an md array with no in-sync member refuses",
			fixture:      mergeFixture{superblock: ran, members: map[string]string{"nvme2n1": "faulty"}, partitionExport: bitmap("2")},
			wantErr:      true,
			wantExported: []string{partitionRead},
		},
		{
			name:         "the returning partition itself is never read as the md array's member",
			fixture:      mergeFixture{superblock: ran, members: map[string]string{"nvme5n1": "in_sync"}, partitionExport: bitmap("2")},
			wantErr:      true,
			wantExported: []string{partitionRead},
		},
		{
			name:         "an md array with only a remote in-sync member is read there",
			fixture:      mergeFixture{superblock: ran, members: map[string]string{"nvme10n1": "in_sync"}, remote: remote, arrayExport: bitmap("0"), partitionExport: bitmap("")},
			wantExported: []string{partitionRead, "/dev/nvme10n1 force=true"},
			wantLogged:   []string{clean},
		},
		{
			name:         "an unreadable md array bitmap refuses",
			fixture:      mergeFixture{superblock: ran, members: inSync, remote: remote, arrayErr: ErrBitmapExportIncomplete, partitionExport: bitmap("2")},
			wantErr:      true,
			wantExported: []string{partitionRead, memberRead},
		},
		{
			name:         "a member bitmap of another md array refuses",
			fixture:      mergeFixture{superblock: ran, members: inSync, remote: remote, arrayExport: otherArray, partitionExport: bitmap("2")},
			wantErr:      true,
			wantExported: []string{partitionRead, memberRead},
		},
		{
			name:         "another md array's partition has nothing to merge",
			fixture:      mergeFixture{superblock: ran, members: inSync, remote: remote, arrayExport: bitmap("0"), partitionExport: otherArray},
			wantExported: []string{partitionRead, memberRead},
			wantLogged:   []string{otherOwner},
		},
		{
			name:         "a partition below the events cleared mark has nothing to merge",
			fixture:      mergeFixture{superblock: ran, members: inSync, remote: remote, arrayExport: clearedPast, partitionExport: bitmap("2")},
			wantExported: []string{partitionRead, memberRead},
			wantLogged:   []string{belowCleared},
		},
		{
			name:         "a clean partition bitmap writes nothing",
			fixture:      mergeFixture{superblock: ran, members: inSync, remote: remote, arrayExport: bitmap("0"), partitionExport: bitmap("")},
			wantExported: []string{partitionRead, memberRead},
			wantLogged:   []string{clean},
		},
		{
			name:         "a partition bitmap of another chunk size refuses",
			fixture:      mergeFixture{superblock: ran, members: inSync, remote: remote, arrayExport: bitmap("0"), partitionExport: otherChunk},
			wantErr:      true,
			wantExported: []string{partitionRead, memberRead},
		},
		{
			name:         "a chunk past the running bitmap's end refuses",
			fixture:      mergeFixture{superblock: ran, members: inSync, remote: remote, arrayExport: bitmap("0"), partitionExport: bitmap("2 5-8")},
			wantErr:      true,
			wantExported: []string{partitionRead, memberRead},
		},
		{
			name:         "a malformed partition chunk list refuses",
			fixture:      mergeFixture{superblock: ran, members: inSync, remote: remote, arrayExport: bitmap("0"), partitionExport: bitmap("6-5")},
			wantErr:      true,
			wantExported: []string{partitionRead, memberRead},
		},
		{
			name: "a rebuild that runs refuses and writes nothing",
			fixture: mergeFixture{
				syncAction: "recover", liveMembers: map[string]string{"nvme10n1": "in_sync", "nvme1n1p3": "in_sync", "nvme3n1": "spare"},
				superblock: ran, members: inSync, remote: remote, arrayExport: bitmap("0"), partitionExport: bitmap("2 5-6"),
			},
			wantErr:      true,
			wantExported: []string{partitionRead, memberRead},
		},
		{
			// md seats the returning partition only once the resync ends.
			name:         "a resync over members all in sync writes",
			fixture:      mergeFixture{syncAction: "resync", superblock: ran, members: inSync, remote: remote, arrayExport: bitmap("0"), partitionExport: bitmap("2 5-6"), readBack: bitmap("0 2 5-7")},
			wantWritten:  []string{written},
			wantExported: []string{partitionRead, memberRead, memberRead},
			wantLogged:   []string{merged},
		},
		{
			// Once a resync is owed, sync_action reads resync while md rebuilds a seated member.
			name: "a resync with a seated member not in sync refuses and writes nothing",
			fixture: mergeFixture{
				syncAction: "resync", liveMembers: map[string]string{"nvme10n1": "in_sync", "nvme1n1p3": "in_sync", "nvme3n1": "spare"},
				superblock: ran, members: inSync, remote: remote, arrayExport: bitmap("0"), partitionExport: bitmap("2 5-6"),
			},
			wantErr:      true,
			wantExported: []string{partitionRead, memberRead},
		},
		{
			name:         "a check that runs refuses and writes nothing",
			fixture:      mergeFixture{syncAction: "check", superblock: ran, members: inSync, remote: remote, arrayExport: bitmap("0"), partitionExport: bitmap("2 5-6")},
			wantErr:      true,
			wantExported: []string{partitionRead, memberRead},
		},
		{
			name:         "a frozen md array refuses and writes nothing",
			fixture:      mergeFixture{syncAction: "frozen", superblock: ran, members: inSync, remote: remote, arrayExport: bitmap("0"), partitionExport: bitmap("2 5-6")},
			wantErr:      true,
			wantExported: []string{partitionRead, memberRead},
		},
		{
			// md has seated the member and not yet started its rebuild.
			name: "an idle md array with a seated member not in sync refuses and writes nothing",
			fixture: mergeFixture{
				liveMembers: map[string]string{"nvme10n1": "in_sync", "nvme1n1p3": "in_sync", "nvme3n1": "spare"},
				superblock:  ran, members: inSync, remote: remote, arrayExport: bitmap("0"), partitionExport: bitmap("2 5-6"),
			},
			wantErr:      true,
			wantExported: []string{partitionRead, memberRead},
		},
		{
			// md seats a waiting spare into the returning partition's free slot at any moment.
			name: "an idle md array with a member in no slot refuses and writes nothing",
			fixture: mergeFixture{
				liveMembers: map[string]string{"nvme10n1": "in_sync", "nvme1n1p3": "in_sync", "nvme3n1": blkid.MDMemberStateIdleSpare},
				superblock:  ran, members: inSync, remote: remote, arrayExport: bitmap("0"), partitionExport: bitmap("2 5-6"),
			},
			wantErr:      true,
			wantExported: []string{partitionRead, memberRead},
		},
		{
			name: "a member added since the scan is seen and refuses",
			fixture: mergeFixture{
				liveMembers: map[string]string{"nvme10n1": "in_sync", "nvme1n1p3": "in_sync", "nvme2n1": "faulty", "nvme4n1": "spare,replacement"},
				superblock:  ran, members: inSync, remote: remote, arrayExport: bitmap("0"), partitionExport: bitmap("2 5-6"),
			},
			wantErr:      true,
			wantExported: []string{partitionRead, memberRead},
		},
		{
			name: "a failed member and one whose device is gone do not hold the merge",
			fixture: mergeFixture{
				liveMembers: map[string]string{"nvme10n1": "in_sync,write_mostly", "nvme1n1p3": "in_sync", "nvme2n1": "faulty", "nvme6n1": blkid.MDMemberStateMissing},
				superblock:  ran, members: inSync, remote: remote, arrayExport: bitmap("0"), partitionExport: bitmap("2 5-6"), readBack: bitmap("0 2 5-7"),
			},
			wantWritten:  []string{written},
			wantExported: []string{partitionRead, memberRead, memberRead},
			wantLogged:   []string{merged},
		},
		{
			name: "a partition with nothing to merge is not held by a rebuild",
			fixture: mergeFixture{
				syncAction: "recover", liveMembers: map[string]string{"nvme1n1p3": "in_sync", "nvme3n1": "spare"},
				superblock: ran, members: inSync, remote: remote, arrayExport: bitmap("0"), partitionExport: bitmap(""),
			},
			wantExported: []string{partitionRead, memberRead},
			wantLogged:   []string{clean},
		},
		{
			name:         "dirty chunks are written and read back from a local in-sync member",
			fixture:      mergeFixture{superblock: ran, members: inSync, remote: remote, arrayExport: bitmap("0"), partitionExport: bitmap("2 5-6"), readBack: bitmap("0 2 5-7")},
			wantWritten:  []string{written},
			wantExported: []string{partitionRead, memberRead, memberRead},
			wantLogged:   []string{merged},
		},
		{
			name:         "a failed write refuses",
			fixture:      mergeFixture{superblock: ran, members: inSync, remote: remote, arrayExport: bitmap("0"), partitionExport: bitmap("2 5-6"), setErr: os.ErrPermission},
			wantErr:      true,
			wantWritten:  []string{written},
			wantExported: []string{partitionRead, memberRead},
		},
		{
			name:         "a read-back that misses a chunk refuses",
			fixture:      mergeFixture{superblock: ran, members: inSync, remote: remote, arrayExport: bitmap("0"), partitionExport: bitmap("2 5-6"), readBack: bitmap("0 2 5")},
			wantErr:      true,
			wantWritten:  []string{written},
			wantExported: []string{partitionRead, memberRead, memberRead},
		},
		{
			name:         "a read-back of another bitmap refuses",
			fixture:      mergeFixture{superblock: ran, members: inSync, remote: remote, arrayExport: bitmap("0"), partitionExport: bitmap("2 5-6"), readBack: otherChunk},
			wantErr:      true,
			wantWritten:  []string{written},
			wantExported: []string{partitionRead, memberRead, memberRead},
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			fixture := testCase.fixture
			patches := fixture.patch(t)
			defer patches.Reset()

			err := mergeMemberBitmap(t.Context(), "md127", "/dev/nvme5n1")
			if (err != nil) != testCase.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, testCase.wantErr)
			}
			if !slices.Equal(fixture.written, testCase.wantWritten) {
				t.Errorf("written %q, want %q", fixture.written, testCase.wantWritten)
			}
			if !slices.Equal(fixture.exported, testCase.wantExported) {
				t.Errorf("exported %q, want %q", fixture.exported, testCase.wantExported)
			}
			if !slices.Equal(fixture.logged, testCase.wantLogged) {
				t.Errorf("logged %q, want %q", fixture.logged, testCase.wantLogged)
			}
		})
	}
}

// An mdadm stuck on a device that does not answer is given up at the bound.
// The fake leaves a child holding its output open, as a D-state read keeps the
// wait open past the kill.
//
//nolint:paralleltest // t.Setenv and the bound are process-wide
func TestExamineBitmapExport_GivesUpAtTheBound(t *testing.T) {
	binDir := t.TempDir()
	err := os.WriteFile(filepath.Join(binDir, "mdadm"), []byte("#!/bin/sh\n/bin/sleep 30 &\nwait\n"), 0o700) //nolint:gosec // a test-only executable in a temporary directory
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir)
	original := bitmapExportTimeout
	bitmapExportTimeout = 100 * time.Millisecond
	t.Cleanup(func() { bitmapExportTimeout = original })

	began := time.Now()
	_, err = ExamineBitmapExport(t.Context(), "md101", "/dev/nvme0n1p1", true)
	if !errors.Is(err, ErrBitmapExportIncomplete) || time.Since(began) > 5*time.Second {
		t.Fatalf("err = %v after %v, want ErrBitmapExportIncomplete at the bound", err, time.Since(began))
	}
}

// AddMember merges before every --re-add and unpinned --add, runs no mdadm
// when the merge refuses, and leaves a pinned add (a full copy) alone.
//
//nolint:paralleltest // gomonkey patches and t.Setenv are process-wide
func TestAddMember_MergesBeforeAnAddMdCatchesUpByBitmap(t *testing.T) {
	binDir := t.TempDir()
	calls := filepath.Join(binDir, "calls")
	script := "#!/bin/sh\necho \"mdadm $*\" >>" + calls + "\n"
	err := os.WriteFile(filepath.Join(binDir, "mdadm"), []byte(script), 0o700) //nolint:gosec // a test-only executable in a temporary directory
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir)

	cases := []struct {
		name      string
		reAdd     bool
		slot      int
		mergeErr  error
		wantMerge bool
		wantErr   bool
		wantCall  string
	}{
		{name: "re-add merges first", reAdd: true, slot: -1, wantMerge: true, wantCall: "mdadm --subsys=md --verbose --manage --re-add /dev/md127 /dev/nvme5n1\n"},
		{name: "unpinned add merges first", reAdd: false, slot: -1, wantMerge: true, wantCall: "mdadm --subsys=md --verbose --manage --add /dev/md127 /dev/nvme5n1\n"},
		{name: "pinned add does not merge", reAdd: false, slot: 1, wantCall: "mdadm --subsys=md --verbose --manage --add /dev/md127 --slot 1 /dev/nvme5n1\n"},
		{name: "a refused merge runs no mdadm", reAdd: true, slot: -1, mergeErr: errBitmapNotMerged, wantMerge: true, wantErr: true},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			_ = os.Remove(calls)
			merged := false
			patches := gomonkey.ApplyFunc(blkid.IsMDDeviceProvenNotBroken, func(_ context.Context, _ string) bool { return true })
			patches.ApplyFunc(mergeMemberBitmap, func(_ context.Context, _ string, _ string) error {
				merged = true
				_, statErr := os.Stat(calls)
				if statErr == nil {
					t.Error("mdadm ran before the merge")
				}

				return testCase.mergeErr
			})
			defer patches.Reset()

			err := AddMember(t.Context(), "md127", "/dev/nvme5n1", testCase.reAdd, testCase.slot)
			if (err != nil) != testCase.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, testCase.wantErr)
			}
			if merged != testCase.wantMerge {
				t.Errorf("merged = %v, want %v", merged, testCase.wantMerge)
			}
			got, _ := os.ReadFile(calls) //nolint:gosec // test temp file
			if string(got) != testCase.wantCall {
				t.Errorf("mdadm calls %q, want %q", got, testCase.wantCall)
			}
		})
	}
}
