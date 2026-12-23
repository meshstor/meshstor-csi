// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package nodeinfo

import (
	"context"
	"errors"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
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

	// NetworkLatency is the measured round trip to a remote node; 0 means not
	// known yet, a negative value that most connects to the node fail.
	NetworkLatency time.Duration

	// RebuildSpeedLimit is the average speed md may sync each array of the node
	// at, in bits per second; 0 leaves md's own limit. Set for the local node
	// only.
	RebuildSpeedLimit uint64
	// RebuildSyncDepth is the md sync_io_depth of each array of the node; 0
	// leaves md's own depth. Set for the local node only.
	RebuildSyncDepth uint
}

// MaxRelocationReservePercent caps the reserve at 100%. A CLI flag above the
// cap is clamped — the gate is a soft policy knob, not a reason to refuse to
// start.
const MaxRelocationReservePercent uint8 = 100

//nolint:gochecknoglobals // package-level default is set once at startup from cmd/main.go
var defaultRelocationReservePercent uint8

// SetDefaultRelocationReservePercent stores the cluster-wide default reserve
// percent used by ListNodes/GetLocalNode when a node has no
// meshstor.io/relocation-reserve-percent annotation. Values above the cap are
// clamped. Call once at startup after CLI flags are parsed.
func SetDefaultRelocationReservePercent(p uint8) {
	if p > MaxRelocationReservePercent {
		p = MaxRelocationReservePercent
	}
	defaultRelocationReservePercent = p
}

// resolveRelocationReservePercent returns the effective reserve percent for a
// node. If the meshstor.io/relocation-reserve-percent annotation is present and
// parses to an integer in [0, 100], it wins; otherwise the cluster default is
// used. Garbage or out-of-range values log a warning so operators can spot
// the typo without the gate silently misbehaving.
func resolveRelocationReservePercent(ctx context.Context, annotations map[string]string, clusterDefault uint8, nodeName string) uint8 {
	raw, ok := annotations[k8s.RelocationReservePercentAnnotationKey]
	if !ok || raw == "" {
		return clusterDefault
	}

	parsed, err := strconv.Atoi(raw)
	if err != nil {
		csilog.LogWarningS(ctx, "unparseable relocation-reserve-percent annotation, using cluster default",
			"nodeID", nodeName,
			"annotationKey", k8s.RelocationReservePercentAnnotationKey,
			"annotationValue", raw,
			"clusterDefault", clusterDefault,
		)

		return clusterDefault
	}

	if parsed < 0 || parsed > int(MaxRelocationReservePercent) {
		csilog.LogWarningS(ctx, "out-of-range relocation-reserve-percent annotation, using cluster default",
			"nodeID", nodeName,
			"annotationKey", k8s.RelocationReservePercentAnnotationKey,
			"annotationValue", parsed,
			"clusterDefault", clusterDefault,
		)

		return clusterDefault
	}

	return uint8(parsed)
}

// minRebuildSpeedLimit is the smallest non-zero limit, in bits per second: md
// counts sync speed in KiB per second.
const minRebuildSpeedLimit = 8 * 1024

var errRebuildSpeedLimitOutOfRange = errors.New("must be 0, or at least 8Ki (md counts in KiB per second) and less than 8Ei")

//nolint:gochecknoglobals // package-level default is set once at startup from cmd/main.go
var defaultRebuildSpeedLimit uint64

//nolint:gochecknoglobals // package-level setting is set once at startup from cmd/main.go
var rebuildSyncDepth uint

// SetDefaultRebuildSpeedLimit stores the cluster-wide default rebuild speed
// limit, in bits per second, that ListNodes/GetLocalNode give the local node
// when it has no meshstor.io/rebuild-speed-limit annotation. 0 leaves md's own
// limit. Call once at startup after CLI flags are parsed.
func SetDefaultRebuildSpeedLimit(bitsPerSecond uint64) {
	defaultRebuildSpeedLimit = bitsPerSecond
}

// SetRebuildSyncDepth stores the md sync_io_depth that ListNodes/GetLocalNode
// give the local node. 0 leaves md's own depth. Call once at startup after CLI
// flags are parsed.
func SetRebuildSyncDepth(depth uint) {
	rebuildSyncDepth = depth
}

// ParseRebuildSpeedLimit reads a rebuild speed limit, a quantity in bits per
// second (3Gi, 400M), the unit of the kubernetes.io/ingress-bandwidth pod
// annotation. 0 means "leave md's own limit". Three kinds of limit are
// refused: a negative one; a non-zero one under 1 KiB/s, which md could only
// round to nothing (this is what stops 400m, 0.4 bits per second and one key
// away from 400M); and one past int64, which does not read back as what was
// typed.
func ParseRebuildSpeedLimit(raw string) (uint64, error) {
	quantity, err := resource.ParseQuantity(raw)
	if err != nil {
		return 0, err
	}

	if quantity.Sign() == 0 {
		return 0, nil
	}

	// Past int64, a quantity in plain digits or with a decimal suffix keeps its
	// value but reads back wrapped or as 0. One with a binary suffix is capped
	// by the parser at exactly the largest int64, so that value in that format
	// stands for anything from there up.
	comparison := quantity.CmpInt64(math.MaxInt64)
	if comparison > 0 || (comparison == 0 && quantity.Format == resource.BinarySI) {
		return 0, errRebuildSpeedLimitOutOfRange
	}

	bitsPerSecond := quantity.Value()
	if quantity.Sign() < 0 || bitsPerSecond < minRebuildSpeedLimit {
		return 0, errRebuildSpeedLimitOutOfRange
	}

	return uint64(bitsPerSecond), nil //nolint:gosec // at least minRebuildSpeedLimit, so not negative
}

// resolveRebuildSpeedLimit returns the effective rebuild speed limit of a
// node, in bits per second. A meshstor.io/rebuild-speed-limit annotation that
// ParseRebuildSpeedLimit accepts wins; otherwise the cluster default is used.
// A refused value logs a warning so operators can spot the typo without the
// node silently syncing at another speed.
func resolveRebuildSpeedLimit(ctx context.Context, annotations map[string]string, clusterDefault uint64, nodeName string) uint64 {
	raw, ok := annotations[k8s.RebuildSpeedLimitAnnotationKey]
	if !ok || raw == "" {
		return clusterDefault
	}

	bitsPerSecond, err := ParseRebuildSpeedLimit(raw)
	if err != nil {
		csilog.LogWarningS(ctx, "invalid rebuild-speed-limit annotation (want 0, or a quantity in bits per second of at least 8Ki and less than 8Ei), using cluster default",
			"nodeID", nodeName,
			"annotationKey", k8s.RebuildSpeedLimitAnnotationKey,
			"annotationValue", raw,
			"clusterDefault", clusterDefault,
		)

		return clusterDefault
	}

	return bitsPerSecond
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
			ctx, node.GetAnnotations(), defaultRelocationReservePercent, node.GetName())

		if node.GetName() == localNodeID {
			// Local node: PreSelectedDevices carries the selection tokens (incl.
			// the "any" wildcard) so GetSelectedDevices can re-probe local disks.
			nodeInfo.PreSelectedDevices = labelSelectedDevices(node)
			// Each node needs only its own rebuild settings, and resolving the
			// annotation for the local node alone keeps one node's typo out of
			// every other node's log.
			nodeInfo.RebuildSpeedLimit = resolveRebuildSpeedLimit(ctx, node.GetAnnotations(), defaultRebuildSpeedLimit, node.GetName())
			nodeInfo.RebuildSyncDepth = rebuildSyncDepth
		} else {
			// Remote node: the published CR set IS the node's selected drives
			// (UpdateDeviceStats prunes CRs to exactly those), matching CheckCapacity.
			nodeInfo.PreSelectedDevices = devicesByNode[node.GetName()]
			nodeInfo.NetworkLatency = GetNetworkLatency(node.GetName())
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
		ctx, node.GetAnnotations(), defaultRelocationReservePercent, node.GetName())
	nodeInfo.RebuildSpeedLimit = resolveRebuildSpeedLimit(ctx, node.GetAnnotations(), defaultRebuildSpeedLimit, node.GetName())
	nodeInfo.RebuildSyncDepth = rebuildSyncDepth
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
