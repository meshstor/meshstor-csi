// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package k8s

// +kubebuilder:rbac:groups="",resources=events,verbs=create
// +kubebuilder:rbac:groups="",resources=persistentvolumes,verbs=get

import (
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/meshstor/meshstor-csi/pkg/csilog"
)

// eventComponent names the driver as the source of the events it posts.
const eventComponent = "meshstor-csi"

// eventTimeout bounds the posting of one event, so a slow API server holds
// a caller without a deadline of its own by at most this much.
const eventTimeout = 10 * time.Second

const podEvictedEventReason = "PodEvicted"

const podNotEvictedEventReason = "PodNotEvicted"

// RecordVolumeClaimEvent posts an event of eventType (corev1.EventTypeNormal
// or corev1.EventTypeWarning) on the PersistentVolumeClaim bound to the
// volume, where kubectl describe pvc shows it. The claim is found through the
// PersistentVolume named volumeID: the CO names the volume after its PV.
// nodeID is reported as the event's host.
//
// An event is best effort, so there is nothing for the caller to handle: the
// post takes eventTimeout at most, and a failure, such as a statically
// provisioned volume whose PV is not named after it, is logged as a warning.
// +kubebuilder:rbac:groups="",resources=persistentvolumes,verbs=get
// +kubebuilder:rbac:groups="",resources=events,verbs=create
func (c *Client) RecordVolumeClaimEvent(ctx context.Context, volumeID string, nodeID string, eventType string, reason string, message string) {
	logFields := []any{"volume", volumeID, "node", nodeID, "type", eventType, "reason", reason, "message", message}
	eventCtx, cancel := context.WithTimeout(ctx, eventTimeout)
	defer cancel()

	persistentVolume := &corev1.PersistentVolume{}
	err := c.inner.Get(eventCtx, client.ObjectKey{Name: volumeID}, persistentVolume)
	if err != nil {
		csilog.LogWarningS(ctx, "failed to post an event on the volume's PVC: cannot read its persistent volume", append(logFields, "error", err)...)

		return
	}
	claimRef := persistentVolume.Spec.ClaimRef
	if claimRef == nil {
		csilog.LogWarningS(ctx, "failed to post an event on the volume's PVC: its persistent volume is not bound to a claim", logFields...)

		return
	}

	involved := corev1.ObjectReference{
		APIVersion: "v1",
		Kind:       "PersistentVolumeClaim",
		Namespace:  claimRef.Namespace,
		Name:       claimRef.Name,
		UID:        claimRef.UID,
	}
	err = c.inner.Create(eventCtx, newEvent(involved, nodeID, eventType, reason, message))
	if err != nil {
		csilog.LogWarningS(ctx, "failed to post an event on the volume's PVC", append(logFields, "error", err)...)
	}
}

// recordPodNotEvictedEvents warns, on the pod and on the volume's PVC, that a
// human must delete the pod: the driver has to stop the md array under it and
// does not evict a pod without a controller.
//
// The pod's event has a fixed name, so while it exists the API server refuses
// another one, and the reconcile pass, which asks every time, posts the two
// events once. They are posted again after the API server has expired them.
// +kubebuilder:rbac:groups="",resources=events,verbs=create
func (c *Client) recordPodNotEvictedEvents(ctx context.Context, pod *corev1.Pod, volumeID string, nodeID string) {
	eventCtx, cancel := context.WithTimeout(ctx, eventTimeout)
	defer cancel()

	podName := pod.Namespace + "/" + pod.Name
	message := fmt.Sprintf("the volume no longer works in pod %s on node %s; delete the pod by hand and create it again", podName, nodeID)
	involved := corev1.ObjectReference{APIVersion: "v1", Kind: "Pod", Namespace: pod.Namespace, Name: pod.Name, UID: pod.UID}
	event := newEvent(involved, nodeID, corev1.EventTypeWarning, podNotEvictedEventReason, message)
	event.Name = string(pod.UID) + "." + volumeID

	err := c.inner.Create(eventCtx, event)
	if apierrors.IsAlreadyExists(err) {
		return
	}
	if err != nil {
		csilog.LogWarningS(ctx, "failed to post an event on the pod", "pod", podName, "volume", volumeID, "reason", podNotEvictedEventReason, "error", err)

		return
	}
	c.RecordVolumeClaimEvent(ctx, volumeID, nodeID, corev1.EventTypeWarning, podNotEvictedEventReason, message)
}

// newEvent returns an event on involved, reported by the driver on node nodeID.
func newEvent(involved corev1.ObjectReference, nodeID string, eventType string, reason string, message string) *corev1.Event {
	now := metav1.Now()

	return &corev1.Event{
		ObjectMeta:          metav1.ObjectMeta{GenerateName: involved.Name + ".", Namespace: involved.Namespace},
		InvolvedObject:      involved,
		Reason:              reason,
		Message:             message,
		Type:                eventType,
		Source:              corev1.EventSource{Component: eventComponent, Host: nodeID},
		FirstTimestamp:      now,
		LastTimestamp:       now,
		Count:               1,
		ReportingController: eventComponent,
		ReportingInstance:   nodeID,
	}
}
