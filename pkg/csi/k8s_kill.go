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

	k8s "github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/pkg/csilog"
)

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
	podUID, err := k8s.GetPodUIDFromTargetPath(targetPath)
	if err != nil {
		return podUID, err
	}
	pod, err := getPodByUID(ctx, k8sClient, podUID, nodeID)
	if err != nil {
		return podUID, err
	}

	if !k8s.IsPodManaged(pod) {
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

func isPodManagedByVolumeID(ctx context.Context, k8sClient client.Client, volumeID string, nodeID string) (bool, error) {
	pod, err := getPodByVolumeID(ctx, k8sClient, volumeID, nodeID)
	if err != nil {
		return false, err
	}

	return k8s.IsPodManaged(pod), nil
}

//nolint:revive,unparam // it is not implemented yet
func execKillContainer(ctx context.Context, k8sClient client.Client, pod *corev1.Pod, containerName string) error {
	for _, command := range killStrategies {
		commandCopy := slices.Clone(command)
		for index := range commandCopy {
			commandCopy[index] = strings.Replace(commandCopy[index], "GRACE_PERIOD_SECONDS", strconv.FormatInt(k8s.GetGracePeriodSeconds(pod), 10), 1)
		}
		// TODO: implement kill here
	}

	return nil
}

func execKillPod(ctx context.Context, k8sClient client.Client, pod *corev1.Pod) error {
	containers := k8s.RunningContainers(pod)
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
