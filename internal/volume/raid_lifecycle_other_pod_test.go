// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume_test

import (
	"context"
	"errors"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/internal/volume"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

const (
	otherPodTestCallerUID = "0f6b0d7c-62aa-4b62-9d62-000000000003"
	otherPodTestWriterUID = "0f6b0d7c-62aa-4b62-9d62-000000000001"
	otherPodTestReaderUID = "0f6b0d7c-62aa-4b62-9d62-000000000002"
	otherPodTestVolumeDir = "/volumes/kubernetes.io~csi/" + detachedTestVolumeID + "/mount"
)

var errOtherPodTestAPI = errors.New("the API server does not answer")

func otherPodTestPod(name string, phase corev1.PodPhase) *corev1.Pod {
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: name}, Status: corev1.PodStatus{Phase: phase}}
}

func otherPodTestTerminatingPod(name string) *corev1.Pod {
	pod := otherPodTestPod(name, corev1.PodRunning)
	now := metav1.Now()
	pod.DeletionTimestamp = &now

	return pod
}

func otherPodTestMDDevice(name string, volumeID string, memberState string) blkid.DeviceInfo {
	device := detachedTestRaid1(memberState, memberState)
	device.Name = name
	device.DeviceType = blkid.TypeMD1
	device.MDUUID = volumeid.GetMDDeviceUUID(volumeID)

	return device
}

// The repair in NodePublishVolume unmounts the paths of all pods on the
// volume's md array, and kubelet does not publish them again. A pod that stays
// on the node therefore stops it; one that starts no container any more does
// not, and neither does the pod that is published.
//
//nolint:funlen,paralleltest // a table of cases; gomonkey patches process-global symbols
func TestCheckNoOtherPodStays(t *testing.T) {
	callerPath := "/var/lib/kubelet/pods/" + otherPodTestCallerUID + otherPodTestVolumeDir
	writerPath := "/var/lib/kubelet/pods/" + otherPodTestWriterUID + otherPodTestVolumeDir
	readerPath := "/var/lib/kubelet/pods/" + otherPodTestReaderUID + otherPodTestVolumeDir
	brokenMDDevice := otherPodTestMDDevice("md101", detachedTestVolumeID, mdraid.MemberStateFaulty)
	runningWriter := map[string]*corev1.Pod{otherPodTestWriterUID: otherPodTestPod("writer", corev1.PodRunning)}
	cases := map[string]struct {
		mdDevices []blkid.DeviceInfo
		podPaths  map[string][]string
		pods      map[string]*corev1.Pod
		apiErr    error
		wantErr   error
		wantPod   string
		wantAsked []string
	}{
		"no md array": {},
		"no pod path": {mdDevices: []blkid.DeviceInfo{brokenMDDevice}},
		"only the published pod": {
			mdDevices: []blkid.DeviceInfo{brokenMDDevice}, podPaths: map[string][]string{"md101": {callerPath}},
		},
		"another pod runs": {
			mdDevices: []blkid.DeviceInfo{brokenMDDevice}, podPaths: map[string][]string{"md101": {callerPath, writerPath}}, pods: runningWriter,
			wantErr: volume.ErrMDDeviceServesPod, wantPod: "apps/writer", wantAsked: []string{otherPodTestWriterUID},
		},
		"another pod runs on an md array that works": {
			mdDevices: []blkid.DeviceInfo{otherPodTestMDDevice("md101", detachedTestVolumeID, mdraid.MemberStateInSync)},
			podPaths:  map[string][]string{"md101": {writerPath}}, pods: runningWriter,
			wantErr: volume.ErrMDDeviceServesPod, wantPod: "apps/writer", wantAsked: []string{otherPodTestWriterUID},
		},
		"another pod runs on the volume's second md array": {
			mdDevices: []blkid.DeviceInfo{brokenMDDevice, otherPodTestMDDevice("md102", detachedTestVolumeID, mdraid.MemberStateFaulty)},
			podPaths:  map[string][]string{"md102": {writerPath}}, pods: runningWriter,
			wantErr: volume.ErrMDDeviceServesPod, wantPod: "apps/writer", wantAsked: []string{otherPodTestWriterUID},
		},
		"another pod has a subPath mount only": {
			mdDevices: []blkid.DeviceInfo{brokenMDDevice},
			podPaths:  map[string][]string{"md101": {"/var/lib/kubelet/pods/" + otherPodTestWriterUID + "/volume-subpaths/" + detachedTestVolumeID + "/app/0"}},
			pods:      runningWriter,
			wantErr:   volume.ErrMDDeviceServesPod, wantPod: "apps/writer", wantAsked: []string{otherPodTestWriterUID},
		},
		"another pod is terminating": {
			mdDevices: []blkid.DeviceInfo{brokenMDDevice}, podPaths: map[string][]string{"md101": {writerPath}},
			pods:      map[string]*corev1.Pod{otherPodTestWriterUID: otherPodTestTerminatingPod("writer")},
			wantAsked: []string{otherPodTestWriterUID},
		},
		"another pod has finished": {
			mdDevices: []blkid.DeviceInfo{brokenMDDevice}, podPaths: map[string][]string{"md101": {writerPath}},
			pods:      map[string]*corev1.Pod{otherPodTestWriterUID: otherPodTestPod("writer", corev1.PodSucceeded)},
			wantAsked: []string{otherPodTestWriterUID},
		},
		"another pod is gone": {
			mdDevices: []blkid.DeviceInfo{brokenMDDevice}, podPaths: map[string][]string{"md101": {writerPath}},
			wantAsked: []string{otherPodTestWriterUID},
		},
		"one pod is terminating, the next runs": {
			mdDevices: []blkid.DeviceInfo{brokenMDDevice}, podPaths: map[string][]string{"md101": {writerPath, readerPath}},
			pods: map[string]*corev1.Pod{
				otherPodTestWriterUID: otherPodTestTerminatingPod("writer"), otherPodTestReaderUID: otherPodTestPod("reader", corev1.PodRunning),
			},
			wantErr: volume.ErrMDDeviceServesPod, wantPod: "apps/reader", wantAsked: []string{otherPodTestWriterUID, otherPodTestReaderUID},
		},
		"Kubernetes does not answer": {
			mdDevices: []blkid.DeviceInfo{brokenMDDevice}, podPaths: map[string][]string{"md101": {writerPath}}, apiErr: errOtherPodTestAPI,
			wantErr: errOtherPodTestAPI, wantAsked: []string{otherPodTestWriterUID},
		},
		"a pod runs on another volume": {
			mdDevices: []blkid.DeviceInfo{otherPodTestMDDevice("md101", "pvc-63636363-6363-4363-8363-636363636363", mdraid.MemberStateFaulty)},
			podPaths:  map[string][]string{"md101": {writerPath}}, pods: runningWriter,
		},
	}
	for name, testCase := range cases {
		t.Run(name, func(t *testing.T) {
			patches := gomonkey.NewPatches()
			t.Cleanup(patches.Reset)
			patches.ApplyFunc(devicecache.GetDevices, func(_ context.Context) ([]blkid.DeviceInfo, error) { return testCase.mdDevices, nil })
			patches.ApplyFunc(volume.PodMountPaths, func(mdDeviceName string) ([]string, error) { return testCase.podPaths[mdDeviceName], nil })
			var asked []string
			patches.ApplyMethodFunc(&k8s.Client{}, "GetPodByUID", func(_ context.Context, podUID string, nodeID string) (*corev1.Pod, error) {
				assert.Equal(t, detachedTestNodeID, nodeID)
				asked = append(asked, podUID)
				if testCase.apiErr != nil {
					return nil, testCase.apiErr
				}
				pod, found := testCase.pods[podUID]
				if !found {
					return nil, k8s.ErrPodNotFoundOnNode
				}

				return pod, nil
			})

			err := volume.CheckNoOtherPodStays(context.Background(), &k8s.Client{}, detachedTestNodeID, detachedTestVolumeID, callerPath)

			require.ErrorIs(t, err, testCase.wantErr)
			if testCase.wantPod != "" {
				require.ErrorContains(t, err, testCase.wantPod)
			}
			assert.Equal(t, testCase.wantAsked, asked)
		})
	}
}
