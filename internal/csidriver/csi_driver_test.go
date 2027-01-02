// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package csidriver //nolint:testpackage // it tests internal functions

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
)

func TestParseEndpoint(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name           string
		endpoint       string
		expectedScheme string
		expectError    bool
	}{
		{
			name:           "tcp_endpoint",
			endpoint:       "tcp://127.0.0.1:10000",
			expectedScheme: "tcp",
		},
		{
			name:           "unix_endpoint",
			endpoint:       "unix:///tmp/test.sock",
			expectedScheme: "unix",
		},
		{
			name:        "unsupported_protocol",
			endpoint:    "http://example.com",
			expectError: true,
		},
		{
			name:        "invalid_url",
			endpoint:    "://invalid",
			expectError: true,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			scheme, _, err := parseEndpoint(testCase.endpoint)
			if testCase.expectError {
				if err == nil {
					t.Fatal("expected error, got nil")
				}

				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if scheme != testCase.expectedScheme {
				t.Fatalf("scheme=%q, want %q", scheme, testCase.expectedScheme)
			}
		})
	}
}

//nolint:funlen // table-driven test
func TestValidateVolumeCapability(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name         string
		capability   *csi.VolumeCapability
		expectedCode codes.Code
	}{
		{
			name:         "nil_capability",
			capability:   nil,
			expectedCode: codes.InvalidArgument,
		},
		{
			name:         "nil_access_mode",
			capability:   &csi.VolumeCapability{},
			expectedCode: codes.InvalidArgument,
		},
		{
			name: "unsupported_access_mode",
			capability: &csi.VolumeCapability{
				AccessMode: &csi.VolumeCapability_AccessMode{
					Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER,
				},
				AccessType: &csi.VolumeCapability_Mount{
					Mount: &csi.VolumeCapability_MountVolume{},
				},
			},
			expectedCode: codes.InvalidArgument,
		},
		{
			name: "no_access_type",
			capability: &csi.VolumeCapability{
				AccessMode: &csi.VolumeCapability_AccessMode{
					Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
				},
			},
			expectedCode: codes.InvalidArgument,
		},
		{
			name: "block_not_supported",
			capability: &csi.VolumeCapability{
				AccessMode: &csi.VolumeCapability_AccessMode{
					Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
				},
				AccessType: &csi.VolumeCapability_Block{
					Block: &csi.VolumeCapability_BlockVolume{},
				},
			},
			expectedCode: codes.InvalidArgument,
		},
		{
			name: "unsupported_fs_type",
			capability: &csi.VolumeCapability{
				AccessMode: &csi.VolumeCapability_AccessMode{
					Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
				},
				AccessType: &csi.VolumeCapability_Mount{
					Mount: &csi.VolumeCapability_MountVolume{FsType: "ext4"},
				},
			},
			expectedCode: codes.InvalidArgument,
		},
		{
			name: "valid_xfs_mount",
			capability: &csi.VolumeCapability{
				AccessMode: &csi.VolumeCapability_AccessMode{
					Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
				},
				AccessType: &csi.VolumeCapability_Mount{
					Mount: &csi.VolumeCapability_MountVolume{FsType: "xfs"},
				},
			},
			expectedCode: codes.OK,
		},
		{
			name: "valid_empty_fs_type",
			capability: &csi.VolumeCapability{
				AccessMode: &csi.VolumeCapability_AccessMode{
					Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
				},
				AccessType: &csi.VolumeCapability_Mount{
					Mount: &csi.VolumeCapability_MountVolume{},
				},
			},
			expectedCode: codes.OK,
		},
		{
			name: "valid_reader_only",
			capability: &csi.VolumeCapability{
				AccessMode: &csi.VolumeCapability_AccessMode{
					Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_READER_ONLY,
				},
				AccessType: &csi.VolumeCapability_Mount{
					Mount: &csi.VolumeCapability_MountVolume{},
				},
			},
			expectedCode: codes.OK,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			err := ValidateVolumeCapability(testCase.capability)
			if testCase.expectedCode == codes.OK {
				if err != nil {
					t.Fatalf("expected no error, got: %v", err)
				}

				return
			}
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			if status.Code(err) != testCase.expectedCode {
				t.Fatalf("status code=%v, want %v", status.Code(err), testCase.expectedCode)
			}
		})
	}
}

//nolint:dupl // structurally similar to TestNodeGetCapabilities: both check a static capability list
func TestControllerGetCapabilities(t *testing.T) {
	t.Parallel()

	server := &controllerServer{}
	resp, err := server.ControllerGetCapabilities(context.Background(), &csi.ControllerGetCapabilitiesRequest{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resp == nil {
		t.Fatal("response is nil")
	}

	expectedCaps := map[csi.ControllerServiceCapability_RPC_Type]bool{
		csi.ControllerServiceCapability_RPC_CREATE_DELETE_VOLUME: true,
		csi.ControllerServiceCapability_RPC_LIST_VOLUMES:         true,
		csi.ControllerServiceCapability_RPC_GET_VOLUME:           true,
		csi.ControllerServiceCapability_RPC_EXPAND_VOLUME:        true,
	}

	if len(resp.GetCapabilities()) != len(expectedCaps) {
		t.Fatalf("got %d capabilities, want %d", len(resp.GetCapabilities()), len(expectedCaps))
	}

	for _, cap := range resp.GetCapabilities() {
		rpc := cap.GetRpc()
		if rpc == nil {
			t.Fatal("capability RPC is nil")
		}
		if !expectedCaps[rpc.GetType()] {
			t.Fatalf("unexpected capability: %v", rpc.GetType())
		}
	}
}

//nolint:dupl // structurally similar to TestControllerGetCapabilities: both check a static capability list
func TestNodeGetCapabilities(t *testing.T) {
	t.Parallel()

	server := &nodeServer{}
	resp, err := server.NodeGetCapabilities(context.Background(), &csi.NodeGetCapabilitiesRequest{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resp == nil {
		t.Fatal("response is nil")
	}

	expectedCaps := map[csi.NodeServiceCapability_RPC_Type]bool{
		csi.NodeServiceCapability_RPC_STAGE_UNSTAGE_VOLUME: true,
		csi.NodeServiceCapability_RPC_GET_VOLUME_STATS:     true,
		csi.NodeServiceCapability_RPC_VOLUME_CONDITION:     true,
		csi.NodeServiceCapability_RPC_EXPAND_VOLUME:        true,
	}

	if len(resp.GetCapabilities()) != len(expectedCaps) {
		t.Fatalf("got %d capabilities, want %d", len(resp.GetCapabilities()), len(expectedCaps))
	}

	for _, cap := range resp.GetCapabilities() {
		rpc := cap.GetRpc()
		if rpc == nil {
			t.Fatal("capability RPC is nil")
		}
		if !expectedCaps[rpc.GetType()] {
			t.Fatalf("unexpected capability: %v", rpc.GetType())
		}
	}
}

//nolint:funlen,dupl // table-driven test, structurally similar to TestValidateNodePublishVolumeRequest
func TestValidateNodeStageVolumeRequest(t *testing.T) {
	t.Parallel()

	validCapability := &csi.VolumeCapability{
		AccessMode: &csi.VolumeCapability_AccessMode{
			Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
		},
		AccessType: &csi.VolumeCapability_Mount{
			Mount: &csi.VolumeCapability_MountVolume{FsType: "xfs"},
		},
	}

	testCases := []struct {
		name        string
		request     *csi.NodeStageVolumeRequest
		expectError bool
	}{
		{
			name: "missing_volume_id",
			request: &csi.NodeStageVolumeRequest{
				StagingTargetPath: "/staging",
				VolumeCapability:  validCapability,
			},
			expectError: true,
		},
		{
			name: "missing_staging_target_path",
			request: &csi.NodeStageVolumeRequest{
				VolumeId:         "vol-1",
				VolumeCapability: validCapability,
			},
			expectError: true,
		},
		{
			name: "missing_volume_capability",
			request: &csi.NodeStageVolumeRequest{
				VolumeId:          "vol-1",
				StagingTargetPath: "/staging",
			},
			expectError: true,
		},
		{
			name: "valid_request",
			request: &csi.NodeStageVolumeRequest{
				VolumeId:          "vol-1",
				StagingTargetPath: "/staging",
				VolumeCapability:  validCapability,
			},
			expectError: false,
		},
	}

	server := &nodeServer{}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			err := server.validateNodeStageVolumeRequest(testCase.request)
			if testCase.expectError && err == nil {
				t.Fatal("expected error, got nil")
			}
			if !testCase.expectError && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

//nolint:dupl,funlen // table-driven test, structurally similar to TestValidateNodeStageVolumeRequest
func TestValidateNodePublishVolumeRequest(t *testing.T) {
	t.Parallel()

	validCapability := &csi.VolumeCapability{
		AccessMode: &csi.VolumeCapability_AccessMode{
			Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
		},
		AccessType: &csi.VolumeCapability_Mount{
			Mount: &csi.VolumeCapability_MountVolume{FsType: "xfs"},
		},
	}

	testCases := []struct {
		name        string
		request     *csi.NodePublishVolumeRequest
		expectError bool
	}{
		{
			name: "missing_volume_id",
			request: &csi.NodePublishVolumeRequest{
				TargetPath:       "/target",
				VolumeCapability: validCapability,
			},
			expectError: true,
		},
		{
			name: "missing_target_path",
			request: &csi.NodePublishVolumeRequest{
				VolumeId:         "vol-1",
				VolumeCapability: validCapability,
			},
			expectError: true,
		},
		{
			name: "missing_volume_capability",
			request: &csi.NodePublishVolumeRequest{
				VolumeId:   "vol-1",
				TargetPath: "/target",
			},
			expectError: true,
		},
		{
			name: "valid_request",
			request: &csi.NodePublishVolumeRequest{
				VolumeId:         "vol-1",
				TargetPath:       "/target",
				VolumeCapability: validCapability,
			},
			expectError: false,
		},
	}

	server := &nodeServer{}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			err := server.validateNodePublishVolumeRequest(testCase.request)
			if testCase.expectError && err == nil {
				t.Fatal("expected error, got nil")
			}
			if !testCase.expectError && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestUnimplementedMethods(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	controller := &controllerServer{}

	_, err := controller.ControllerPublishVolume(ctx, &csi.ControllerPublishVolumeRequest{})
	if status.Code(err) != codes.Unimplemented {
		t.Fatalf("ControllerPublishVolume: expected Unimplemented, got %v", err)
	}

	_, err = controller.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{})
	if status.Code(err) != codes.Unimplemented {
		t.Fatalf("ControllerUnpublishVolume: expected Unimplemented, got %v", err)
	}

	_, err = controller.CreateSnapshot(ctx, &csi.CreateSnapshotRequest{})
	if status.Code(err) != codes.Unimplemented {
		t.Fatalf("CreateSnapshot: expected Unimplemented, got %v", err)
	}

	_, err = controller.DeleteSnapshot(ctx, &csi.DeleteSnapshotRequest{})
	if status.Code(err) != codes.Unimplemented {
		t.Fatalf("DeleteSnapshot: expected Unimplemented, got %v", err)
	}

	_, err = controller.ListSnapshots(ctx, &csi.ListSnapshotsRequest{})
	if status.Code(err) != codes.Unimplemented {
		t.Fatalf("ListSnapshots: expected Unimplemented, got %v", err)
	}

	// ControllerExpandVolume returns InvalidArgument (not Unimplemented) for empty request
	_, err = controller.ControllerExpandVolume(ctx, &csi.ControllerExpandVolumeRequest{})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("ControllerExpandVolume: expected InvalidArgument, got %v", err)
	}

	_, err = controller.ControllerModifyVolume(ctx, &csi.ControllerModifyVolumeRequest{})
	if status.Code(err) != codes.Unimplemented {
		t.Fatalf("ControllerModifyVolume: expected Unimplemented, got %v", err)
	}

	// NodeExpandVolume returns InvalidArgument (not Unimplemented) for empty request
	node := &nodeServer{}
	_, err = node.NodeExpandVolume(ctx, &csi.NodeExpandVolumeRequest{})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("NodeExpandVolume: expected InvalidArgument, got %v", err)
	}
}

func TestCreateVolumeValidation(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	controller := &controllerServer{}

	// Empty name
	_, err := controller.CreateVolume(ctx, &csi.CreateVolumeRequest{})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("empty name: expected InvalidArgument, got %v", status.Code(err))
	}

	// Empty capabilities
	_, err = controller.CreateVolume(ctx, &csi.CreateVolumeRequest{Name: "test-vol"})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("empty capabilities: expected InvalidArgument, got %v", status.Code(err))
	}

	// No capacity range
	_, err = controller.CreateVolume(ctx, &csi.CreateVolumeRequest{
		Name: "test-vol",
		VolumeCapabilities: []*csi.VolumeCapability{
			{
				AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER},
				AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}},
			},
		},
	})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("no capacity range: expected InvalidArgument, got %v", status.Code(err))
	}
}

// A capability NodeStage would refuse must be refused at provisioning, so the
// PVC stays Pending with the reason instead of binding a volume no pod can mount.
func TestCreateVolumeRejectsUnsupportedCapability(t *testing.T) {
	t.Parallel()

	xfsMount := &csi.VolumeCapability{
		AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER},
		AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{FsType: "xfs"}},
	}
	testCases := []struct {
		name            string
		capability      *csi.VolumeCapability
		expectedMessage string
	}{
		{
			name: "ext4_fs_type",
			capability: &csi.VolumeCapability{
				AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER},
				AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{FsType: "ext4"}},
			},
			expectedMessage: "Only xfs filesystem is supported",
		},
		{
			name: "block_access_type",
			capability: &csi.VolumeCapability{
				AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER},
				AccessType: &csi.VolumeCapability_Block{Block: &csi.VolumeCapability_BlockVolume{}},
			},
			expectedMessage: "Block volume capability is not supported",
		},
		{
			name: "multi_node_access_mode",
			capability: &csi.VolumeCapability{
				AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER},
				AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}},
			},
			expectedMessage: "Volume access mode not supported",
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			// The supported capability goes first: every capability must pass, not just one.
			_, err := (&controllerServer{}).CreateVolume(context.Background(), &csi.CreateVolumeRequest{
				Name:               "test-vol",
				VolumeCapabilities: []*csi.VolumeCapability{xfsMount, testCase.capability},
			})
			if status.Code(err) != codes.InvalidArgument {
				t.Fatalf("expected InvalidArgument, got %v", err)
			}
			if !strings.Contains(status.Convert(err).Message(), testCase.expectedMessage) {
				t.Fatalf("message=%q, want it to contain %q", status.Convert(err).Message(), testCase.expectedMessage)
			}
		})
	}
}

func TestDeleteVolumeValidation(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	controller := &controllerServer{}

	_, err := controller.DeleteVolume(ctx, &csi.DeleteVolumeRequest{})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("empty volume id: expected InvalidArgument, got %v", status.Code(err))
	}
}

func TestValidateVolumeCapabilitiesValidation(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	controller := &controllerServer{}

	// Empty volume ID
	_, err := controller.ValidateVolumeCapabilities(ctx, &csi.ValidateVolumeCapabilitiesRequest{})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("empty volume id: expected InvalidArgument, got %v", status.Code(err))
	}

	// Empty capabilities
	_, err = controller.ValidateVolumeCapabilities(ctx, &csi.ValidateVolumeCapabilitiesRequest{
		VolumeId: "vol-1",
	})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("empty capabilities: expected InvalidArgument, got %v", status.Code(err))
	}
}

// Per the CSI spec an unsupported capability is an answer, not an error: the
// response leaves confirmed unset and says why. The answer must not depend on
// the volume lookup, which also fails for a CR formatted with no partitions
// left (a volume mid-deletion); a missing volume asked about supported
// capabilities is still NOT_FOUND.
func TestValidateVolumeCapabilitiesAnswersUnsupportedAsUnconfirmed(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	controller := newControllerWithObjects(t,
		&meshstorv1.MeshStorVolume{ObjectMeta: metav1.ObjectMeta{Name: "pvc-1"}},
		&meshstorv1.MeshStorVolume{
			ObjectMeta: metav1.ObjectMeta{Name: "pvc-emptied"},
			Spec:       meshstorv1.MeshStorVolumeSpec{FormattedAt: &metav1.Time{Time: time.Unix(1, 0)}},
		},
	)
	xfsMount := &csi.VolumeCapability{
		AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER},
		AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{FsType: "xfs"}},
	}
	ext4Mount := &csi.VolumeCapability{
		AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER},
		AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{FsType: "ext4"}},
	}

	for _, volumeID := range []string{"pvc-1", "pvc-emptied"} {
		resp, err := controller.ValidateVolumeCapabilities(ctx, &csi.ValidateVolumeCapabilitiesRequest{
			VolumeId:           volumeID,
			VolumeCapabilities: []*csi.VolumeCapability{xfsMount, ext4Mount},
		})
		if err != nil {
			t.Fatalf("%s, unsupported capability: expected no error, got %v", volumeID, err)
		}
		if resp.GetConfirmed() != nil {
			t.Fatalf("%s, unsupported capability: expected confirmed unset, got %v", volumeID, resp.GetConfirmed())
		}
		if !strings.Contains(resp.GetMessage(), "Only xfs filesystem is supported") {
			t.Fatalf("%s, unsupported capability: message=%q, want the reason", volumeID, resp.GetMessage())
		}
	}

	resp, err := controller.ValidateVolumeCapabilities(ctx, &csi.ValidateVolumeCapabilitiesRequest{
		VolumeId:           "pvc-1",
		VolumeCapabilities: []*csi.VolumeCapability{xfsMount},
	})
	if err != nil {
		t.Fatalf("supported capability: expected no error, got %v", err)
	}
	if len(resp.GetConfirmed().GetVolumeCapabilities()) != 1 {
		t.Fatalf("supported capability: expected it confirmed, got %v", resp)
	}

	_, err = controller.ValidateVolumeCapabilities(ctx, &csi.ValidateVolumeCapabilitiesRequest{
		VolumeId:           "pvc-missing",
		VolumeCapabilities: []*csi.VolumeCapability{xfsMount},
	})
	if status.Code(err) != codes.NotFound {
		t.Fatalf("missing volume: expected NotFound, got %v", err)
	}
}

func TestControllerGetVolumeValidation(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	controller := &controllerServer{}

	_, err := controller.ControllerGetVolume(ctx, &csi.ControllerGetVolumeRequest{})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("empty volume id: expected InvalidArgument, got %v", status.Code(err))
	}
}

func TestNodeUnstageVolumeValidation(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	node := &nodeServer{}

	// Empty volume ID
	_, err := node.NodeUnstageVolume(ctx, &csi.NodeUnstageVolumeRequest{})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("empty volume id: expected InvalidArgument, got %v", status.Code(err))
	}

	// Empty staging path
	_, err = node.NodeUnstageVolume(ctx, &csi.NodeUnstageVolumeRequest{VolumeId: "vol-1"})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("empty staging path: expected InvalidArgument, got %v", status.Code(err))
	}
}

func TestNodeUnpublishVolumeValidation(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	node := &nodeServer{}

	// Empty volume ID
	_, err := node.NodeUnpublishVolume(ctx, &csi.NodeUnpublishVolumeRequest{})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("empty volume id: expected InvalidArgument, got %v", status.Code(err))
	}

	// Empty target path
	_, err = node.NodeUnpublishVolume(ctx, &csi.NodeUnpublishVolumeRequest{VolumeId: "vol-1"})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("empty target path: expected InvalidArgument, got %v", status.Code(err))
	}
}

func TestNodeGetVolumeStatsValidation(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	node := &nodeServer{}

	// Empty volume ID
	_, err := node.NodeGetVolumeStats(ctx, &csi.NodeGetVolumeStatsRequest{})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("empty volume id: expected InvalidArgument, got %v", status.Code(err))
	}

	// Empty volume path
	_, err = node.NodeGetVolumeStats(ctx, &csi.NodeGetVolumeStatsRequest{VolumeId: "vol-1"})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("empty volume path: expected InvalidArgument, got %v", status.Code(err))
	}
}

func TestIdentityGetPluginInfo(t *testing.T) {
	t.Parallel()

	driver := &Driver{}
	resp, err := driver.GetPluginInfo(context.Background(), &csi.GetPluginInfoRequest{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resp.GetName() != DriverName {
		t.Fatalf("Name=%q, want %q", resp.GetName(), DriverName)
	}
}

func TestIdentityGetPluginCapabilities(t *testing.T) {
	t.Parallel()

	driver := &Driver{}
	resp, err := driver.GetPluginCapabilities(context.Background(), &csi.GetPluginCapabilitiesRequest{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(resp.GetCapabilities()) != 1 {
		t.Fatalf("got %d capabilities, want 1", len(resp.GetCapabilities()))
	}
	svc := resp.GetCapabilities()[0].GetService()
	if svc == nil {
		t.Fatal("expected service capability")
	}
	if svc.GetType() != csi.PluginCapability_Service_CONTROLLER_SERVICE {
		t.Fatalf("type=%v, want CONTROLLER_SERVICE", svc.GetType())
	}
}

func TestDriverStopWaitsForInflightTask(t *testing.T) {
	t.Parallel()

	driver := &Driver{
		taskQueue:  make(chan func(), probeQueueSize),
		stopCh:     make(chan struct{}),
		workerDone: make(chan struct{}),
	}
	go driver.runWorker()

	started := make(chan struct{})
	release := make(chan struct{})

	driver.taskQueue <- func() {
		close(started)
		<-release
	}

	<-started

	stopReturned := make(chan struct{})
	go func() {
		driver.Stop()
		close(stopReturned)
	}()

	select {
	case <-stopReturned:
		t.Fatal("Stop returned before in-flight task was released")
	case <-time.After(100 * time.Millisecond):
	}

	close(release)

	select {
	case <-stopReturned:
	case <-time.After(2 * time.Second):
		t.Fatal("Stop did not return within 2s after task released")
	}

	select {
	case <-driver.workerDone:
	default:
		t.Fatal("workerDone was not closed by the time Stop returned")
	}
}

func TestDriverStopDropsQueuedTasks(t *testing.T) {
	t.Parallel()

	driver := &Driver{
		taskQueue:  make(chan func(), probeQueueSize),
		stopCh:     make(chan struct{}),
		workerDone: make(chan struct{}),
	}
	go driver.runWorker()

	firstStarted := make(chan struct{})
	firstRelease := make(chan struct{})
	var secondRan atomic.Int32

	driver.taskQueue <- func() {
		close(firstStarted)
		<-firstRelease
	}
	driver.taskQueue <- func() {
		secondRan.Add(1)
	}

	<-firstStarted

	stopReturned := make(chan struct{})
	go func() {
		driver.Stop()
		close(stopReturned)
	}()

	close(firstRelease)

	select {
	case <-stopReturned:
	case <-time.After(2 * time.Second):
		t.Fatal("Stop did not return within 2s")
	}

	if got := secondRan.Load(); got > 1 {
		t.Fatalf("queued task ran %d times, want 0 or 1", got)
	}
}

func TestDriverStopOnTestDriverDoesNotPanic(t *testing.T) {
	t.Parallel()

	driver := NewDriverForTest(nil)
	driver.Stop()
}

// newControllerWithObjects builds a controllerServer backed by a fake client
// seeded with the given CRs and Nodes. The MeshStorVolume status subresource is
// enabled so UpdateVolumeCapacity's status-phase patch works; MeshStorNodeDevice
// status is read inline from the seeded objects.
func newControllerWithObjects(t *testing.T, objs ...client.Object) *controllerServer {
	t.Helper()
	scheme := runtime.NewScheme()
	err := meshstorv1.AddToScheme(scheme)
	if err != nil {
		t.Fatalf("add scheme: %v", err)
	}
	err = corev1.AddToScheme(scheme)
	if err != nil {
		t.Fatalf("add scheme: %v", err)
	}
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&meshstorv1.MeshStorVolume{}).
		WithObjects(objs...).
		Build()

	return &controllerServer{k8sClient: k8s.NewClient(fakeClient)}
}

// testSectorSize is the logical block size every test volume and device uses.
const testSectorSize uint16 = 512

// deviceCR builds a node-device CR with the given node, unique object name, and
// contiguous free space (e.g. "768Mi"). CheckCapacity reads Spec.Node,
// Spec.SectorSize, and Status.BiggestUsableFreeSpace.
func deviceCR(name, node, freeSpace string) *meshstorv1.MeshStorNodeDevice {
	return &meshstorv1.MeshStorNodeDevice{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: meshstorv1.MeshStorNodeDeviceSpec{
			Node:       node,
			Device:     name,
			SectorSize: testSectorSize,
		},
		Status: meshstorv1.MeshStorNodeDeviceStatus{
			BiggestUsableFreeSpace: resource.MustParse(freeSpace),
		},
	}
}

// expandableVolume builds a Synced replicaCount-2 volume CR owned by ownerNode.
func expandableVolume(name, ownerNode string, capacityBytes int64, stripeWidth int) *meshstorv1.MeshStorVolume {
	return &meshstorv1.MeshStorVolume{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: meshstorv1.MeshStorVolumeSpec{
			Capacity:     *resource.NewQuantity(capacityBytes, resource.BinarySI),
			ReplicaCount: 2,
			StripeWidth:  stripeWidth,
			SectorSize:   testSectorSize,
		},
		Status: meshstorv1.MeshStorVolumeStatus{
			NodeName: ownerNode,
			Phase:    k8s.PhaseSynced,
		},
	}
}

// A 2Gi stripeWidth=2 expand needs 1Gi free per drive (per-partition). Drives
// with 768Mi satisfy the old buggy half-check (512Mi) but not the correct
// 1Gi check, so expand must fail closed. Recreation may need a full new-size
// partition, so we never admit on the half-check.
//
// The code matters: the external resizer never calls again for a volume in use
// after FailedPrecondition, and after ResourceExhausted it keeps asking for the
// refused size when the claim is lowered to one that fits.
func TestControllerExpandVolume_RequiresFullPerPartitionSize(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	vol := expandableVolume("vol-tight", "ms-01-01", 1<<30, 2)
	controller := newControllerWithObjects(t,
		vol,
		deviceCR("ms-01-01-a", "ms-01-01", "768Mi"),
		deviceCR("ms-01-01-b", "ms-01-01", "768Mi"),
		deviceCR("ms-01-03-a", "ms-01-03", "768Mi"),
		deviceCR("ms-01-03-b", "ms-01-03", "768Mi"),
	)

	_, err := controller.ControllerExpandVolume(ctx, &csi.ControllerExpandVolumeRequest{
		VolumeId:      "vol-tight",
		CapacityRange: &csi.CapacityRange{RequiredBytes: 2 << 30},
	})
	if status.Code(err) != codes.OutOfRange {
		t.Fatalf("expected OutOfRange (needs 1Gi/drive), got: %v", err)
	}
}

// An all-remote owner holds zero local members: the owner node (ms-01-02) has
// only one usable drive (< stripeWidth=2), while every member lives remotely on
// ms-01-01 and ms-01-03, which have ample space. Expand 1Gi -> 2Gi must succeed
// — the owner grows the MD/XFS but hosts no local partitions to grow, and the
// member nodes (which the check verifies) have room.
func TestControllerExpandVolume_AllRemoteOwnerExpands(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	vol := expandableVolume("vol-allremote", "ms-01-02", 1<<30, 2)
	controller := newControllerWithObjects(t,
		vol,
		deviceCR("ms-01-02-a", "ms-01-02", "100Gi"), // owner: only one drive
		deviceCR("ms-01-01-a", "ms-01-01", "100Gi"),
		deviceCR("ms-01-01-b", "ms-01-01", "100Gi"),
		deviceCR("ms-01-03-a", "ms-01-03", "100Gi"),
		deviceCR("ms-01-03-b", "ms-01-03", "100Gi"),
	)

	resp, err := controller.ControllerExpandVolume(ctx, &csi.ControllerExpandVolumeRequest{
		VolumeId:      "vol-allremote",
		CapacityRange: &csi.CapacityRange{RequiredBytes: 2 << 30},
	})
	if err != nil {
		t.Fatalf("expected expand to succeed for all-remote owner, got: %v", err)
	}
	if resp.GetCapacityBytes() != 2<<30 {
		t.Fatalf("CapacityBytes=%d, want %d", resp.GetCapacityBytes(), int64(2<<30))
	}
}

// expandRequest asks ControllerExpandVolume to grow volumeID to requiredBytes.
func expandRequest(volumeID string, requiredBytes int64) *csi.ControllerExpandVolumeRequest {
	return &csi.ControllerExpandVolumeRequest{VolumeId: volumeID, CapacityRange: &csi.CapacityRange{RequiredBytes: requiredBytes}}
}

// A partition carved at the old size is inside mdadm's data offset (up to
// 129 MiB) of a member grown by less than that: it passes the size check and
// mdadm refuses it. A resize therefore grows each partition by at least
// 256 MiB, and a larger request is left as it is. The answer is the size asked
// for, not the size the volume grew to.
func TestControllerExpandVolume_GrowsEachPartitionByAtLeast256MiB(t *testing.T) {
	t.Parallel()
	const mebibyte = int64(1) << 20
	testCases := []struct {
		name          string
		stripeWidth   int
		requiredBytes int64
		wantBytes     int64
	}{
		{name: "1Mi step", stripeWidth: 1, requiredBytes: 2049 * mebibyte, wantBytes: 2304 * mebibyte},
		{name: "255Mi step", stripeWidth: 1, requiredBytes: 2303 * mebibyte, wantBytes: 2304 * mebibyte},
		{name: "256Mi step", stripeWidth: 1, requiredBytes: 2304 * mebibyte, wantBytes: 2304 * mebibyte},
		{name: "1Gi step", stripeWidth: 1, requiredBytes: 3072 * mebibyte, wantBytes: 3072 * mebibyte},
		{name: "striped, 1Mi step", stripeWidth: 2, requiredBytes: 2049 * mebibyte, wantBytes: 2560 * mebibyte},
		{name: "striped, 512Mi step", stripeWidth: 2, requiredBytes: 2560 * mebibyte, wantBytes: 2560 * mebibyte},
		{name: "striped, 1Gi step", stripeWidth: 2, requiredBytes: 3072 * mebibyte, wantBytes: 3072 * mebibyte},
		// 3Gi and one byte does not divide by two: rounding down would grow
		// the volume to one byte less than it is answered to have.
		{name: "striped, odd byte count", stripeWidth: 2, requiredBytes: 3072*mebibyte + 1, wantBytes: 3074 * mebibyte},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			controller := newControllerWithObjects(t,
				expandableVolume("vol-step", "ms-01-01", 2048*mebibyte, testCase.stripeWidth),
				deviceCR("ms-01-01-a", "ms-01-01", "100Gi"),
				deviceCR("ms-01-01-b", "ms-01-01", "100Gi"),
				deviceCR("ms-01-02-a", "ms-01-02", "100Gi"),
				deviceCR("ms-01-02-b", "ms-01-02", "100Gi"),
			)

			resp, err := controller.ControllerExpandVolume(ctx, expandRequest("vol-step", testCase.requiredBytes))
			if err != nil {
				t.Fatalf("ControllerExpandVolume: %v", err)
			}
			if resp.GetCapacityBytes() != testCase.requiredBytes {
				t.Fatalf("CapacityBytes = %d, want the requested %d", resp.GetCapacityBytes(), testCase.requiredBytes)
			}
			volumeCR, err := controller.k8sClient.GetVolume(ctx, "vol-step")
			if err != nil {
				t.Fatalf("GetVolume: %v", err)
			}
			if volumeCR.Spec.Capacity.Value() != testCase.wantBytes {
				t.Fatalf("msvol capacity = %d, want %d", volumeCR.Spec.Capacity.Value(), testCase.wantBytes)
			}
		})
	}
}

// The external resizer retries a call whose answer it lost. A retry of a
// small request finds the volume already grown past it and must not grow it
// by another step.
func TestControllerExpandVolume_RetriedSmallRequestDoesNotGrowAgain(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const mebibyte = int64(1) << 20
	controller := newControllerWithObjects(t,
		expandableVolume("vol-retry", "ms-01-01", 2048*mebibyte, 1),
		deviceCR("ms-01-01-a", "ms-01-01", "100Gi"),
		deviceCR("ms-01-02-a", "ms-01-02", "100Gi"),
	)

	for range 2 {
		resp, err := controller.ControllerExpandVolume(ctx, expandRequest("vol-retry", 2049*mebibyte))
		if err != nil {
			t.Fatalf("ControllerExpandVolume: %v", err)
		}
		if resp.GetCapacityBytes() != 2049*mebibyte {
			t.Fatalf("CapacityBytes = %d, want the requested %d", resp.GetCapacityBytes(), 2049*mebibyte)
		}
	}
	volumeCR, err := controller.k8sClient.GetVolume(ctx, "vol-retry")
	if err != nil {
		t.Fatalf("GetVolume: %v", err)
	}
	if volumeCR.Spec.Capacity.Value() != 2304*mebibyte {
		t.Fatalf("msvol capacity = %d, want %d", volumeCR.Spec.Capacity.Value(), 2304*mebibyte)
	}
}

// The external resizer writes the answered size to the PV, and when a later
// request is at or below the PV it resumes the last request instead of the new
// one, forever. A request the minimum step already covers is therefore
// answered with itself, and the volume does not grow; one above the volume
// grows it by another step.
func TestControllerExpandVolume_RequestInsideTheStepIsAnsweredWithItself(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const mebibyte = int64(1) << 20
	controller := newControllerWithObjects(t,
		expandableVolume("vol-inside", "ms-01-01", 2048*mebibyte, 1),
		deviceCR("ms-01-01-a", "ms-01-01", "100Gi"),
		deviceCR("ms-01-02-a", "ms-01-02", "100Gi"),
	)

	for _, step := range []struct{ requiredBytes, wantVolumeBytes int64 }{
		{requiredBytes: 2049 * mebibyte, wantVolumeBytes: 2304 * mebibyte},
		{requiredBytes: 2054 * mebibyte, wantVolumeBytes: 2304 * mebibyte},
		{requiredBytes: 2310 * mebibyte, wantVolumeBytes: 2560 * mebibyte},
	} {
		resp, err := controller.ControllerExpandVolume(ctx, expandRequest("vol-inside", step.requiredBytes))
		if err != nil {
			t.Fatalf("ControllerExpandVolume(%d): %v", step.requiredBytes, err)
		}
		if resp.GetCapacityBytes() != step.requiredBytes {
			t.Fatalf("CapacityBytes = %d, want the requested %d", resp.GetCapacityBytes(), step.requiredBytes)
		}
		volumeCR, err := controller.k8sClient.GetVolume(ctx, "vol-inside")
		if err != nil {
			t.Fatalf("GetVolume: %v", err)
		}
		if volumeCR.Spec.Capacity.Value() != step.wantVolumeBytes {
			t.Fatalf("after %d: msvol capacity = %d, want %d", step.requiredBytes, volumeCR.Spec.Capacity.Value(), step.wantVolumeBytes)
		}
	}
}

// Rounding a size near the int64 limit up to whole MiB overflows to a negative
// one, which must not pass for a size the volume already has. A claim resized
// to 8Ei asks for the limit itself.
func TestControllerExpandVolume_RefusesSizeThatOverflows(t *testing.T) {
	t.Parallel()
	for _, stripeWidth := range []int{1, 2, 3} {
		for _, requiredBytes := range []int64{math.MaxInt64, math.MaxInt64 - 10} {
			t.Run(fmt.Sprintf("stripeWidth %d, %d bytes", stripeWidth, requiredBytes), func(t *testing.T) {
				t.Parallel()
				ctx := context.Background()
				controller := newControllerWithObjects(t, expandableVolume("vol-huge", "ms-01-01", 3<<30, stripeWidth))

				_, err := controller.ControllerExpandVolume(ctx, expandRequest("vol-huge", requiredBytes))
				if status.Code(err) != codes.OutOfRange {
					t.Fatalf("expected OutOfRange, got: %v", err)
				}
				volumeCR, err := controller.k8sClient.GetVolume(ctx, "vol-huge")
				if err != nil {
					t.Fatalf("GetVolume: %v", err)
				}
				if volumeCR.Spec.Capacity.Value() != 3<<30 {
					t.Fatalf("msvol capacity = %d, want it unchanged at %d", volumeCR.Spec.Capacity.Value(), int64(3<<30))
				}
			})
		}
	}
}

// The external provisioner deletes a volume that is answered smaller than the
// claim and creates it again, forever. A size that does not divide evenly by
// stripeWidth is therefore rounded up.
//
//nolint:funlen // table-driven test with many cases
func TestCreateVolume_AnswersAtLeastTheRequestedSize(t *testing.T) {
	t.Parallel()
	const mebibyte = int64(1) << 20
	testCases := []struct {
		name          string
		stripeWidth   int
		requiredBytes int64
		wantBytes     int64
	}{
		{name: "even", stripeWidth: 1, requiredBytes: 1024 * mebibyte, wantBytes: 1024 * mebibyte},
		{name: "odd byte count", stripeWidth: 1, requiredBytes: 1024*mebibyte + 1, wantBytes: 1025 * mebibyte},
		{name: "striped, even", stripeWidth: 2, requiredBytes: 1024 * mebibyte, wantBytes: 1024 * mebibyte},
		{name: "striped, odd byte count", stripeWidth: 2, requiredBytes: 1024*mebibyte + 1, wantBytes: 1026 * mebibyte},
		{name: "three columns, two bytes over", stripeWidth: 3, requiredBytes: 1026*mebibyte + 2, wantBytes: 1029 * mebibyte},
		// A request below 512 MiB, the smallest volume, is rounded up to it:
		// mkfs.xfs refuses a device below 300 MiB, and the pod would never
		// start. 512 MiB in three columns is 171 MiB each, 513 MiB in all.
		{name: "one byte", stripeWidth: 1, requiredBytes: 1, wantBytes: 512 * mebibyte},
		{name: "below the smallest volume", stripeWidth: 1, requiredBytes: 100 * mebibyte, wantBytes: 512 * mebibyte},
		{name: "the smallest volume", stripeWidth: 1, requiredBytes: 512 * mebibyte, wantBytes: 512 * mebibyte},
		{name: "one byte above the smallest volume", stripeWidth: 1, requiredBytes: 512*mebibyte + 1, wantBytes: 513 * mebibyte},
		{name: "striped, below the smallest volume", stripeWidth: 2, requiredBytes: 100 * mebibyte, wantBytes: 512 * mebibyte},
		{name: "three columns, below the smallest volume", stripeWidth: 3, requiredBytes: 100 * mebibyte, wantBytes: 513 * mebibyte},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			controller := newControllerWithObjects(t,
				&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "ms-01-01"}},
				&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "ms-01-03"}},
				deviceCR("ms-01-01-a", "ms-01-01", "100Gi"),
				deviceCR("ms-01-01-b", "ms-01-01", "100Gi"),
				deviceCR("ms-01-01-c", "ms-01-01", "100Gi"),
				deviceCR("ms-01-03-a", "ms-01-03", "100Gi"),
				deviceCR("ms-01-03-b", "ms-01-03", "100Gi"),
				deviceCR("ms-01-03-c", "ms-01-03", "100Gi"),
			)

			resp, err := controller.CreateVolume(ctx, &csi.CreateVolumeRequest{
				Name: "vol-size",
				VolumeCapabilities: []*csi.VolumeCapability{{
					AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER},
					AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{FsType: "xfs"}},
				}},
				CapacityRange: &csi.CapacityRange{RequiredBytes: testCase.requiredBytes},
				Parameters: map[string]string{
					k8s.ReplicaCountContextKey: "2",
					k8s.StripeWidthContextKey:  strconv.Itoa(testCase.stripeWidth),
					k8s.SectorSizeContextKey:   "512",
				},
			})
			if err != nil {
				t.Fatalf("CreateVolume: %v", err)
			}
			if resp.GetVolume().GetCapacityBytes() != testCase.wantBytes {
				t.Fatalf("CapacityBytes = %d, want %d", resp.GetVolume().GetCapacityBytes(), testCase.wantBytes)
			}
			volumeCR, err := controller.k8sClient.GetVolume(ctx, "vol-size")
			if err != nil {
				t.Fatalf("GetVolume: %v", err)
			}
			if volumeCR.Spec.Capacity.Value() != testCase.wantBytes {
				t.Fatalf("msvol capacity = %d, want %d", volumeCR.Spec.Capacity.Value(), testCase.wantBytes)
			}
		})
	}
}

// Rounding a request up to the smallest volume, 512 MiB, must not hide a bad
// request: a limit below 512 MiB is refused, a size of zero or less is still
// refused, and no volume CR is created.
func TestCreateVolume_RefusesRangeWithoutTheSmallestVolume(t *testing.T) {
	t.Parallel()
	const mebibyte = int64(1) << 20
	testCases := []struct {
		name          string
		requiredBytes int64
		limitBytes    int64
	}{
		{name: "limit below the smallest volume", requiredBytes: 100 * mebibyte, limitBytes: 200 * mebibyte},
		{name: "zero size", requiredBytes: 0, limitBytes: 0},
		{name: "negative size", requiredBytes: -1, limitBytes: 0},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			controller := newControllerWithObjects(t,
				&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "ms-01-01"}},
				deviceCR("ms-01-01-a", "ms-01-01", "100Gi"),
			)

			_, err := controller.CreateVolume(ctx, &csi.CreateVolumeRequest{
				Name: "vol-range",
				VolumeCapabilities: []*csi.VolumeCapability{{
					AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER},
					AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{FsType: "xfs"}},
				}},
				CapacityRange: &csi.CapacityRange{RequiredBytes: testCase.requiredBytes, LimitBytes: testCase.limitBytes},
				Parameters: map[string]string{
					k8s.ReplicaCountContextKey: "1",
					k8s.StripeWidthContextKey:  "1",
					k8s.SectorSizeContextKey:   "512",
				},
			})
			if status.Code(err) != codes.OutOfRange {
				t.Fatalf("CreateVolume: got %v, want OutOfRange", err)
			}
			_, err = controller.k8sClient.GetVolume(ctx, "vol-range")
			if status.Code(err) != codes.NotFound {
				t.Fatalf("GetVolume: got %v, want NotFound", err)
			}
		})
	}
}

// Same boundary on the create path: a 2Gi stripeWidth=2 volume needs 1Gi free
// per drive. With 768Mi free, create must fail closed (the old half-check at
// 512Mi would wrongly admit it).
func TestCreateVolume_RequiresFullPerPartitionSize(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	controller := newControllerWithObjects(t,
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "ms-01-01"}},
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "ms-01-03"}},
		deviceCR("ms-01-01-a", "ms-01-01", "768Mi"),
		deviceCR("ms-01-01-b", "ms-01-01", "768Mi"),
		deviceCR("ms-01-03-a", "ms-01-03", "768Mi"),
		deviceCR("ms-01-03-b", "ms-01-03", "768Mi"),
	)

	_, err := controller.CreateVolume(ctx, &csi.CreateVolumeRequest{
		Name: "vol-create-tight",
		VolumeCapabilities: []*csi.VolumeCapability{{
			AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER},
			AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{FsType: "xfs"}},
		}},
		CapacityRange: &csi.CapacityRange{RequiredBytes: 2 << 30},
		Parameters: map[string]string{
			k8s.ReplicaCountContextKey: "2",
			k8s.StripeWidthContextKey:  "2",
			k8s.SectorSizeContextKey:   "512",
		},
	})
	if status.Code(err) != codes.OutOfRange {
		t.Fatalf("expected OutOfRange (needs 1Gi/drive), got: %v", err)
	}
}

// The volume CR stores the StorageClass's stableWrites, off when the class names
// none, and a value that is not a bool is refused before anything is created.
//
//nolint:dupl // the same table as TestCreateVolume_StoresOwnerNotReadyTimeout, for another parameter
func TestCreateVolume_StoresStableWrites(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	controller := newControllerWithObjects(t,
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a"}},
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-b"}},
		deviceCR("node-a-nvme0n1", "node-a", "8Gi"),
		deviceCR("node-b-nvme0n1", "node-b", "8Gi"),
	)
	for _, tt := range []struct {
		value    string // empty: the class does not name the parameter
		wantCode codes.Code
		want     bool
	}{
		{value: "", want: false},
		{value: "true", want: true},
		{value: "false", want: false},
		{value: "garbage", wantCode: codes.InvalidArgument},
	} {
		parameters := map[string]string{k8s.SectorSizeContextKey: "512"}
		if tt.value != "" {
			parameters[k8s.StableWritesContextKey] = tt.value
		}
		volumeName := "vol-stable-writes-" + tt.value
		_, err := controller.CreateVolume(ctx, &csi.CreateVolumeRequest{
			Name: volumeName,
			VolumeCapabilities: []*csi.VolumeCapability{{
				AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER},
				AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{FsType: "xfs"}},
			}},
			CapacityRange: &csi.CapacityRange{RequiredBytes: 1 << 30},
			Parameters:    parameters,
		})
		if status.Code(err) != tt.wantCode {
			t.Fatalf("stableWrites=%q: got %v, want %v", tt.value, err, tt.wantCode)
		}
		volumeCR, err := controller.k8sClient.GetVolume(ctx, volumeName)
		if tt.wantCode != codes.OK {
			if status.Code(err) != codes.NotFound {
				t.Fatalf("stableWrites=%q: a refused create must not leave a volume CR, got: %v", tt.value, err)
			}

			continue
		}
		if err != nil {
			t.Fatalf("stableWrites=%q: %v", tt.value, err)
		}
		if volumeCR.Spec.StableWrites != tt.want {
			t.Fatalf("stableWrites=%q: spec.stableWrites = %v, want %v", tt.value, volumeCR.Spec.StableWrites, tt.want)
		}
	}
}

// The volume CR stores the StorageClass's ownerNotReadyTimeout, 360 s when the
// class names none, and a value under the 60 s minimum is refused before
// anything is created.
//
//nolint:dupl // the same table as TestCreateVolume_StoresStableWrites, for another parameter
func TestCreateVolume_StoresOwnerNotReadyTimeout(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	controller := newControllerWithObjects(t,
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a"}},
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-b"}},
		deviceCR("node-a-nvme0n1", "node-a", "8Gi"),
		deviceCR("node-b-nvme0n1", "node-b", "8Gi"),
	)
	for _, tt := range []struct {
		value    string // empty: the class does not name the parameter
		wantCode codes.Code
		want     int
	}{
		{value: "", want: 360},
		{value: "60", want: 60},
		{value: "59", wantCode: codes.InvalidArgument},
	} {
		parameters := map[string]string{k8s.SectorSizeContextKey: "512"}
		if tt.value != "" {
			parameters[k8s.OwnerNotReadyTimeoutContextKey] = tt.value
		}
		volumeName := "vol-owner-not-ready-" + tt.value
		_, err := controller.CreateVolume(ctx, &csi.CreateVolumeRequest{
			Name: volumeName,
			VolumeCapabilities: []*csi.VolumeCapability{{
				AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER},
				AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{FsType: "xfs"}},
			}},
			CapacityRange: &csi.CapacityRange{RequiredBytes: 1 << 30},
			Parameters:    parameters,
		})
		if status.Code(err) != tt.wantCode {
			t.Fatalf("ownerNotReadyTimeout=%q: got %v, want %v", tt.value, err, tt.wantCode)
		}
		volumeCR, err := controller.k8sClient.GetVolume(ctx, volumeName)
		if tt.wantCode != codes.OK {
			if status.Code(err) != codes.NotFound {
				t.Fatalf("ownerNotReadyTimeout=%q: a refused create must not leave a volume CR, got: %v", tt.value, err)
			}

			continue
		}
		if err != nil {
			t.Fatalf("ownerNotReadyTimeout=%q: %v", tt.value, err)
		}
		if volumeCR.Spec.OwnerNotReadyTimeout != tt.want {
			t.Fatalf("ownerNotReadyTimeout=%q: spec.ownerNotReadyTimeout = %d, want %d", tt.value, volumeCR.Spec.OwnerNotReadyTimeout, tt.want)
		}
	}
}

// Every drive has room for the 10Gi copy, but a 10% reserve of a 100Gi drive
// leaves only 5Gi for a remote copy. The owner's local copy may use its
// reserve; the second copy is remote and no node can take it, so the create
// must fail closed before the PVC binds.
func TestCreateVolume_RefusesRemoteCopiesThatEatTheRelocationReserve(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	nodes := []string{"ms-01-01", "ms-01-02", "ms-01-03"}
	objects := make([]client.Object, 0, 2*len(nodes))
	for _, node := range nodes {
		objects = append(objects,
			&corev1.Node{ObjectMeta: metav1.ObjectMeta{
				Name:        node,
				Annotations: map[string]string{k8s.RelocationReservePercentAnnotationKey: "10"},
			}},
			&meshstorv1.MeshStorNodeDevice{
				ObjectMeta: metav1.ObjectMeta{Name: node + "-nvme0n1"},
				Spec:       meshstorv1.MeshStorNodeDeviceSpec{Node: node, Device: "nvme0n1", SectorSize: testSectorSize, Size: resource.MustParse("100Gi")},
				Status:     meshstorv1.MeshStorNodeDeviceStatus{BiggestUsableFreeSpace: resource.MustParse("15Gi")},
			},
		)
	}
	controller := newControllerWithObjects(t, objects...)

	_, err := controller.CreateVolume(ctx, &csi.CreateVolumeRequest{
		Name: "vol-create-reserve",
		VolumeCapabilities: []*csi.VolumeCapability{{
			AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER},
			AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{FsType: "xfs"}},
		}},
		CapacityRange: &csi.CapacityRange{RequiredBytes: 10 << 30},
		Parameters: map[string]string{
			k8s.ReplicaCountContextKey: "2",
			k8s.StripeWidthContextKey:  "1",
			k8s.SectorSizeContextKey:   "512",
		},
	})
	if status.Code(err) != codes.OutOfRange {
		t.Fatalf("expected OutOfRange (no remote node keeps its reserve), got: %v", err)
	}
	_, err = controller.k8sClient.GetVolume(ctx, "vol-create-reserve")
	if status.Code(err) != codes.NotFound {
		t.Fatalf("a refused create must not leave a volume CR, got: %v", err)
	}
}

// The scheduler names the pod's node on the claim before CreateVolume runs.
// Nodes ms-01-01 and ms-01-03 hold the 10Gi copy only inside their 10%
// reserve; ms-01-02 keeps its reserve. A pod on ms-01-01 carves its copy
// locally and ms-01-02 takes the remote one. A pod on ms-01-02 leaves no other
// node keeping its reserve. With no claim metadata, or no selected node, the
// owner is unknown and both copies need such a node.
//
//nolint:funlen // table fixtures expand the function length
func TestCreateVolume_CountsRemoteCopiesOffTheSelectedNode(t *testing.T) {
	t.Parallel()
	freeByNode := map[string]string{"ms-01-01": "15Gi", "ms-01-02": "50Gi", "ms-01-03": "15Gi"}
	tests := []struct {
		name         string
		selectedNode string
		claimName    string
		wantErr      codes.Code
	}{
		{name: "owner with room inside its reserve", selectedNode: "ms-01-01", claimName: "data", wantErr: codes.OK},
		{name: "owner that is the only node keeping its reserve", selectedNode: "ms-01-02", claimName: "data", wantErr: codes.OutOfRange},
		{name: "claim without a selected node", claimName: "data", wantErr: codes.OutOfRange},
		{name: "no claim metadata", selectedNode: "ms-01-01", wantErr: codes.OutOfRange},
		{name: "claim that cannot be read", selectedNode: "ms-01-01", claimName: "missing", wantErr: codes.Unavailable},
	}
	for index, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			claim := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "data", Namespace: "apps"}}
			if tt.selectedNode != "" {
				claim.Annotations = map[string]string{k8s.SelectedNodeAnnotationKey: tt.selectedNode}
			}
			objects := make([]client.Object, 0, 1+2*len(freeByNode))
			objects = append(objects, claim)
			for node, free := range freeByNode {
				objects = append(objects,
					&corev1.Node{ObjectMeta: metav1.ObjectMeta{
						Name:        node,
						Annotations: map[string]string{k8s.RelocationReservePercentAnnotationKey: "10"},
					}},
					&meshstorv1.MeshStorNodeDevice{
						ObjectMeta: metav1.ObjectMeta{Name: node + "-nvme0n1"},
						Spec:       meshstorv1.MeshStorNodeDeviceSpec{Node: node, Device: "nvme0n1", SectorSize: testSectorSize, Size: resource.MustParse("100Gi")},
						Status:     meshstorv1.MeshStorNodeDeviceStatus{BiggestUsableFreeSpace: resource.MustParse(free)},
					},
				)
			}
			controller := newControllerWithObjects(t, objects...)
			parameters := map[string]string{
				k8s.ReplicaCountContextKey: "2",
				k8s.StripeWidthContextKey:  "1",
				k8s.SectorSizeContextKey:   "512",
			}
			if tt.claimName != "" {
				parameters[k8s.ClaimNameContextKey] = tt.claimName
				parameters[k8s.ClaimNamespaceContextKey] = "apps"
			}
			volumeName := "vol-selected-node-" + strconv.Itoa(index)

			_, err := controller.CreateVolume(ctx, &csi.CreateVolumeRequest{
				Name: volumeName,
				VolumeCapabilities: []*csi.VolumeCapability{{
					AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER},
					AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{FsType: "xfs"}},
				}},
				CapacityRange: &csi.CapacityRange{RequiredBytes: 10 << 30},
				Parameters:    parameters,
			})
			if status.Code(err) != tt.wantErr {
				t.Fatalf("expected %v, got: %v", tt.wantErr, err)
			}
			_, err = controller.k8sClient.GetVolume(ctx, volumeName)
			if tt.wantErr != codes.OK && status.Code(err) != codes.NotFound {
				t.Fatalf("a refused create must not leave a volume CR, got: %v", err)
			}
		})
	}
}
