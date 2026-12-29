// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package k8s_test

import (
	"errors"
	"maps"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
)

func TestIsNodeReady(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name     string
		node     corev1.Node
		expected bool
	}{
		{
			name: "ready_node",
			node: corev1.Node{
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{Type: corev1.NodeReady, Status: corev1.ConditionTrue},
					},
				},
			},
			expected: true,
		},
		{
			name: "not_ready_node",
			node: corev1.Node{
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{Type: corev1.NodeReady, Status: corev1.ConditionFalse},
					},
				},
			},
			expected: false,
		},
		{
			name: "no_ready_condition",
			node: corev1.Node{
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{Type: corev1.NodeMemoryPressure, Status: corev1.ConditionFalse},
					},
				},
			},
			expected: false,
		},
		{
			name: "no_conditions",
			node: corev1.Node{
				Status: corev1.NodeStatus{},
			},
			expected: false,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			result := k8s.IsNodeReady(testCase.node)
			if result != testCase.expected {
				t.Fatalf("IsNodeReady()=%v, want %v", result, testCase.expected)
			}
		})
	}
}

// A pod on its way out, or one that has finished, starts no container again.
func TestIsPodLeaving(t *testing.T) {
	t.Parallel()
	now := metav1.Now()
	testCases := map[string]struct {
		pod      corev1.Pod
		expected bool
	}{
		"running":     {pod: corev1.Pod{Status: corev1.PodStatus{Phase: corev1.PodRunning}}},
		"pending":     {pod: corev1.Pod{Status: corev1.PodStatus{Phase: corev1.PodPending}}},
		"terminating": {pod: corev1.Pod{ObjectMeta: metav1.ObjectMeta{DeletionTimestamp: &now}, Status: corev1.PodStatus{Phase: corev1.PodRunning}}, expected: true},
		"succeeded":   {pod: corev1.Pod{Status: corev1.PodStatus{Phase: corev1.PodSucceeded}}, expected: true},
		"failed":      {pod: corev1.Pod{Status: corev1.PodStatus{Phase: corev1.PodFailed}}, expected: true},
	}
	for name, testCase := range testCases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			result := k8s.IsPodLeaving(&testCase.pod)
			if result != testCase.expected {
				t.Fatalf("IsPodLeaving() = %v, want %v", result, testCase.expected)
			}
		})
	}
}

//nolint:funlen // table-driven test
func TestIsPodManaged(t *testing.T) {
	t.Parallel()

	controller := true
	testCases := []struct {
		name     string
		pod      *corev1.Pod
		expected bool
	}{
		{
			name: "managed_by_statefulset",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					OwnerReferences: []metav1.OwnerReference{
						{Kind: "StatefulSet", Name: "my-sts", Controller: &controller},
					},
				},
			},
			expected: true,
		},
		{
			name: "managed_by_daemonset",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					OwnerReferences: []metav1.OwnerReference{
						{Kind: "DaemonSet", Name: "my-ds", Controller: &controller},
					},
				},
			},
			expected: true,
		},
		{
			name: "managed_by_replicaset",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					OwnerReferences: []metav1.OwnerReference{
						{Kind: "ReplicaSet", Name: "my-rs", Controller: &controller},
					},
				},
			},
			expected: true,
		},
		{
			name: "not_managed",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{},
			},
			expected: false,
		},
		{
			name: "managed_by_job",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					OwnerReferences: []metav1.OwnerReference{
						{Kind: "Job", Name: "my-job", Controller: &controller},
					},
				},
			},
			expected: true,
		},
		{
			name: "managed_by_operator_kind",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					OwnerReferences: []metav1.OwnerReference{
						{APIVersion: "postgresql.cnpg.io/v1", Kind: "Cluster", Name: "my-db", Controller: &controller},
					},
				},
			},
			expected: true,
		},
		{
			name: "owner_without_controller_flag",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					OwnerReferences: []metav1.OwnerReference{
						{Kind: "StatefulSet", Name: "my-sts"},
					},
				},
			},
			expected: false,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			result := k8s.IsPodManaged(testCase.pod)
			if result != testCase.expected {
				t.Fatalf("IsPodManaged()=%v, want %v", result, testCase.expected)
			}
		})
	}
}

func TestGetGracePeriodSeconds(t *testing.T) {
	t.Parallel()

	// Default grace period
	pod := &corev1.Pod{}
	result := k8s.GetGracePeriodSeconds(pod)
	if result != k8s.DefaultGracePeriodSeconds {
		t.Fatalf("default grace period=%d, want %d", result, k8s.DefaultGracePeriodSeconds)
	}

	// Custom grace period
	customGrace := int64(30)
	podWithGrace := &corev1.Pod{
		Spec: corev1.PodSpec{
			TerminationGracePeriodSeconds: &customGrace,
		},
	}
	result = k8s.GetGracePeriodSeconds(podWithGrace)
	if result != customGrace {
		t.Fatalf("custom grace period=%d, want %d", result, customGrace)
	}
}

func TestGetPodUIDFromTargetPath(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name        string
		targetPath  string
		expectedUID string
		expectError bool
	}{
		{
			name:        "valid_path",
			targetPath:  "/var/lib/kubelet/pods/abc-123-def/volumes/kubernetes.io~csi/pvc-1/mount",
			expectedUID: "abc-123-def",
		},
		{
			name:        "no_pods_segment",
			targetPath:  "/var/lib/kubelet/volumes/pvc-1/mount",
			expectError: true,
		},
		{
			name:        "pods_at_end",
			targetPath:  "/var/lib/pods",
			expectError: true,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			uid, err := k8s.GetPodUIDFromTargetPath(testCase.targetPath)
			if testCase.expectError {
				if err == nil {
					t.Fatal("expected error, got nil")
				}

				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if uid != testCase.expectedUID {
				t.Fatalf("uid=%q, want %q", uid, testCase.expectedUID)
			}
		})
	}
}

// TestGetPodUIDFromTargetPath_FolderNamedPods: the kubelet directory may lie
// below a folder named pods, and a pod's volume is also mounted for a subPath.
func TestGetPodUIDFromTargetPath_FolderNamedPods(t *testing.T) {
	t.Parallel()
	const staging = "/plugins/kubernetes.io/csi/io.meshstor.csi.mesh/2645ed41/globalmount"
	const podUID = "abc-123-def"
	podUIDs := map[string]string{
		"/var/lib/kubelet/pods/" + podUID + "/volume-subpaths/pvc-1/writer/0":          podUID,
		"/data/pods/kubelet/pods/" + podUID + "/volumes/kubernetes.io~csi/pvc-1/mount": podUID,
		"/data/pods/pods/" + podUID + "/volumes/kubernetes.io~csi/pvc-1/mount":         podUID,
		"/data/pods/kubelet/pods/" + podUID + "/volume-subpaths/pvc-1/writer/0":        podUID,
		"/data/pods/kubelet" + staging:                                                 "",
		"/data/pods" + staging:                                                         "",
	}
	for targetPath, wantUID := range podUIDs {
		gotUID, err := k8s.GetPodUIDFromTargetPath(targetPath)
		if wantUID == "" {
			require.ErrorIs(t, err, k8s.ErrFailedToExtractPodUUID, targetPath)

			continue
		}
		require.NoError(t, err, targetPath)
		assert.Equal(t, wantUID, gotUID, targetPath)
	}
}

func TestGetNodeLabelFromName(t *testing.T) {
	t.Parallel()

	// Deterministic: same name should always produce same label
	label1, err := k8s.GetNodeLabelFromName("node-one")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	label2, err := k8s.GetNodeLabelFromName("node-one")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if label1 != label2 {
		t.Fatalf("labels not deterministic: %q != %q", label1, label2)
	}

	// Different names produce different labels
	label3, err := k8s.GetNodeLabelFromName("node-two")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if label1 == label3 {
		t.Fatalf("different names produced same label: %q", label1)
	}
}

func TestParseVolumeContextValue_StripeWidth(t *testing.T) {
	t.Parallel()

	// Default value when missing
	val, err := k8s.ParseVolumeContextValue(map[string]string{}, k8s.StripeWidthContextKey)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if val != k8s.StripeWidthDefaultValue {
		t.Fatalf("default value=%d, want %d", val, k8s.StripeWidthDefaultValue)
	}

	// Valid value
	val, err = k8s.ParseVolumeContextValue(map[string]string{k8s.StripeWidthContextKey: "2"}, k8s.StripeWidthContextKey)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if val != 2 {
		t.Fatalf("value=%d, want 2", val)
	}

	// Invalid field name
	_, err = k8s.ParseVolumeContextValue(map[string]string{}, "invalidField")
	if err == nil {
		t.Fatal("expected error for invalid field name")
	}
}

func TestParseVolumeContextValue_MemberMissingTimeout(t *testing.T) {
	t.Parallel()

	// Default value when missing
	val, err := k8s.ParseVolumeContextValue(map[string]string{}, k8s.MemberMissingTimeoutContextKey)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if val != k8s.MemberMissingTimeoutDefaultValue {
		t.Fatalf("default value=%d, want %d", val, k8s.MemberMissingTimeoutDefaultValue)
	}

	// Valid value
	val, err = k8s.ParseVolumeContextValue(map[string]string{k8s.MemberMissingTimeoutContextKey: "120"}, k8s.MemberMissingTimeoutContextKey)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if val != 120 {
		t.Fatalf("value=%d, want 120", val)
	}

	// Below minimum (less than 60 seconds)
	_, err = k8s.ParseVolumeContextValue(map[string]string{k8s.MemberMissingTimeoutContextKey: "30"}, k8s.MemberMissingTimeoutContextKey)
	if err == nil {
		t.Fatal("expected error for below-minimum value")
	}
}

func TestGetMemberMissingTimeout(t *testing.T) {
	t.Parallel()

	// Default value when spec value is below minimum.
	volumeCR := &meshstorv1.MeshStorVolume{
		Spec: meshstorv1.MeshStorVolumeSpec{MemberMissingTimeout: 0},
	}
	got := k8s.GetMemberMissingTimeout(volumeCR)
	want := time.Duration(k8s.MemberMissingTimeoutDefaultValue) * time.Second
	if got != want {
		t.Fatalf("got %v, want %v", got, want)
	}

	// Custom value in seconds.
	volumeCR.Spec.MemberMissingTimeout = 120
	got = k8s.GetMemberMissingTimeout(volumeCR)
	want = 120 * time.Second
	if got != want {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestParseVolumeContextValue_MemberRequestedTimeout(t *testing.T) {
	t.Parallel()

	val, err := k8s.ParseVolumeContextValue(map[string]string{}, k8s.MemberRequestedTimeoutContextKey)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if val != 300 {
		t.Fatalf("default value=%d, want 300", val)
	}

	val, err = k8s.ParseVolumeContextValue(map[string]string{k8s.MemberRequestedTimeoutContextKey: "200"}, k8s.MemberRequestedTimeoutContextKey)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if val != 200 {
		t.Fatalf("value=%d, want 200", val)
	}

	val, err = k8s.ParseVolumeContextValue(map[string]string{k8s.MemberRequestedTimeoutContextKey: "120"}, k8s.MemberRequestedTimeoutContextKey)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if val != 120 {
		t.Fatalf("minimum value=%d, want 120", val)
	}

	_, err = k8s.ParseVolumeContextValue(map[string]string{k8s.MemberRequestedTimeoutContextKey: "119"}, k8s.MemberRequestedTimeoutContextKey)
	if err == nil {
		t.Fatal("expected error for below-minimum value")
	}
}

func TestGetMemberRequestedTimeout(t *testing.T) {
	t.Parallel()

	volumeCR := &meshstorv1.MeshStorVolume{}
	for _, tt := range []struct {
		seconds int
		want    time.Duration
	}{
		{0, 300 * time.Second},
		{119, 300 * time.Second},
		{120, 120 * time.Second},
		{600, 600 * time.Second},
	} {
		volumeCR.Spec.MemberRequestedTimeout = tt.seconds
		got := k8s.GetMemberRequestedTimeout(volumeCR)
		if got != tt.want {
			t.Fatalf("spec %d: got %v, want %v", tt.seconds, got, tt.want)
		}
	}
}

// A class without ownerNotReadyTimeout keeps the six minutes the attach-detach
// controller waits before it force-detaches; a value under one minute is refused.
func TestParseVolumeContextValue_OwnerNotReadyTimeout(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		value   string // empty: the class does not name the parameter
		want    int
		wantErr bool
	}{
		{value: "", want: 360},
		{value: "900", want: 900},
		{value: "60", want: 60},
		{value: "59", wantErr: true},
		{value: "garbage", wantErr: true},
	} {
		parameters := map[string]string{}
		if tt.value != "" {
			parameters[k8s.OwnerNotReadyTimeoutContextKey] = tt.value
		}
		got, err := k8s.ParseVolumeContextValue(parameters, k8s.OwnerNotReadyTimeoutContextKey)
		if (err != nil) != tt.wantErr {
			t.Fatalf("value %q: err = %v, wantErr %v", tt.value, err, tt.wantErr)
		}
		if !tt.wantErr && got != tt.want {
			t.Fatalf("value %q: got %d, want %d", tt.value, got, tt.want)
		}
	}
}

// A CR created before the field existed reads 0 and gets the default.
func TestGetOwnerNotReadyTimeout(t *testing.T) {
	t.Parallel()

	volumeCR := &meshstorv1.MeshStorVolume{}
	for _, tt := range []struct {
		seconds int
		want    time.Duration
	}{
		{0, 360 * time.Second},
		{59, 360 * time.Second},
		{60, 60 * time.Second},
		{900, 900 * time.Second},
	} {
		volumeCR.Spec.OwnerNotReadyTimeout = tt.seconds
		got := k8s.GetOwnerNotReadyTimeout(volumeCR)
		if got != tt.want {
			t.Fatalf("spec %d: got %v, want %v", tt.seconds, got, tt.want)
		}
	}
}

func TestParseVolumeContextString_Subsystem(t *testing.T) {
	t.Parallel()

	// Absent key returns the field default.
	val, err := k8s.ParseVolumeContextString(map[string]string{}, k8s.SubsystemContextKey)
	if err != nil {
		t.Fatalf("absent key: unexpected error: %v", err)
	}
	if val != "auto" {
		t.Fatalf("absent key: got %q, want %q", val, "auto")
	}

	for _, value := range []string{"auto", "md", "ms"} {
		got, err := k8s.ParseVolumeContextString(map[string]string{k8s.SubsystemContextKey: value}, k8s.SubsystemContextKey)
		if err != nil {
			t.Fatalf("value %q: unexpected error: %v", value, err)
		}
		if got != value {
			t.Fatalf("value %q: got %q", value, got)
		}
	}

	_, err = k8s.ParseVolumeContextString(map[string]string{k8s.SubsystemContextKey: "garbage"}, k8s.SubsystemContextKey)
	if err == nil {
		t.Fatal("unknown value: expected error, got nil")
	}
}

func TestParseVolumeContextString_Bitmap(t *testing.T) {
	t.Parallel()

	val, err := k8s.ParseVolumeContextString(map[string]string{}, k8s.BitmapContextKey)
	if err != nil {
		t.Fatalf("absent key: unexpected error: %v", err)
	}
	if val != "internal" {
		t.Fatalf("absent key: got %q, want %q", val, "internal")
	}

	for _, value := range []string{"internal", "lockless"} {
		got, err := k8s.ParseVolumeContextString(map[string]string{k8s.BitmapContextKey: value}, k8s.BitmapContextKey)
		if err != nil {
			t.Fatalf("value %q: unexpected error: %v", value, err)
		}
		if got != value {
			t.Fatalf("value %q: got %q", value, got)
		}
	}

	for _, bad := range []string{"auto", "none", "clustered", "garbage", ""} {
		_, err = k8s.ParseVolumeContextString(map[string]string{k8s.BitmapContextKey: bad}, k8s.BitmapContextKey)
		if err == nil {
			t.Fatalf("value %q: expected error, got nil", bad)
		}
	}
}

func TestParseStableWrites(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name          string
		volumeContext map[string]string
		want          bool
	}{
		{"absent", map[string]string{}, false},
		{"true", map[string]string{k8s.StableWritesContextKey: "true"}, true},
		{"false", map[string]string{k8s.StableWritesContextKey: "false"}, false},
	} {
		got, err := k8s.ParseStableWrites(tt.volumeContext)
		if err != nil {
			t.Fatalf("%s: unexpected error: %v", tt.name, err)
		}
		if got != tt.want {
			t.Fatalf("%s: got %v, want %v", tt.name, got, tt.want)
		}
	}

	for _, bad := range []string{"", "on", "yes", "garbage"} {
		_, err := k8s.ParseStableWrites(map[string]string{k8s.StableWritesContextKey: bad})
		if !errors.Is(err, k8s.ErrInvalidVolumeValue) {
			t.Fatalf("value %q: got %v, want ErrInvalidVolumeValue", bad, err)
		}
	}
}

func TestParseVolumeContextString_UnknownField(t *testing.T) {
	t.Parallel()
	_, err := k8s.ParseVolumeContextString(map[string]string{}, "nopeField")
	if err == nil {
		t.Fatal("unknown field: expected error, got nil")
	}
}

func TestEffectiveSubsystem(t *testing.T) {
	t.Parallel()

	cases := []struct {
		in   string
		want string
	}{
		{"", "auto"},
		{"auto", "auto"},
		{"md", "md"},
		{"ms", "ms"},
	}
	for _, testCase := range cases {
		volumeCR := &meshstorv1.MeshStorVolume{Spec: meshstorv1.MeshStorVolumeSpec{Subsystem: testCase.in}}
		got := k8s.EffectiveSubsystem(volumeCR)
		if got != testCase.want {
			t.Fatalf("EffectiveSubsystem(%q) = %q, want %q", testCase.in, got, testCase.want)
		}
	}
}

func TestEffectiveBitmap(t *testing.T) {
	t.Parallel()

	cases := []struct {
		in   string
		want string
	}{
		{"", "internal"},
		{"internal", "internal"},
		{"lockless", "lockless"},
	}
	for _, testCase := range cases {
		volumeCR := &meshstorv1.MeshStorVolume{Spec: meshstorv1.MeshStorVolumeSpec{Bitmap: testCase.in}}
		got := k8s.EffectiveBitmap(volumeCR)
		if got != testCase.want {
			t.Fatalf("EffectiveBitmap(%q) = %q, want %q", testCase.in, got, testCase.want)
		}
	}
}

func TestParseSectorSize(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		params  map[string]string
		want    uint16
		wantErr bool
	}{
		{"absent defaults to 512", map[string]string{}, 512, false},
		{"explicit 512", map[string]string{"sectorSize": "512"}, 512, false},
		{"explicit 4096", map[string]string{"sectorSize": "4096"}, 4096, false},
		{"unsupported value", map[string]string{"sectorSize": "1024"}, 0, true},
		{"non-numeric", map[string]string{"sectorSize": "abc"}, 0, true},
		{"empty string", map[string]string{"sectorSize": ""}, 0, true},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			got, err := k8s.ParseSectorSize(testCase.params)
			if (err != nil) != testCase.wantErr {
				t.Fatalf("err=%v wantErr=%v", err, testCase.wantErr)
			}
			if !testCase.wantErr && got != testCase.want {
				t.Fatalf("got %d want %d", got, testCase.want)
			}
		})
	}
}

func TestIsStayingPartition(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name      string
		partition meshstorv1.MeshStorVolumePartition
		expected  bool
	}{
		{"synced", meshstorv1.MeshStorVolumePartition{NodeID: "node-a", PartitionUUID: "u1", State: k8s.StateSynced}, true},
		{"created", meshstorv1.MeshStorVolumePartition{NodeID: "node-a", PartitionUUID: "u1", State: k8s.StateCreated}, true},
		{"missing", meshstorv1.MeshStorVolumePartition{NodeID: "node-a", PartitionUUID: "u1", State: k8s.StateMissing}, true},
		{"idle_spare", meshstorv1.MeshStorVolumePartition{NodeID: "node-a", PartitionUUID: "u1", State: k8s.StateIdleSpare}, true},
		{"syncing", meshstorv1.MeshStorVolumePartition{NodeID: "node-a", PartitionUUID: "u1", State: k8s.StateSyncing}, true},
		{"faulty", meshstorv1.MeshStorVolumePartition{NodeID: "node-a", PartitionUUID: "u1", State: k8s.StateFaulty}, true},
		{"want_replacement", meshstorv1.MeshStorVolumePartition{NodeID: "node-a", PartitionUUID: "u1", State: k8s.StateWantReplacement}, false},
		{"replacing", meshstorv1.MeshStorVolumePartition{NodeID: "node-a", PartitionUUID: "u1", State: k8s.StateReplacing}, false},
		{"deleting", meshstorv1.MeshStorVolumePartition{NodeID: "node-a", PartitionUUID: "u1", State: k8s.StateDeleting}, false},
		{"requested_empty_uuid", meshstorv1.MeshStorVolumePartition{NodeID: "node-a", PartitionUUID: "", State: k8s.StateRequested}, false},
		{"other_node", meshstorv1.MeshStorVolumePartition{NodeID: "node-b", PartitionUUID: "u1", State: k8s.StateSynced}, false},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			got := k8s.IsStayingPartition(testCase.partition, "node-a")
			if got != testCase.expected {
				t.Fatalf("IsStayingPartition(%+v) = %v, want %v", testCase.partition, got, testCase.expected)
			}
		})
	}
}

func TestIsPendingRequest(t *testing.T) {
	t.Parallel()

	stamped := &metav1.Time{Time: time.Now().Add(-time.Hour)}
	testCases := []struct {
		name      string
		partition meshstorv1.MeshStorVolumePartition
		expected  bool
	}{
		{"requested_empty_uuid", meshstorv1.MeshStorVolumePartition{NodeID: "node-a", State: k8s.StateRequested}, true},
		{"requested_any_age", meshstorv1.MeshStorVolumePartition{NodeID: "node-a", State: k8s.StateRequested, UpdatedAt: stamped}, true},
		{"requested_with_uuid", meshstorv1.MeshStorVolumePartition{NodeID: "node-a", PartitionUUID: "u1", State: k8s.StateRequested}, false},
		{"created", meshstorv1.MeshStorVolumePartition{NodeID: "node-a", State: k8s.StateCreated}, false},
		{"other_node", meshstorv1.MeshStorVolumePartition{NodeID: "node-b", State: k8s.StateRequested}, false},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			got := k8s.IsPendingRequest(testCase.partition, "node-a")
			if got != testCase.expected {
				t.Fatalf("IsPendingRequest(%+v) = %v, want %v", testCase.partition, got, testCase.expected)
			}
		})
	}
}

func TestIsCreditedRequest(t *testing.T) {
	t.Parallel()

	now := time.Now()
	cutoff := now.Add(-5 * time.Minute)
	minuteAgo := &metav1.Time{Time: now.Add(-time.Minute)}
	tenMinutesAgo := &metav1.Time{Time: now.Add(-10 * time.Minute)}
	testCases := []struct {
		name      string
		partition meshstorv1.MeshStorVolumePartition
		expected  bool
	}{
		{"remote_stamped_a_minute_ago", meshstorv1.MeshStorVolumePartition{NodeID: "node-b", State: k8s.StateRequested, UpdatedAt: minuteAgo}, true},
		{"remote_stamped_before_cutoff", meshstorv1.MeshStorVolumePartition{NodeID: "node-b", State: k8s.StateRequested, UpdatedAt: tenMinutesAgo}, false},
		{"remote_without_stamp", meshstorv1.MeshStorVolumePartition{NodeID: "node-b", State: k8s.StateRequested}, false},
		{"local", meshstorv1.MeshStorVolumePartition{NodeID: "node-a", State: k8s.StateRequested, UpdatedAt: minuteAgo}, false},
		{"not_requested", meshstorv1.MeshStorVolumePartition{NodeID: "node-b", State: k8s.StateCreated, UpdatedAt: minuteAgo}, false},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			got := k8s.IsCreditedRequest(testCase.partition, "node-a", cutoff)
			if got != testCase.expected {
				t.Fatalf("IsCreditedRequest(%+v) = %v, want %v", testCase.partition, got, testCase.expected)
			}
		})
	}
}

//nolint:funlen // table-driven test
func TestFullCopyNodes(t *testing.T) {
	t.Parallel()

	now := time.Now()
	minuteAgo := &metav1.Time{Time: now.Add(-time.Minute)}
	tenMinutesAgo := &metav1.Time{Time: now.Add(-10 * time.Minute)}
	// entry names a partition of nodeID in column 01 or 02; tag (4 hex digits) tells two of a node apart.
	entry := func(nodeID, column, tag, state string) meshstorv1.MeshStorVolumePartition {
		return meshstorv1.MeshStorVolumePartition{NodeID: nodeID, PartitionUUID: "777777" + column + "-" + tag + "-44a4-9b2a-07d927c803a7", State: state}
	}
	stamped := func(partition meshstorv1.MeshStorVolumePartition, updatedAt *metav1.Time) meshstorv1.MeshStorVolumePartition {
		partition.UpdatedAt = updatedAt

		return partition
	}
	request := func(nodeID string, updatedAt *metav1.Time) meshstorv1.MeshStorVolumePartition {
		return meshstorv1.MeshStorVolumePartition{NodeID: nodeID, State: k8s.StateRequested, UpdatedAt: updatedAt}
	}
	testCases := []struct {
		name        string
		stripeWidth int
		partitions  []meshstorv1.MeshStorVolumePartition
		expected    map[string]bool
	}{
		{
			name:        "every_column_synced",
			stripeWidth: 2,
			partitions:  []meshstorv1.MeshStorVolumePartition{entry("node-b", "01", "bbbb", k8s.StateSynced), entry("node-b", "02", "bbbb", k8s.StateSynced)},
			expected:    map[string]bool{"node-b": true},
		},
		{
			name:        "missing_beside_deleting",
			stripeWidth: 2,
			partitions:  []meshstorv1.MeshStorVolumePartition{entry("node-a", "01", "aaaa", k8s.StateMissing), entry("node-a", "02", "aaaa", k8s.StateDeleting)},
			expected:    map[string]bool{"node-a": false},
		},
		{
			name:        "both_missing",
			stripeWidth: 2,
			partitions:  []meshstorv1.MeshStorVolumePartition{entry("node-a", "01", "aaaa", k8s.StateMissing), entry("node-a", "02", "aaaa", k8s.StateMissing)},
			expected:    map[string]bool{"node-a": true},
		},
		{
			name:        "replaced_states_do_not_count",
			stripeWidth: 2,
			partitions: []meshstorv1.MeshStorVolumePartition{
				entry("node-b", "01", "bbbb", k8s.StateSynced), entry("node-b", "02", "bbbb", k8s.StateWantReplacement),
				entry("node-c", "01", "cccc", k8s.StateSynced), entry("node-c", "02", "cccc", k8s.StateReplacing),
			},
			expected: map[string]bool{"node-b": false, "node-c": false},
		},
		{
			name:        "doubled_column",
			stripeWidth: 2,
			partitions:  []meshstorv1.MeshStorVolumePartition{entry("node-b", "01", "bbbb", k8s.StateSynced), entry("node-b", "01", "bb11", k8s.StateCreated)},
			expected:    map[string]bool{"node-b": false},
		},
		{
			name:        "credited_request",
			stripeWidth: 2,
			partitions:  []meshstorv1.MeshStorVolumePartition{entry("node-d", "01", "dddd", k8s.StateCreated), request("node-d", minuteAgo)},
			expected:    map[string]bool{"node-d": true},
		},
		{
			name:        "expired_request",
			stripeWidth: 2,
			partitions:  []meshstorv1.MeshStorVolumePartition{entry("node-d", "01", "dddd", k8s.StateCreated), request("node-d", tenMinutesAgo)},
			expected:    map[string]bool{"node-d": false},
		},
		{
			name:        "request_alone",
			stripeWidth: 2,
			partitions:  []meshstorv1.MeshStorVolumePartition{request("node-e", minuteAgo), request("node-e", minuteAgo)},
			expected:    map[string]bool{"node-e": true},
		},
		{
			name:        "local_request_never_credited",
			stripeWidth: 2,
			partitions:  []meshstorv1.MeshStorVolumePartition{entry("node-a", "01", "aaaa", k8s.StateCreated), request("node-a", minuteAgo)},
			expected:    map[string]bool{"node-a": false},
		},
		{
			name:        "stale_creating_remote",
			stripeWidth: 2,
			partitions:  []meshstorv1.MeshStorVolumePartition{entry("node-d", "01", "dddd", k8s.StateSynced), stamped(entry("node-d", "02", "dddd", k8s.StateCreating), tenMinutesAgo)},
			expected:    map[string]bool{"node-d": false},
		},
		{
			name:        "creating",
			stripeWidth: 2,
			partitions:  []meshstorv1.MeshStorVolumePartition{entry("node-d", "01", "dddd", k8s.StateSynced), stamped(entry("node-d", "02", "dddd", k8s.StateCreating), minuteAgo)},
			expected:    map[string]bool{"node-d": true},
		},
		{
			name:        "stale_creating_local_counts",
			stripeWidth: 2,
			partitions:  []meshstorv1.MeshStorVolumePartition{entry("node-a", "01", "aaaa", k8s.StateSynced), stamped(entry("node-a", "02", "aaaa", k8s.StateCreating), tenMinutesAgo)},
			expected:    map[string]bool{"node-a": true},
		},
		{
			name:        "stripe_width_1",
			stripeWidth: 1,
			partitions:  []meshstorv1.MeshStorVolumePartition{entry("node-a", "01", "aaaa", k8s.StateMissing)},
			expected:    map[string]bool{"node-a": true},
		},
		{
			name:        "unparsable_uuid",
			stripeWidth: 2,
			partitions:  []meshstorv1.MeshStorVolumePartition{{NodeID: "node-b", PartitionUUID: "uuid-b", State: k8s.StateSynced}},
			expected:    map[string]bool{},
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			volumeCR := &meshstorv1.MeshStorVolume{}
			volumeCR.Spec.StripeWidth = testCase.stripeWidth
			volumeCR.Spec.MemberRequestedTimeout = 300
			volumeCR.Status.Partitions = testCase.partitions

			got := k8s.FullCopyNodes(volumeCR, "node-a", now)
			if !maps.Equal(got, testCase.expected) {
				t.Fatalf("FullCopyNodes() = %v, want %v", got, testCase.expected)
			}
		})
	}
}
