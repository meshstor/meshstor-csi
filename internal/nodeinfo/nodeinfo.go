// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package nodeinfo

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/network"
	"github.com/meshstor/meshstor-csi/pkg/csilog"
)

type NodeInfo struct {
	NodeID                   string
	RDMAAddresses            string
	TCPAddresses             string
	IsRDMAReachable          bool
	IsTCPReachable           bool
	IsLocal                  bool
	Unschedulable            bool
	Ready                    bool
	RelocationReservePercent uint8
	PreSelectedDevices       []meshstorv1.MeshStorNodeDevice
}

// MaxRelocationReservePercent caps the reserve at 100%. Values above the cap
// (label or CLI flag) are clamped — the gate is a soft policy knob, not a
// reason to refuse to start.
const MaxRelocationReservePercent uint8 = 100

//nolint:gochecknoglobals // package-level default is set once at startup from cmd/main.go
var defaultRelocationReservePercent uint8

// SetDefaultRelocationReservePercent stores the cluster-wide default reserve
// percent used by ListNodes/GetLocalNode when a node has no
// meshstor.io/relocation-reserve-percent label. Values above the cap are
// clamped. Call once at startup after CLI flags are parsed.
func SetDefaultRelocationReservePercent(p uint8) {
	if p > MaxRelocationReservePercent {
		p = MaxRelocationReservePercent
	}
	defaultRelocationReservePercent = p
}

// resolveRelocationReservePercent returns the effective reserve percent for a
// node. If the meshstor.io/relocation-reserve-percent label is present and
// parses to an integer in [0, 100], it wins; otherwise the cluster default is
// used. Garbage or out-of-range values log a warning so operators can spot
// the typo without the gate silently misbehaving.
func resolveRelocationReservePercent(ctx context.Context, labels map[string]string, clusterDefault uint8, nodeName string) uint8 {
	raw, ok := labels[k8s.RelocationReservePercentLabelKey]
	if !ok || raw == "" {
		return clusterDefault
	}

	parsed, err := strconv.Atoi(raw)
	if err != nil {
		csilog.LogWarningS(ctx, "unparseable relocation-reserve-percent label, using cluster default",
			"nodeID", nodeName,
			"labelKey", k8s.RelocationReservePercentLabelKey,
			"labelValue", raw,
			"clusterDefault", clusterDefault,
		)

		return clusterDefault
	}

	if parsed < 0 || parsed > int(MaxRelocationReservePercent) {
		csilog.LogWarningS(ctx, "out-of-range relocation-reserve-percent label, using cluster default",
			"nodeID", nodeName,
			"labelKey", k8s.RelocationReservePercentLabelKey,
			"labelValue", parsed,
			"clusterDefault", clusterDefault,
		)

		return clusterDefault
	}

	return uint8(parsed)
}

// DriverAliveThreshold bounds how recent an MSND.Status.UpdatedAt must
// be for us to consider the node's CSI driver alive. 6 ticks (= 60s)
// tolerates brief kubelet hiccups without flapping, and is still far
// under MemberMissingTimeout (15 min).
const DriverAliveThreshold = 6 * k8s.TickInterval

// driverAlive reports whether at least one device status was updated
// within DriverAliveThreshold. An empty or all-nil slice is treated
// as "no heartbeat yet" and returns false.
func driverAlive(devices []meshstorv1.MeshStorNodeDevice, now time.Time) bool {
	for _, d := range devices {
		if d.Status.UpdatedAt == nil {
			continue
		}
		if now.Sub(d.Status.UpdatedAt.Time) < DriverAliveThreshold {
			return true
		}
	}

	return false
}

// CanHostNewPartitions: this node is a legal placement target for new
// partitions. Used by ScoreNodes and NodeStageVolume. Capacity and the
// relocation reserve are checked separately by the scorer's CountPlaceableDrives.
func (n NodeInfo) CanHostNewPartitions() bool {
	return n.Ready && !n.Unschedulable && (n.IsTCPReachable || n.IsRDMAReachable)
}

// CanCleanupDeletions: we can trust this node's reconciler to drain its
// StateDeleting queue. Ready already encodes k8s-Ready AND driver heartbeat
// freshness, so the check is a single-field read.
func (n NodeInfo) CanCleanupDeletions() bool {
	return n.Ready
}

// PreferredDrainSource: drain MD members from this node first. Fires
// for cordoned nodes (intentional drain) and for unhealthy ones
// (driver dead or NotReady).
func (n NodeInfo) PreferredDrainSource() bool {
	return n.Unschedulable || !n.Ready
}

// ShouldLogImportErrors: emit import-failure log entries only when the
// owner is known healthy; otherwise noise floods the logs during
// legitimate node outages.
func (n NodeInfo) ShouldLogImportErrors() bool {
	return n.Ready
}

// labelSelectedDevices builds a node's PreSelectedDevices from its
// selected-block-devices label, used for the LOCAL node only: GetSelectedDevices
// re-probes the live disks from these tokens (mapping each entry's Device — or
// "any" — back through getSelectedBlockDevices), so the entries just need to
// carry the label tokens, not real CR data. The "any" wildcard becomes a
// placeholder whose Device is "any", which expands to all NVMe drives.
func labelSelectedDevices(node corev1.Node) []meshstorv1.MeshStorNodeDevice {
	tokens := k8s.ParseSelectedBlockDevicesLabelValue(node.GetLabels())
	devices := make([]meshstorv1.MeshStorNodeDevice, 0, len(tokens))
	for _, token := range tokens {
		devices = append(devices, meshstorv1.MeshStorNodeDevice{
			ObjectMeta: metav1.ObjectMeta{Name: node.GetName() + "-" + token},
			Spec:       meshstorv1.MeshStorNodeDeviceSpec{Device: token, Node: node.GetName()},
		})
	}

	return devices
}

// groupDevicesByNode groups node-device CRs by Spec.Node so remote placement
// reads the same CR set CheckCapacity enumerates (just grouped, not counted).
// Each group is sorted by Spec.Device purely for deterministic ordering — the
// input is keyed by Node+"-"+Device (see ListNodeDevices), so device names
// within a node are unique and the non-stable sort never sees ties.
func groupDevicesByNode(nodeDevices map[string]meshstorv1.MeshStorNodeDevice) map[string][]meshstorv1.MeshStorNodeDevice {
	byNode := make(map[string][]meshstorv1.MeshStorNodeDevice)
	for _, nodeDevice := range nodeDevices {
		byNode[nodeDevice.Spec.Node] = append(byNode[nodeDevice.Spec.Node], nodeDevice)
	}
	for nodeName := range byNode {
		slices.SortFunc(byNode[nodeName], func(a, b meshstorv1.MeshStorNodeDevice) int {
			return strings.Compare(a.Spec.Device, b.Spec.Device)
		})
	}

	return byNode
}

//nolint:funlen // it is just long, not complex
func ListNodes(ctx context.Context, k8sClient *k8s.Client, localNodeID string) (map[string]NodeInfo, error) {
	resultNodes := make(map[string]NodeInfo)
	nodes, err := k8sClient.ListNodes(ctx)
	if err != nil {
		return nil, err
	}

	// get local node network addresses for future calculations
	localNodeTCPAddresses := ""
	localNodeRDMAAddresses := ""
	for _, node := range nodes {
		if node.GetName() == localNodeID {
			localNodeTCPAddresses, localNodeRDMAAddresses, err = getLocalNodeNetworkAddress(ctx, node)
			if err != nil {
				return nil, err
			}

			break
		}
	}

	nodeDevices, err := k8sClient.ListNodeDevices(ctx)
	if err != nil {
		return nil, err
	}

	// Group node-device CRs by node — the same source CheckCapacity enumerates.
	// Used for REMOTE nodes so placement (ScoreNodes) sees a node's full drive
	// set and agrees with the create-time preflight (no usedAlias="any" collapse).
	devicesByNode := groupDevicesByNode(nodeDevices)

	now := time.Now()

	for _, node := range nodes {
		nodeInfo := NodeInfo{NodeID: node.GetName()}
		nodeInfo.Unschedulable = node.Spec.Unschedulable
		nodeInfo.RelocationReservePercent = resolveRelocationReservePercent(
			ctx, node.GetLabels(), defaultRelocationReservePercent, node.GetName())

		if node.GetName() == localNodeID {
			// Local node: PreSelectedDevices carries the selection tokens (incl.
			// the "any" wildcard) so GetSelectedDevices can re-probe local disks.
			nodeInfo.PreSelectedDevices = labelSelectedDevices(node)
		} else {
			// Remote node: the published CR set IS the node's selected drives
			// (UpdateDeviceStats prunes CRs to exactly those), matching CheckCapacity.
			nodeInfo.PreSelectedDevices = devicesByNode[node.GetName()]
		}

		// Ready = k8s Ready condition AND driver heartbeat fresh.
		// Local node's driver is trivially alive (we are it), handled below.
		// For a remote node this also means zero published device CRs (empty
		// PreSelectedDevices) => driverAlive false => not ready, which is correct:
		// no heartbeat yet, so it is not a placement target.
		nodeInfo.Ready = k8s.IsNodeReady(node) && driverAlive(nodeInfo.PreSelectedDevices, now)

		// add network addresses
		nodeInfo.TCPAddresses, nodeInfo.RDMAAddresses = k8s.GetNodeNetworkAddress(ctx, node)
		if node.GetName() == localNodeID {
			nodeInfo.TCPAddresses = localNodeTCPAddresses
			nodeInfo.RDMAAddresses = localNodeRDMAAddresses
			nodeInfo.IsTCPReachable = nodeInfo.TCPAddresses != ""
			nodeInfo.IsRDMAReachable = nodeInfo.RDMAAddresses != ""
			nodeInfo.IsLocal = true
			// Local: the driver that populated PreSelectedDevices.Status is us.
			// Ignore driverAlive and trust k8s Ready alone.
			nodeInfo.Ready = k8s.IsNodeReady(node)
			resultNodes[node.GetName()] = nodeInfo

			continue
		}
		_, remoteTCPAddress, sameTCPSubnet := network.AddressesInSameSubnet(localNodeTCPAddresses, nodeInfo.TCPAddresses)
		if sameTCPSubnet {
			nodeInfo.IsTCPReachable = true
			nodeInfo.TCPAddresses = remoteTCPAddress
		}
		_, remoteRDMAAddress, sameRDMASubnet := network.AddressesInSameSubnet(localNodeRDMAAddresses, nodeInfo.RDMAAddresses)
		if sameRDMASubnet {
			nodeInfo.IsRDMAReachable = true
			nodeInfo.RDMAAddresses = remoteRDMAAddress
		}

		resultNodes[node.GetName()] = nodeInfo
	}

	return resultNodes, nil
}

func GetLocalNode(ctx context.Context, k8sClient *k8s.Client, localNodeID string) (NodeInfo, error) {
	node, err := k8sClient.GetNode(ctx, localNodeID)
	if err != nil {
		return NodeInfo{}, err
	}

	nodeInfo := NodeInfo{NodeID: node.GetName(), IsLocal: true}
	nodeInfo.Unschedulable = node.Spec.Unschedulable
	nodeInfo.RelocationReservePercent = resolveRelocationReservePercent(
		ctx, node.GetLabels(), defaultRelocationReservePercent, node.GetName())
	// Local: the driver that would populate MSND.Status is this process.
	// Ignore driverAlive and trust k8s Ready alone.
	nodeInfo.Ready = k8s.IsNodeReady(node)
	nodeInfo.PreSelectedDevices = labelSelectedDevices(node)

	nodeInfo.TCPAddresses, nodeInfo.RDMAAddresses, err = getLocalNodeNetworkAddress(ctx, node)
	if err != nil {
		return NodeInfo{}, err
	}
	nodeInfo.IsTCPReachable = nodeInfo.TCPAddresses != ""
	nodeInfo.IsRDMAReachable = nodeInfo.RDMAAddresses != ""

	return nodeInfo, nil
}

func getLocalNodeNetworkAddress(ctx context.Context, node corev1.Node) (string, string, error) {
	localNodeTCPAddresses, localNodeRDMAAddresses := k8s.GetNodeNetworkAddress(ctx, node)
	localNodeTCPAddresses, err := network.GetInterfaceAddressesWithMask(ctx, localNodeTCPAddresses)
	if err != nil {
		return localNodeTCPAddresses, localNodeRDMAAddresses, err
	}
	localNodeRDMAAddresses, err = network.GetInterfaceAddressesWithMask(ctx, localNodeRDMAAddresses)
	if err != nil {
		return localNodeTCPAddresses, localNodeRDMAAddresses, err
	}

	return localNodeTCPAddresses, localNodeRDMAAddresses, nil
}

func (n NodeInfo) GetNetworkLatency() float64 {
	// TODO: implement network latency measurement
	return 0.0
}
