// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package k8s_test

import (
	"context"
	"errors"
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
)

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

func TestGetPartitionState(t *testing.T) {
	t.Parallel()

	partitions := []meshstorv1.MeshStorVolumePartition{
		{
			NodeID:        "node-one",
			PartitionUUID: "partition-one",
			State:         k8s.StateCreated,
		},
		{
			NodeID:        "node-two",
			PartitionUUID: "partition-two",
			State:         k8s.StateSyncing,
		},
	}

	state, found := k8s.GetPartitionState(partitions, "node-two")
	if !found {
		t.Fatal("GetPartitionState returned found=false, want true")
	}
	if state != k8s.StateSyncing {
		t.Fatalf("GetPartitionState state=%q, want %q", state, k8s.StateSyncing)
	}

	state, found = k8s.GetPartitionState(partitions, "node-three")
	if found {
		t.Fatal("GetPartitionState returned found=true, want false")
	}
	if state != "" {
		t.Fatalf("GetPartitionState state=%q, want empty string", state)
	}
}

func TestGetVolumeCapacityBytes(t *testing.T) {
	t.Parallel()

	volumeResource := &meshstorv1.MeshStorVolume{
		Spec: meshstorv1.MeshStorVolumeSpec{
			CapacityBytes: 2048,
		},
	}
	capacityBytes, err := k8s.GetVolumeCapacityBytes(volumeResource)
	if err != nil {
		t.Fatalf("GetVolumeCapacityBytes returned error: %v", err)
	}
	if capacityBytes != 2048 {
		t.Fatalf("capacityBytes=%d, want %d", capacityBytes, 2048)
	}

	negativeVolumeResource := &meshstorv1.MeshStorVolume{
		Spec: meshstorv1.MeshStorVolumeSpec{
			CapacityBytes: -1,
		},
	}
	capacityBytes, err = k8s.GetVolumeCapacityBytes(negativeVolumeResource)
	if err == nil {
		t.Fatal("GetVolumeCapacityBytes expected error, got nil")
	}
	if !errors.Is(err, k8s.ErrInvalidVolumeCapacityBytes) {
		t.Fatalf("error=%v, want ErrInvalidVolumeCapacityBytes", err)
	}
	if capacityBytes != 0 {
		t.Fatalf("capacityBytes=%d, want %d", capacityBytes, 0)
	}
}

func TestGetHumanReadableSize(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name       string
		valueBytes uint64
		expected   string
	}{
		{name: "bytes", valueBytes: 1, expected: "1B"},
		{name: "kilobytes_exact", valueBytes: 1024, expected: "1Ki"},
		{name: "kilobytes_fraction", valueBytes: 1536, expected: "1.5Ki"},
		{name: "mebibytes", valueBytes: 1024 * 1024, expected: "1Mi"},
		{name: "gibibytes", valueBytes: 5 * 1024 * 1024 * 1024, expected: "5Gi"},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			actual := k8s.GetHumanReadableSize(testCase.valueBytes)
			if actual != testCase.expected {
				t.Fatalf("GetHumanReadableSize(%d)=%q, want %q", testCase.valueBytes, actual, testCase.expected)
			}
		})
	}
}

func TestParseHumanReadableSize(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name          string
		value         string
		expectedBytes int64
	}{
		{name: "nil", value: "", expectedBytes: 0},
		{name: "bytes", value: "1B", expectedBytes: 1},
		{name: "kilobytes_exact", value: "1Ki", expectedBytes: 1024},
		{name: "kilobytes_fraction", value: "1.5Ki", expectedBytes: 1536},
		{name: "mebibytes", value: "2Mi", expectedBytes: 2 * 1024 * 1024},
		{name: "trim_spaces", value: " 1Gi ", expectedBytes: 1024 * 1024 * 1024},
		{name: "zero_bytes", value: "0B", expectedBytes: 0},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			actualBytes, err := k8s.ParseHumanReadableSize(testCase.value)
			if err != nil {
				t.Fatalf("ParseHumanReadableSize(%q) returned error: %v", testCase.value, err)
			}
			if actualBytes != testCase.expectedBytes {
				t.Fatalf("ParseHumanReadableSize(%q)=%d, want %d", testCase.value, actualBytes, testCase.expectedBytes)
			}
		})
	}

	errorValues := []string{"1Zi", "-1Gi", "Gi"}
	for _, value := range errorValues {
		t.Run("invalid_"+value, func(t *testing.T) {
			t.Parallel()

			_, err := k8s.ParseHumanReadableSize(value)
			if err == nil {
				t.Fatalf("ParseHumanReadableSize(%q) expected error, got nil", value)
			}

			if !errors.Is(err, k8s.ErrInvalidVolumeValue) && !errors.Is(err, k8s.ErrInvalidVolumeUnit) {
				t.Fatalf("error=%v, want ErrInvalidVolumeValue or ErrInvalidVolumeUnit", err)
			}
		})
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
			expected:      k8s.NumberOfCopiesDefaultValue,
			expectError:   false,
		},
		{
			name:          "valid_value",
			volumeContext: map[string]string{k8s.NumberOfCopiesContextKey: "3"},
			expected:      3,
			expectError:   false,
		},
		{
			name:          "invalid_value",
			volumeContext: map[string]string{k8s.NumberOfCopiesContextKey: "not-a-number"},
			expected:      k8s.NumberOfCopiesDefaultValue,
			expectError:   true,
		},
		{
			name:          "zero_value",
			volumeContext: map[string]string{k8s.NumberOfCopiesContextKey: "0"},
			expected:      k8s.NumberOfCopiesDefaultValue,
			expectError:   true,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			numberOfCopies, err := k8s.ParseVolumeContextValue(testCase.volumeContext, k8s.NumberOfCopiesContextKey)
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

			if numberOfCopies != testCase.expected {
				t.Fatalf("numberOfCopies=%d, want %d", numberOfCopies, testCase.expected)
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
