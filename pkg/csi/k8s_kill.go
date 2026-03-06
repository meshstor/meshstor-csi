// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package csi

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/meshstor/meshstor-csi/pkg/csilog"
)

const DefaultGracePeriodSeconds = int64(10)

var ErrFailedToKillProcessesInContainer = errors.New("failed to kill processes in container")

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

func evictPodByTargetPath(ctx context.Context, k8sClient client.Client, targetPath string, nodeID string) (string, error) {
	podUID, err := getPodUIDFromTargetPath(targetPath)
	if err != nil {
		return podUID, err
	}
	pod, err := getPodByUID(ctx, k8sClient, podUID, nodeID)
	if err != nil {
		return podUID, err
	}

	if !isPodManaged(pod) {
		// we are in trouble here, pod is not managed by a controller, so we need to kill it directly
		// kill functionality is not implemented yet
		csilog.LogErrorS(
			ctx, nil,
			"the pod has no managing controller; the driver cannot evict it. you need to "+
				"delete the pod, make sure that pvc is not mounted and recreate the pod manually",
			"pod",
			pod.Namespace+"/"+pod.Name,
		)
		err = execKillPod(ctx, k8sClient, pod)

		return pod.Namespace + "/" + pod.Name, err
	}

	err = evictPod(ctx, k8sClient, pod)
	if err != nil {
		return pod.Namespace + "/" + pod.Name, err
	}
	csilog.LogInfoS(ctx, "evicted pod", "pod", pod.Namespace+"/"+pod.Name)

	return pod.Namespace + "/" + pod.Name, nil
}

func getGracePeriodSeconds(pod *corev1.Pod) int64 {
	if pod.Spec.TerminationGracePeriodSeconds != nil {
		return *pod.Spec.TerminationGracePeriodSeconds
	}

	return DefaultGracePeriodSeconds
}

func getPodUIDFromTargetPath(targetPath string) (string, error) {
	elements := strings.Split(targetPath, "/")
	for i, element := range elements {
		if element == "pods" {
			if i+1 < len(elements) && elements[i+1] != "" {
				return elements[i+1], nil
			}
		}
	}

	return targetPath, fmt.Errorf("%w: %s", ErrFailedToExtractPodUUID, targetPath)
}

// isPodManaged checks if the pod is part of statefulset, daemonset, deployment, etc.
func isPodManaged(pod *corev1.Pod) bool {
	for _, owner := range pod.OwnerReferences {
		if owner.Kind == "StatefulSet" || owner.Kind == "DaemonSet" || owner.Kind == "ReplicaSet" {
			return true
		}
	}

	return false
}

func isPodManagedByVolumeID(ctx context.Context, k8sClient client.Client, volumeID string, nodeID string) (bool, error) {
	pod, err := getPodByVolumeID(ctx, k8sClient, volumeID, nodeID)
	if err != nil {
		return false, err
	}

	return isPodManaged(pod), nil
}

func runningContainers(pod *corev1.Pod) []string {
	runningContainerNames := make([]string, 0)

	allContainerStatuses := make([]corev1.ContainerStatus, 0,
		len(pod.Status.InitContainerStatuses)+len(pod.Status.ContainerStatuses)+len(pod.Status.EphemeralContainerStatuses))
	allContainerStatuses = append(allContainerStatuses, pod.Status.InitContainerStatuses...)
	allContainerStatuses = append(allContainerStatuses, pod.Status.ContainerStatuses...)
	allContainerStatuses = append(allContainerStatuses, pod.Status.EphemeralContainerStatuses...)

	for _, containerStatus := range allContainerStatuses {
		if containerStatus.State.Running != nil {
			runningContainerNames = append(runningContainerNames, containerStatus.Name)
		}
	}

	return runningContainerNames
}

//nolint:revive,unparam // it is not implemented yet
func execKillContainer(ctx context.Context, k8sClient client.Client, pod *corev1.Pod, containerName string) error {
	for _, command := range killStrategies {
		commandCopy := slices.Clone(command)
		for index := range commandCopy {
			commandCopy[index] = strings.Replace(commandCopy[index], "GRACE_PERIOD_SECONDS", strconv.FormatInt(getGracePeriodSeconds(pod), 10), 1)
		}
		// TODO: implement kill here
	}

	return nil
}

func execKillPod(ctx context.Context, k8sClient client.Client, pod *corev1.Pod) error {
	containers := runningContainers(pod)
	if len(containers) == 0 {
		return nil
	}

	var errs []string
	for _, containerName := range containers {
		err := execKillContainer(ctx, k8sClient, pod, containerName)
		if err != nil {
			errs = append(errs, fmt.Sprintf("container %q: %v", containerName, err))
		}
	}

	if len(errs) > 0 {
		return fmt.Errorf("%w: %s", ErrFailedToKillProcessesInContainer, strings.Join(errs, "; "))
	}

	return nil
}
