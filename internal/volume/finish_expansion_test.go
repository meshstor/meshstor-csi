// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume //nolint:testpackage // stubs FindMDDeviceByVolumeID with the package's own types

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/agiledragon/gomonkey/v2"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/goparted"
)

const (
	finishTargetSize    = 1 << 30
	finishOffsetSectors = 264192 // 129 MiB, the largest data offset mdadm chooses
)

// stagedMember is one dev-<name> directory of a staged md array.
type stagedMember struct {
	state     string // "" = the attribute cannot be read
	offset    string // in sectors, "" = the attribute cannot be read
	noBlock   bool   // the block device is gone
	slotIsOut bool   // md took the slot away
	isSmall   bool   // the partition has the size before the resize
}

// stageMDArray writes the sysfs directory of an md array to a temporary
// directory and makes the driver read md5 there. It returns the directory.
func stageMDArray(t *testing.T, patches *gomonkey.Patches, members map[string]stagedMember) string {
	t.Helper()
	mdDirectory := t.TempDir()
	write := func(path string, content string) {
		err := os.WriteFile(filepath.Join(mdDirectory, path), []byte(content+"\n"), 0o600)
		if err != nil {
			t.Fatal(err)
		}
	}
	slot := 0
	for name, member := range members {
		err := os.Mkdir(filepath.Join(mdDirectory, "dev-"+name), 0o700)
		if err != nil {
			t.Fatal(err)
		}
		if member.state != "" {
			write("dev-"+name+"/state", member.state)
		}
		if member.offset != "" {
			write("dev-"+name+"/offset", member.offset)
		}
		if !member.noBlock {
			write("dev-"+name+"/block", "")
		}
		slotText := strconv.Itoa(slot)
		if member.slotIsOut {
			slotText = "none"
		}
		write("dev-"+name+"/slot", slotText)
		slot++
	}
	patches.ApplyFunc(mdraid.MDAttributePath, func(_ string, attribute string) string {
		return filepath.Join(mdDirectory, attribute)
	})
	patches.ApplyFunc(FindMDDeviceByVolumeID, func(_ context.Context, _ string) (*blkid.DeviceInfo, error) {
		return &blkid.DeviceInfo{Name: "md5"}, nil
	})
	patches.ApplyFunc(blkid.GetDeviceSize, func(name string) uint64 {
		if members[name].isSmall {
			return finishTargetSize - 256<<20
		}

		return finishTargetSize
	})

	return mdDirectory
}

func finishVolumeCR(replicaCount int, stripeWidth int) *meshstorv1.MeshStorVolume {
	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = "pvc-finish"
	volumeCR.Spec.ReplicaCount = replicaCount
	volumeCR.Spec.StripeWidth = stripeWidth

	return volumeCR
}

// mdadm --grow returns 0 also when a smaller member keeps the md array at its
// old size. The resize must stay open then, and XFS must not be told to grow.
func TestFinishExpansion_ChecksTheSizeAfterTheGrow(t *testing.T) { //nolint:paralleltest // gomonkey
	const (
		offsetBytes = finishOffsetSectors << 9
		fullKiB     = (finishTargetSize - offsetBytes) >> 10
		oldKiB      = (finishTargetSize - 256<<20 - offsetBytes) >> 10 // a resize grows a partition by 256 MiB at least
	)
	offset := strconv.Itoa(finishOffsetSectors)
	tests := []struct {
		name          string
		componentSize string // in KiB after the grow, "" = the attribute cannot be read
		offsetB       string
		wantErr       bool
	}{
		{name: "full size", componentSize: strconv.Itoa(fullKiB), offsetB: offset},
		{name: "rounded down to a raid10 chunk", componentSize: strconv.Itoa(fullKiB - 63), offsetB: offset},
		{name: "larger than asked", componentSize: strconv.Itoa(fullKiB + 4096), offsetB: offset},
		{name: "not grown", componentSize: strconv.Itoa(oldKiB), offsetB: offset, wantErr: true},
		{name: "not grown, one small offset", componentSize: strconv.Itoa(oldKiB), offsetB: "2048", wantErr: true},
		{name: "partly grown", componentSize: strconv.Itoa(fullKiB - 64<<10), offsetB: offset, wantErr: true},
		{name: "unreadable size", componentSize: "", offsetB: offset, wantErr: true},
		{name: "size is not a number", componentSize: "none", offsetB: offset, wantErr: true},
		{name: "unreadable offset", componentSize: strconv.Itoa(fullKiB), offsetB: "", wantErr: true},
	}
	for _, tt := range tests { //nolint:paralleltest // gomonkey
		t.Run(tt.name, func(t *testing.T) {
			patches := gomonkey.NewPatches()
			t.Cleanup(patches.Reset)
			mdDirectory := stageMDArray(t, patches, map[string]stagedMember{
				"nvme0n1p1": {state: "in_sync", offset: offset},
				"nvme5n1":   {state: "in_sync", offset: tt.offsetB},
			})
			patches.ApplyFunc(mdraid.Grow, func(_ context.Context, _ string) error {
				if tt.componentSize == "" {
					return nil
				}

				return os.WriteFile(filepath.Join(mdDirectory, "component_size"), []byte(tt.componentSize+"\n"), 0o600)
			})
			growXFSCalls := 0
			patches.ApplyFunc(goparted.GrowXFS, func(_ context.Context, _ string) error {
				growXFSCalls++

				return nil
			})

			err := FinishExpansion(context.Background(), finishVolumeCR(2, 1), finishTargetSize, "/mnt/pvc-finish")
			if (err != nil) != tt.wantErr {
				t.Fatalf("error %v, want an error: %v", err, tt.wantErr)
			}
			wantGrowXFSCalls := 1
			if tt.wantErr {
				wantGrowXFSCalls = 0
			}
			if growXFSCalls != wantGrowXFSCalls {
				t.Fatalf("GrowXFS called %d times, want %d", growXFSCalls, wantGrowXFSCalls)
			}
		})
	}
}

// A repeated call finds nothing left to grow. It must succeed, or the resize
// would never end.
func TestFinishExpansion_RepeatedCallSucceeds(t *testing.T) { //nolint:paralleltest // gomonkey
	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	offset := strconv.Itoa(finishOffsetSectors)
	mdDirectory := stageMDArray(t, patches, map[string]stagedMember{
		"nvme0n1p1": {state: "in_sync", offset: offset},
		"nvme5n1":   {state: "in_sync", offset: offset},
	})
	err := os.WriteFile(filepath.Join(mdDirectory, "component_size"), []byte(strconv.Itoa((finishTargetSize-finishOffsetSectors<<9)>>10)), 0o600)
	if err != nil {
		t.Fatal(err)
	}
	patches.ApplyFunc(mdraid.Grow, func(_ context.Context, _ string) error { return nil })
	patches.ApplyFunc(goparted.GrowXFS, func(_ context.Context, _ string) error { return nil })

	for call := range 2 {
		err = FinishExpansion(context.Background(), finishVolumeCR(2, 1), finishTargetSize, "/mnt/pvc-finish")
		if err != nil {
			t.Fatalf("call %d: %v", call+1, err)
		}
	}
}

// Between the caller's check and the grow a partition can join, start to be
// replaced, or drop. A grow during a rebuild makes a raid10 resync from its
// lowest slot, which copies a blank partition over a complete one, so mdadm
// must not run then.
func TestFinishExpansion_ChecksTheMembersBeforeTheGrow(t *testing.T) { //nolint:funlen,paralleltest // the length is the table of cases; gomonkey
	offset := strconv.Itoa(finishOffsetSectors)
	whole := stagedMember{state: "in_sync", offset: offset}
	tests := []struct {
		name         string
		replicaCount int
		stripeWidth  int
		members      map[string]stagedMember
		wantGrow     bool
	}{
		{name: "raid1 whole", replicaCount: 2, stripeWidth: 1, members: map[string]stagedMember{"a": whole, "b": whole}, wantGrow: true},
		{name: "raid10 whole", replicaCount: 2, stripeWidth: 2, members: map[string]stagedMember{"a1": whole, "a2": whole, "b1": whole, "b2": whole}, wantGrow: true},
		{name: "one replica, raid1 whole", replicaCount: 1, stripeWidth: 1, members: map[string]stagedMember{"a": whole}, wantGrow: true},
		{name: "one replica, raid10 whole", replicaCount: 1, stripeWidth: 2, members: map[string]stagedMember{"a1": whole, "a2": whole}, wantGrow: true},
		{name: "unset stripe width counts as 1", replicaCount: 2, stripeWidth: 0, members: map[string]stagedMember{"a": whole, "b": whole}, wantGrow: true},
		{
			// The kernel never clears the flag of a replacement that failed.
			name: "left-over want_replacement", replicaCount: 2, stripeWidth: 1,
			members:  map[string]stagedMember{"a": {state: "in_sync,want_replacement", offset: offset}, "b": whole},
			wantGrow: true,
		},
		{name: "one replica, a blank partition joined", replicaCount: 1, stripeWidth: 2, members: map[string]stagedMember{"a1": whole, "a2": whole, "c1": {state: "spare", offset: offset}}},
		{name: "one partition is rebuilt", replicaCount: 2, stripeWidth: 2, members: map[string]stagedMember{"a1": whole, "a2": whole, "b1": whole, "b2": {state: "spare", offset: offset}}},
		{
			name: "one partition is being replaced", replicaCount: 2, stripeWidth: 1,
			members: map[string]stagedMember{"a": {state: "in_sync,want_replacement", offset: offset}, "b": whole, "c": {state: "spare,replacement", offset: offset}},
		},
		{name: "one more partition, all in sync", replicaCount: 1, stripeWidth: 1, members: map[string]stagedMember{"a": whole, "c": whole}},
		{name: "one partition is faulty", replicaCount: 2, stripeWidth: 1, members: map[string]stagedMember{"a": whole, "b": {state: "faulty", offset: offset, slotIsOut: true}}},
		{
			name: "one faulty partition lost its device", replicaCount: 2, stripeWidth: 1,
			members: map[string]stagedMember{"a": whole, "b": whole, "old": {state: "faulty", offset: offset, noBlock: true, slotIsOut: true}},
		},
		{name: "one partition lost its device", replicaCount: 2, stripeWidth: 1, members: map[string]stagedMember{"a": whole, "b": {state: "in_sync", offset: offset, noBlock: true}}},
		{name: "one partition is missing", replicaCount: 2, stripeWidth: 1, members: map[string]stagedMember{"a": whole}},
		{name: "one partition has the old size", replicaCount: 2, stripeWidth: 1, members: map[string]stagedMember{"a": whole, "b": {state: "in_sync", offset: offset, isSmall: true}}},
		{name: "one state is unreadable", replicaCount: 2, stripeWidth: 1, members: map[string]stagedMember{"a": whole, "b": {offset: offset}}},
		{name: "nothing is readable", replicaCount: 2, stripeWidth: 1},
	}
	for _, tt := range tests { //nolint:paralleltest // gomonkey
		t.Run(tt.name, func(t *testing.T) {
			patches := gomonkey.NewPatches()
			t.Cleanup(patches.Reset)
			mdDirectory := stageMDArray(t, patches, tt.members)
			err := os.WriteFile(filepath.Join(mdDirectory, "component_size"), []byte(strconv.Itoa(finishTargetSize>>10)), 0o600)
			if err != nil {
				t.Fatal(err)
			}
			growCalls, growXFSCalls := 0, 0
			patches.ApplyFunc(mdraid.Grow, func(_ context.Context, _ string) error {
				growCalls++

				return nil
			})
			patches.ApplyFunc(goparted.GrowXFS, func(_ context.Context, _ string) error {
				growXFSCalls++

				return nil
			})

			err = FinishExpansion(context.Background(), finishVolumeCR(tt.replicaCount, tt.stripeWidth), finishTargetSize, "/mnt/pvc-finish")
			wantCalls := 0
			if tt.wantGrow {
				wantCalls = 1
			}
			if (err == nil) != tt.wantGrow || growCalls != wantCalls || growXFSCalls != wantCalls {
				t.Fatalf("error %v, %d md grows, %d XFS grows; want %d of each", err, growCalls, growXFSCalls, wantCalls)
			}
		})
	}
}
