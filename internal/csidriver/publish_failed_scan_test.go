// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package csidriver //nolint:testpackage // it tests internal functions

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/apimachinery/pkg/types"

	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/volume"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

var errPublishScanFailed = errors.New("device scan failed")

// A lookup that failed says nothing of the md array. NodePublishVolume must
// not take it for a dead md array and unmount, stop and reassemble one that
// serves pods: it answers Unavailable and the publish is tried again.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestPublishDoesNotSelfHealOnAFailedLookup(t *testing.T) {
	steps := patchPublishedTarget(t, false)
	// The target is not bound yet, so the publish goes on to look the md array up.
	patches := gomonkey.ApplyFunc(volume.IsBindMountedFromSource, func(string, string) (bool, error) { return false, nil })
	patches.ApplyFunc(volume.FindMDDeviceByVolumeID, func(context.Context, string) (*blkid.DeviceInfo, error) {
		return nil, errPublishScanFailed
	})
	reassembled := false
	patches.ApplyFunc(volume.ReassembleMDDevice, func(context.Context, *k8s.Client, string, string, types.NamespacedName, time.Duration) (string, error) {
		reassembled = true

		return "md101", nil
	})
	t.Cleanup(patches.Reset)

	_, err := (&nodeServer{}).NodePublishVolume(context.Background(), publishRequest(t, false))
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("publish error = %v, want Unavailable", err)
	}
	if reassembled || len(*steps) != 0 {
		t.Fatalf("reassembled = %v, steps = %v; want the md array and the target left alone", reassembled, *steps)
	}
}
