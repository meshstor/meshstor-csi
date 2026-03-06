// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package k8s

// +kubebuilder:rbac:groups="",resources=persistentvolumeclaims,verbs=get
// +kubebuilder:rbac:groups="",resources=pods/eviction,verbs=create
// +kubebuilder:rbac:groups="",resources=pods,verbs=list

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/meshstor/meshstor-csi/pkg/csilog"
)

//nolint:gochecknoglobals // it is a global variable for convenience
var killStrategies = [][]string{
	{"sh", "-c", `
		for p in /proc/[0-9]*; do
			pid=${p##*/};
			[ "$pid" = "1" ] && continue;
			kill -TERM "$pid" 2>/dev/null;
		done;
		sleep 2;
		for p in /proc/[0-9]*; do
			pid=${p##*/};
			[ "$pid" = "1" ] && continue;
			kill -KILL "$pid" 2>/dev/null;
		done;
		kill -TERM 1 2>/dev/null;
		sleep GRACE_PERIOD_SECONDS;
		kill -KILL 1 2>/dev/null;
	`},
	{"sh", "-c", "killall -TERM -v -- 2>/dev/null; sleep GRACE_PERIOD_SECONDS; killall -KILL -v -- 2>/dev/null"},
	{"sh", "-c", "pkill -TERM '.*' 2>/dev/null; sleep GRACE_PERIOD_SECONDS; pkill -KILL '.*' 2>/dev/null"},
	{"sh", "-c", "kill -KILL 1"},
	{"/bin/kill", "-9", "1"},
}

// Pods defines operations on Kubernetes Pod objects.
type Pods interface {
	EvictPod(ctx context.Context, pod *corev1.Pod) error
	GetPodByUID(ctx context.Context, podUID string, nodeID string) (*corev1.Pod, error)
	GetPodByVolumeID(ctx context.Context, volumeID string, nodeID string) (*corev1.Pod, error)
	GetPVC(ctx context.Context, namespace string, name string) (*corev1.PersistentVolumeClaim, error)
	EvictPodByTargetPath(ctx context.Context, targetPath string, nodeID string) (string, error)
	IsPodManagedByVolumeID(ctx context.Context, volumeID string, nodeID string) (bool, error)
}

// EvictPod creates an eviction for the given pod.
// +kubebuilder:rbac:groups="",resources=pods/eviction,verbs=create
func (c *Client) EvictPod(ctx context.Context, pod *corev1.Pod) error {
	eviction := &policyv1.Eviction{
		ObjectMeta: metav1.ObjectMeta{
			Name:      pod.Name,
			Namespace: pod.Namespace,
		},
		DeleteOptions: &metav1.DeleteOptions{
			GracePeriodSeconds: &[]int64{GetGracePeriodSeconds(pod)}[0],
		},
	}

	return c.inner.SubResource("eviction").Create(ctx, pod, eviction)
}

// GetPodByUID returns the pod with the given UID running on the specified node.
// +kubebuilder:rbac:groups="",resources=pods,verbs=list
func (c *Client) GetPodByUID(ctx context.Context, podUID string, nodeID string) (*corev1.Pod, error) {
	podList := &corev1.PodList{}
	err := c.inner.List(ctx, podList, client.MatchingFields{"spec.nodeName": nodeID})
	if err != nil {
		return nil, err
	}

	for i := range podList.Items {
		if string(podList.Items[i].UID) == podUID {
			return &podList.Items[i], nil
		}
	}

	return nil, fmt.Errorf("%w: %s %s", ErrPodNotFoundOnNode, podUID, nodeID)
}

// GetPodByVolumeID returns the pod on the given node that mounts the specified volume.
// +kubebuilder:rbac:groups="",resources=pods,verbs=list
func (c *Client) GetPodByVolumeID(ctx context.Context, volumeID string, nodeID string) (*corev1.Pod, error) {
	podList := &corev1.PodList{}
	err := c.inner.List(ctx, podList, client.MatchingFields{"spec.nodeName": nodeID})
	if err != nil {
		return nil, err
	}

	for index := range podList.Items {
		for _, vol := range podList.Items[index].Spec.Volumes {
			if vol.PersistentVolumeClaim != nil && vol.PersistentVolumeClaim.ClaimName != "" {
				pvc, err := c.GetPVC(ctx, podList.Items[index].Namespace, vol.PersistentVolumeClaim.ClaimName)
				if err != nil {
					return nil, err
				}
				if pvc.Spec.VolumeName == volumeID {
					return &podList.Items[index], nil
				}
			}
		}
	}

	return nil, fmt.Errorf("%w: %s %s", ErrPodNotFoundOnNode, volumeID, nodeID)
}

// GetPVC retrieves a PersistentVolumeClaim by namespace and name.
// +kubebuilder:rbac:groups="",resources=persistentvolumeclaims,verbs=get
func (c *Client) GetPVC(ctx context.Context, namespace string, name string) (*corev1.PersistentVolumeClaim, error) {
	pvc := &corev1.PersistentVolumeClaim{}
	err := c.inner.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, pvc)
	if err != nil {
		return nil, err
	}

	return pvc, nil
}

func (c *Client) EvictPodByTargetPath(ctx context.Context, targetPath string, nodeID string) (string, error) {
	podUID, err := GetPodUIDFromTargetPath(targetPath)
	if err != nil {
		return podUID, err
	}
	pod, err := c.GetPodByUID(ctx, podUID, nodeID)
	if err != nil {
		return podUID, err
	}

	if !IsPodManaged(pod) {
		// we are in trouble here, pod is not managed by a controller, so we need to kill it directly
		// kill functionality is not implemented yet
		csilog.LogErrorS(
			ctx, nil,
			"the pod has no managing controller; the driver cannot evict it. you need to "+
				"delete the pod, make sure that pvc is not mounted and recreate the pod manually",
			"pod",
			pod.Namespace+"/"+pod.Name,
		)
		err = c.execKillPod(ctx, pod)

		return pod.Namespace + "/" + pod.Name, err
	}

	err = c.EvictPod(ctx, pod)
	if err != nil {
		return pod.Namespace + "/" + pod.Name, err
	}
	csilog.LogInfoS(ctx, "evicted pod", "pod", pod.Namespace+"/"+pod.Name)

	return pod.Namespace + "/" + pod.Name, nil
}

func (c *Client) IsPodManagedByVolumeID(ctx context.Context, volumeID string, nodeID string) (bool, error) {
	pod, err := c.GetPodByVolumeID(ctx, volumeID, nodeID)
	if err != nil {
		return false, err
	}

	return IsPodManaged(pod), nil
}

//nolint:revive,unparam // it is not implemented yet
func (c *Client) execKillContainer(ctx context.Context, pod *corev1.Pod, containerName string) error {
	for _, command := range killStrategies {
		commandCopy := slices.Clone(command)
		for index := range commandCopy {
			commandCopy[index] = strings.Replace(commandCopy[index], "GRACE_PERIOD_SECONDS", strconv.FormatInt(GetGracePeriodSeconds(pod), 10), 1)
		}
		// TODO: implement kill here
	}

	return nil
}

func (c *Client) execKillPod(ctx context.Context, pod *corev1.Pod) error {
	containers := RunningContainers(pod)
	if len(containers) == 0 {
		return nil
	}

	var errs []string
	for _, containerName := range containers {
		err := c.execKillContainer(ctx, pod, containerName)
		if err != nil {
			errs = append(errs, fmt.Sprintf("container %q: %v", containerName, err))
		}
	}

	if len(errs) > 0 {
		return fmt.Errorf("%w: %s", ErrFailedToKillProcessesInContainer, strings.Join(errs, "; "))
	}

	return nil
}
