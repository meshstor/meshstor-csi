// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package k8s_test

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

func TestAlignToMiB(t *testing.T) {
	t.Parallel()

	const mib = int64(1024 * 1024)
	testCases := []struct {
		name     string
		input    int64
		expected int64
	}{
		{name: "one_byte", input: 1, expected: mib},
		{name: "exact_mib", input: mib, expected: mib},
		{name: "mib_plus_one", input: mib + 1, expected: 2 * mib},
		{name: "half_mib", input: mib / 2, expected: mib},
		{name: "two_mib", input: 2 * mib, expected: 2 * mib},
		{name: "large_unaligned", input: 100*mib + 1, expected: 101 * mib},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			actual := k8s.AlignToMiB(testCase.input)
			if actual != testCase.expected {
				t.Fatalf("AlignToMiB(%d)=%d, want %d", testCase.input, actual, testCase.expected)
			}
		})
	}
}

// Kubernetes gives a node up in two ways: an operator adds the out-of-service
// taint, or the Ready condition has not been True for the volume's
// ownerNotReadyTimeout (by default the six minutes the attach-detach controller
// waits before it force-detaches). The node lifecycle controller stamps the
// transition when kubelet stops reporting, so a dead node writes nothing. A
// node without a timed Ready condition is not given up: that fails closed.
func TestIsNodeOutOfService(t *testing.T) {
	t.Parallel()

	nodeReadyFor := func(conditionStatus corev1.ConditionStatus, since time.Duration) corev1.Node {
		return corev1.Node{Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{
			Type: corev1.NodeReady, Status: conditionStatus, LastTransitionTime: metav1.NewTime(time.Now().Add(-since)),
		}}}}
	}
	tainted := nodeReadyFor(corev1.ConditionTrue, time.Minute)
	tainted.Spec.Taints = []corev1.Taint{{Key: corev1.TaintNodeOutOfService, Effect: corev1.TaintEffectNoExecute}}
	untimed := corev1.Node{Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionFalse}}}}

	const defaultTimeout = 6 * time.Minute
	testCases := []struct {
		name     string
		node     corev1.Node
		timeout  time.Duration
		expected bool
	}{
		{name: "ready", node: nodeReadyFor(corev1.ConditionTrue, 7*time.Minute), timeout: defaultTimeout, expected: false},
		{name: "not_ready_for_a_minute", node: nodeReadyFor(corev1.ConditionFalse, time.Minute), timeout: defaultTimeout, expected: false},
		{name: "not_ready_for_the_timeout", node: nodeReadyFor(corev1.ConditionFalse, 7*time.Minute), timeout: defaultTimeout, expected: true},
		{name: "unknown_for_the_timeout", node: nodeReadyFor(corev1.ConditionUnknown, 7*time.Minute), timeout: defaultTimeout, expected: true},
		{name: "not_ready_for_two_minutes_under_a_one_minute_timeout", node: nodeReadyFor(corev1.ConditionUnknown, 2*time.Minute), timeout: time.Minute, expected: true},
		{name: "not_ready_for_half_a_minute_under_a_one_minute_timeout", node: nodeReadyFor(corev1.ConditionUnknown, 30*time.Second), timeout: time.Minute, expected: false},
		{name: "tainted_out_of_service_while_ready", node: tainted, timeout: defaultTimeout, expected: true},
		{name: "no_ready_condition", node: corev1.Node{}, timeout: defaultTimeout, expected: false},
		{name: "not_ready_without_a_transition_time", node: untimed, timeout: defaultTimeout, expected: false},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			actual := k8s.IsNodeOutOfService(testCase.node, testCase.timeout)
			if actual != testCase.expected {
				t.Fatalf("IsNodeOutOfService(%s)=%v, want %v", testCase.name, actual, testCase.expected)
			}
		})
	}
}

func TestPartitionSizeBytes(t *testing.T) {
	t.Parallel()

	const mib = int64(1024 * 1024)
	testCases := []struct {
		name          string
		totalCapacity int64
		stripeWidth   int
		expected      int64
	}{
		{name: "single_drive", totalCapacity: 100 * mib, stripeWidth: 1, expected: 100 * mib},
		{name: "two_drives", totalCapacity: 100 * mib, stripeWidth: 2, expected: 50 * mib},
		{name: "three_drives", totalCapacity: 102 * mib, stripeWidth: 3, expected: 34 * mib},
		{name: "zero_dpc_defaults_to_one", totalCapacity: 100 * mib, stripeWidth: 0, expected: 100 * mib},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			actual := k8s.PartitionSizeBytes(testCase.totalCapacity, testCase.stripeWidth)
			if actual != testCase.expected {
				t.Fatalf("PartitionSizeBytes(%d, %d)=%d, want %d", testCase.totalCapacity, testCase.stripeWidth, actual, testCase.expected)
			}
		})
	}
}

func TestParseSelectedBlockDevicesLabelValue(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name                           string
		selectedBlockDevicesLabelValue string
		wantDeviceNames                []string
	}{
		{
			name:                           "empty",
			selectedBlockDevicesLabelValue: "",
			wantDeviceNames:                []string{},
		},
		{
			name:                           "whitespace_only",
			selectedBlockDevicesLabelValue: "   ",
			wantDeviceNames:                []string{},
		},
		{
			name:                           "single_device",
			selectedBlockDevicesLabelValue: "nvme0n1",
			wantDeviceNames:                []string{"nvme0n1"},
		},
		{
			name:                           "two_devices",
			selectedBlockDevicesLabelValue: "nvme0n1..sda",
			wantDeviceNames:                []string{"nvme0n1", "sda"},
		},
		{
			name:                           "extra_separators",
			selectedBlockDevicesLabelValue: "..nvme0n1....sda..",
			wantDeviceNames:                []string{"nvme0n1", "sda"},
		},
		{
			name:                           "keeps_order",
			selectedBlockDevicesLabelValue: "sda..nvme0n1",
			wantDeviceNames:                []string{"sda", "nvme0n1"},
		},
		{
			name:                           "by_id_device_names",
			selectedBlockDevicesLabelValue: "nvme-Lexar_SSD_NM620_256GB_QE6638R007561P1157..nvme-Samsung_SSD_990_PRO_1TB_S7DBNJ0X123456",
			wantDeviceNames:                []string{"nvme-Lexar_SSD_NM620_256GB_QE6638R007561P1157", "nvme-Samsung_SSD_990_PRO_1TB_S7DBNJ0X123456"},
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			gotDeviceNames := k8s.ParseSelectedBlockDevicesLabelValue(map[string]string{k8s.SelectedBlockDevicesLabelKey: testCase.selectedBlockDevicesLabelValue})
			if !reflect.DeepEqual(gotDeviceNames, testCase.wantDeviceNames) {
				t.Fatalf("ParseSelectedBlockDevicesLabelValue(%q)=%v, want %v", testCase.selectedBlockDevicesLabelValue, gotDeviceNames, testCase.wantDeviceNames)
			}
		})
	}
}

func TestGetPartitionCapacityBytes(t *testing.T) {
	t.Parallel()

	volumeResource := &meshstorv1.MeshStorVolume{
		Spec: meshstorv1.MeshStorVolumeSpec{
			Capacity:    *resource.NewQuantity(2048, resource.BinarySI),
			StripeWidth: 1,
		},
	}
	partitionBytes, err := k8s.GetPartitionCapacityBytes(volumeResource)
	if err != nil {
		t.Fatalf("GetPartitionCapacityBytes returned error: %v", err)
	}
	if partitionBytes != 2048 {
		t.Fatalf("partitionBytes=%d, want %d", partitionBytes, 2048)
	}

	stripedVolume := &meshstorv1.MeshStorVolume{
		Spec: meshstorv1.MeshStorVolumeSpec{
			Capacity:    *resource.NewQuantity(4096, resource.BinarySI),
			StripeWidth: 2,
		},
	}
	partitionBytes, err = k8s.GetPartitionCapacityBytes(stripedVolume)
	if err != nil {
		t.Fatalf("GetPartitionCapacityBytes returned error: %v", err)
	}
	if partitionBytes != 2048 {
		t.Fatalf("partitionBytes=%d, want %d", partitionBytes, 2048)
	}

	negativeVolumeResource := &meshstorv1.MeshStorVolume{
		Spec: meshstorv1.MeshStorVolumeSpec{
			Capacity: *resource.NewQuantity(-1, resource.BinarySI),
		},
	}
	partitionBytes, err = k8s.GetPartitionCapacityBytes(negativeVolumeResource)
	if err == nil {
		t.Fatal("GetPartitionCapacityBytes expected error, got nil")
	}
	if !errors.Is(err, k8s.ErrInvalidVolumeCapacityBytes) {
		t.Fatalf("error=%v, want ErrInvalidVolumeCapacityBytes", err)
	}
	if partitionBytes != 0 {
		t.Fatalf("partitionBytes=%d, want %d", partitionBytes, 0)
	}
}

//nolint:funlen // it is just long, not complex
func TestGetNodeNetworkAddress(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	testCases := []struct {
		name                            string
		annotations                     map[string]string
		addresses                       []corev1.NodeAddress
		expectedNetworkAddress          string
		expectedSecondaryNetworkAddress string
	}{
		{
			name: "annotation_preferred",
			annotations: map[string]string{
				k8s.AddressTCPLabelKey:  "10.0.0.1/24, 10.0.0.2/24",
				k8s.AddressRDMALabelKey: "192.168.0.1/24",
			},
			addresses: []corev1.NodeAddress{
				{
					Type:    corev1.NodeInternalIP,
					Address: "10.1.0.1",
				},
			},
			expectedNetworkAddress:          "10.0.0.1/24,10.0.0.2/24",
			expectedSecondaryNetworkAddress: "192.168.0.1/24",
		},
		{
			name: "fallback_to_internal_address",
			annotations: map[string]string{
				k8s.AddressRDMALabelKey: "192.168.1.1/24",
			},
			addresses: []corev1.NodeAddress{
				{
					Type:    corev1.NodeInternalIP,
					Address: "10.2.0.1",
				},
			},
			expectedNetworkAddress:          "10.2.0.1",
			expectedSecondaryNetworkAddress: "192.168.1.1/24",
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			node := corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "node-one",
					Annotations: testCase.annotations,
				},
				Status: corev1.NodeStatus{
					Addresses: testCase.addresses,
				},
			}

			networkAddress, secondaryNetworkAddress := k8s.GetNodeNetworkAddress(ctx, node)
			if networkAddress != testCase.expectedNetworkAddress {
				t.Fatalf("networkAddress=%q, want %q", networkAddress, testCase.expectedNetworkAddress)
			}
			if secondaryNetworkAddress != testCase.expectedSecondaryNetworkAddress {
				t.Fatalf("secondaryNetworkAddress=%q, want %q", secondaryNetworkAddress, testCase.expectedSecondaryNetworkAddress)
			}
		})
	}
}

func TestGetNodesFromVolumeCRPartitions(t *testing.T) {
	t.Parallel()

	partitions := []meshstorv1.MeshStorVolumePartition{
		{
			NodeID:        "local-node",
			PartitionUUID: "partition-local",
			State:         k8s.StateCreated,
		},
		{
			NodeID:        "remote-node-one",
			PartitionUUID: "partition-remote-one",
			State:         k8s.StateSyncing,
		},
		{
			NodeID:        "remote-node-two",
			PartitionUUID: "partition-remote-two",
			State:         k8s.StateSynced,
		},
	}

	remoteNodeIDs := k8s.GetNodesFromVolumeCRPartitions(partitions, "local-node")
	expectedNodeIDs := []string{"remote-node-one", "remote-node-two"}
	if !reflect.DeepEqual(remoteNodeIDs, expectedNodeIDs) {
		t.Fatalf("remoteNodeIDs=%v, want %v", remoteNodeIDs, expectedNodeIDs)
	}
}

func TestParseRequestedReplicas(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name          string
		volumeContext map[string]string
		expected      int
		expectError   bool
	}{
		{
			name:          "missing_key",
			volumeContext: map[string]string{},
			expected:      k8s.ReplicaCountDefaultValue,
			expectError:   false,
		},
		{
			name:          "valid_value",
			volumeContext: map[string]string{k8s.ReplicaCountContextKey: "3"},
			expected:      3,
			expectError:   false,
		},
		{
			name:          "invalid_value",
			volumeContext: map[string]string{k8s.ReplicaCountContextKey: "not-a-number"},
			expected:      k8s.ReplicaCountDefaultValue,
			expectError:   true,
		},
		{
			name:          "zero_value",
			volumeContext: map[string]string{k8s.ReplicaCountContextKey: "0"},
			expected:      k8s.ReplicaCountDefaultValue,
			expectError:   true,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			replicaCount, err := k8s.ParseVolumeContextValue(testCase.volumeContext, k8s.ReplicaCountContextKey)
			if testCase.expectError {
				if err == nil {
					t.Fatal("ParseVolumeContextValue expected error, got nil")
				}
				if !errors.Is(err, k8s.ErrInvalidVolumeValue) {
					t.Fatalf("error=%v, want ErrInvalidVolumeValue", err)
				}
			} else if err != nil {
				t.Fatalf("ParseVolumeContextValue returned error: %v", err)
			}

			if replicaCount != testCase.expected {
				t.Fatalf("replicaCount=%d, want %d", replicaCount, testCase.expected)
			}
		})
	}
}

func TestGetStartIndexFromStartingToken(t *testing.T) {
	t.Parallel()

	volumes := []meshstorv1.MeshStorVolume{
		{ObjectMeta: metav1.ObjectMeta{Name: "vol-a"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "vol-c"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "vol-e"}},
	}

	testCases := []struct {
		name          string
		startingToken string
		expectedIndex int
		expectError   bool
	}{
		{
			name:          "empty_token",
			startingToken: "",
			expectedIndex: 0,
		},
		{
			name:          "existing_token_first",
			startingToken: "vol-a",
			expectedIndex: 1, // Start after "vol-a"
		},
		{
			name:          "existing_token_middle",
			startingToken: "vol-c",
			expectedIndex: 2, // Start after "vol-c"
		},
		{
			name:          "missing_token_before_start",
			startingToken: "vol-0", // Less than "vol-a"
			expectedIndex: 0,       // Start at "vol-a"
			expectError:   true,
		},
		{
			name:          "missing_token_between",
			startingToken: "vol-b", // Between "vol-a" and "vol-c"
			expectedIndex: 0,
			expectError:   true,
		},
		{
			name:          "missing_token_after_end",
			startingToken: "vol-z", // After "vol-e"
			expectedIndex: 0,
			expectError:   true,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			index, err := k8s.GetStartIndexFromStartingToken(volumes, testCase.startingToken)
			if testCase.expectError {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
			} else if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if index != testCase.expectedIndex {
				t.Fatalf("index=%d, want %d", index, testCase.expectedIndex)
			}
		})
	}
}

func TestGetPartitionsFromVolumeCR(t *testing.T) {
	t.Parallel()

	namespaceID := uint32(7)
	namespaceID2 := uint32(42)
	partitions := []meshstorv1.MeshStorVolumePartition{
		{
			NodeID:            "local-node",
			PartitionUUID:     "local-partition-uuid",
			NVMEoFNamespaceID: namespaceID,
			State:             "Created",
		},
		{
			NodeID:            "remote-node-one",
			PartitionUUID:     "remote-partition-uuid-one",
			NVMEoFNamespaceID: namespaceID,
			State:             "Created",
		},
		{
			NodeID:            "remote-node-two",
			PartitionUUID:     "remote-partition-uuid-two",
			NVMEoFNamespaceID: namespaceID2,
			State:             "Deleting",
		},
		{
			NodeID:            "remote-node-three",
			PartitionUUID:     "remote-partition-uuid-three",
			NVMEoFNamespaceID: namespaceID2,
			State:             "Syncing",
		},
	}

	localPartitionUUIDs, remotePartitions := k8s.GetPartitionsFromVolumeCR(partitions, "local-node")
	expectedLocalUUIDs := []string{"local-partition-uuid"}
	if !reflect.DeepEqual(localPartitionUUIDs, expectedLocalUUIDs) {
		t.Fatalf("localPartitionUUIDs=%v, want %v", localPartitionUUIDs, expectedLocalUUIDs)
	}

	expectedRemotePartitions := []k8s.RemotePartition{
		{
			RemoteNodeID:      "remote-node-one",
			PartitionUUID:     "remote-partition-uuid-one",
			NVMEoFNamespaceID: namespaceID,
		},
		{
			RemoteNodeID:      "remote-node-three",
			PartitionUUID:     "remote-partition-uuid-three",
			NVMEoFNamespaceID: namespaceID2,
		},
	}
	if !reflect.DeepEqual(remotePartitions, expectedRemotePartitions) {
		t.Fatalf("remotePartitions=%v, want %v", remotePartitions, expectedRemotePartitions)
	}
}

//nolint:funlen // table-driven test
func TestAnnotationMatchesRDMAAddresses(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		annotation string
		discovered []string
		want       bool
	}{
		{
			name:       "empty annotation with empty discovery matches",
			annotation: "",
			discovered: []string{},
			want:       true,
		},
		{
			name:       "empty annotation with one discovered address does not match",
			annotation: "",
			discovered: []string{"10.0.0.5"},
			want:       false,
		},
		{
			name:       "single address exact match",
			annotation: "10.0.0.5",
			discovered: []string{"10.0.0.5"},
			want:       true,
		},
		{
			name:       "two addresses same order match",
			annotation: "10.0.0.5,10.0.1.5",
			discovered: []string{"10.0.0.5", "10.0.1.5"},
			want:       true,
		},
		{
			name:       "two addresses reversed order still match",
			annotation: "10.0.1.5,10.0.0.5",
			discovered: []string{"10.0.0.5", "10.0.1.5"},
			want:       true,
		},
		{
			name:       "annotation has extra whitespace still matches",
			annotation: " 10.0.0.5 , 10.0.1.5 ",
			discovered: []string{"10.0.0.5", "10.0.1.5"},
			want:       true,
		},
		{
			name:       "annotation has fewer addresses does not match",
			annotation: "10.0.0.5",
			discovered: []string{"10.0.0.5", "10.0.1.5"},
			want:       false,
		},
		{
			name:       "annotation has different address does not match",
			annotation: "10.0.0.6",
			discovered: []string{"10.0.0.5"},
			want:       false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := k8s.AnnotationMatchesRDMAAddresses(tt.annotation, tt.discovered)
			if got != tt.want {
				t.Fatalf("AnnotationMatchesRDMAAddresses(%q, %v) = %v, want %v", tt.annotation, tt.discovered, got, tt.want)
			}
		})
	}
}

func TestParseVolumeContextValue_StripeWidthMax(t *testing.T) {
	t.Parallel()
	_, err := k8s.ParseVolumeContextValue(map[string]string{"stripeWidth": "100"}, k8s.StripeWidthContextKey)
	if err == nil {
		t.Fatal("stripeWidth=100 must be rejected")
	}
	got, err := k8s.ParseVolumeContextValue(map[string]string{"stripeWidth": "99"}, k8s.StripeWidthContextKey)
	if err != nil || got != 99 {
		t.Fatalf("stripeWidth=99 got (%d,%v), want (99,nil)", got, err)
	}
}

// A partition still being zeroed is recorded as Creating so the delete path
// can find it by UUID while nothing exports or mounts it. Any other media type,
// including an unreadable one, keeps today's Created.
func TestLocalPartitionState(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name          string
		partitionType string
		expected      string
	}{
		{name: "creating", partitionType: blkid.CreatingPartitionType, expected: k8s.StateCreating},
		{name: "linux_raid", partitionType: linuxRAIDPartitionType, expected: k8s.StateCreated},
		{name: "unknown_type", partitionType: "", expected: k8s.StateCreated},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			actual := k8s.LocalPartitionState(blkid.DeviceInfo{PartitionUUID: "u-local", PartitionType: testCase.partitionType})
			if actual != testCase.expected {
				t.Fatalf("LocalPartitionState(type %q)=%q, want %q", testCase.partitionType, actual, testCase.expected)
			}
		})
	}
}
