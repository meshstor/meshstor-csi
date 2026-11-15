// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package k8s

// +kubebuilder:rbac:groups="",resources=events,verbs=create
// +kubebuilder:rbac:groups="",resources=persistentvolumes,verbs=get

import (
	"context"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/meshstor/meshstor-csi/pkg/csilog"
)

// eventComponent names the driver as the source of the events it posts.
const eventComponent = "meshstor-csi"

// eventTimeout bounds the posting of one event, so a slow API server holds
// a caller without a deadline of its own by at most this much.
const eventTimeout = 10 * time.Second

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

	now := metav1.Now()
	event := &corev1.Event{
		ObjectMeta: metav1.ObjectMeta{GenerateName: claimRef.Name + ".", Namespace: claimRef.Namespace},
		InvolvedObject: corev1.ObjectReference{
			APIVersion: "v1",
			Kind:       "PersistentVolumeClaim",
			Namespace:  claimRef.Namespace,
			Name:       claimRef.Name,
			UID:        claimRef.UID,
		},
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

	err = c.inner.Create(eventCtx, event)
	if err != nil {
		csilog.LogWarningS(ctx, "failed to post an event on the volume's PVC", append(logFields, "error", err)...)
	}
}
