// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package csidriver

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	k8sscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/internal/nvmeof"
	"github.com/meshstor/meshstor-csi/internal/volume"
	"github.com/meshstor/meshstor-csi/pkg/csilog"
	"github.com/meshstor/meshstor-csi/pkg/goparted"
)

const (
	// DriverName to be registered.
	DriverName = "io.meshstor.csi.mesh"
	// MinimalVolumeSize is the smallest volume: CreateVolume rounds a smaller
	// request up to it. mkfs.xfs refuses a device below 300 MiB, and the md
	// array that it formats is smaller than the volume: md takes 1 MiB or
	// more of every column for its own metadata. 512 MiB is a round size
	// with room for that. NodeGetInfo uses it too: it logs only the drives
	// with room for the smallest volume.
	MinimalVolumeSize = 512 * 1024 * 1024 // 512 MiB
	// roleNode is the role of the driver that runs on every node.
	roleNode = "node"

	// startReprobeTimeout bounds the reprobe of the selected drives and the
	// measurement of the nodes at node start, well inside the time the
	// liveness probe gives a start.
	startReprobeTimeout = 30 * time.Second
)

type Driver struct {
	csi.UnimplementedIdentityServer

	controller controllerServer
	node       nodeServer

	grpcServer *grpc.Server
	endpoint   string
	k8sClient  *k8s.Client
	nodeID     string
	role       string
	taskQueue  chan func()
	stopCh     chan struct{}
	workerDone chan struct{}

	// authenticationSecret names the Secret holding the NVMe-oF DH-HMAC-CHAP
	// keys: the controller creates it when absent, nodes read it.
	authenticationSecret types.NamespacedName
}

// NewDriver creates a new driver.
func NewDriver(endpoint string, nodeID string, role string, authenticationSecret types.NamespacedName) *Driver {
	klog.InfoS(
		"Driver version info",
		"driverName", DriverName,
		"driverVersion", driverVersion,
		"gitCommit", gitCommit,
		"buildDate", buildDate,
	)

	driver := &Driver{
		endpoint:             endpoint,
		nodeID:               nodeID,
		role:                 role,
		taskQueue:            make(chan func(), probeQueueSize),
		stopCh:               make(chan struct{}),
		workerDone:           make(chan struct{}),
		authenticationSecret: authenticationSecret,
		grpcServer:           grpc.NewServer(grpc.UnaryInterceptor(addCacheAndLogging)),
	}

	go driver.runWorker()

	return driver
}

// NewDriverForTest constructs a Driver with a pre-built k8s client and no
// gRPC listener — exclusively for unit tests of controller/node servers.
func NewDriverForTest(k8sClient *k8s.Client) *Driver {
	authenticationSecret := types.NamespacedName{Namespace: "test-namespace", Name: "test-nvmeof-auth"}
	driver := &Driver{
		k8sClient:            k8sClient,
		authenticationSecret: authenticationSecret,
	}
	driver.node = nodeServer{k8sClient: k8sClient, nodeID: "test-node", authenticationSecret: authenticationSecret}
	driver.controller = controllerServer{
		k8sClient: k8sClient,
	}

	return driver
}

// Controller exposes the internal controllerServer for unit tests.
//
//nolint:revive // unexported return is intentional for tests
func (d *Driver) Controller() *controllerServer {
	return &d.controller
}

func (d *Driver) Run() error {
	// Fail fast if the node is missing the NVMe-oF kernel modules: crashing
	// here (before binding the socket or registering with kubelet) keeps a
	// misconfigured node from advertising a driver it cannot actually serve.
	if d.role == roleNode {
		moduleErr := nvmeof.EnsureRequiredModulesLoaded()
		if moduleErr != nil {
			return moduleErr
		}
	}

	err := d.initKubeClient()
	if err != nil {
		return err
	}

	// Before the socket is bound, so the retry of a create that a kill cut
	// finds the partition that create left in the table.
	if d.role == roleNode {
		ctx, cancel := context.WithTimeout(devicecache.NewContext(context.Background()), startReprobeTimeout)
		reprobeSelectedDevices(ctx, d.k8sClient, d.nodeID)

		// The first NodeStageVolume may place a partition, and it stays there.
		nodes, listErr := nodeinfo.ListNodes(ctx, d.k8sClient, d.nodeID)
		if listErr != nil {
			csilog.LogWarningS(ctx, "network latency not measured at start: failed to get nodes info", "error", listErr)
		}
		nodeinfo.WaitForNetworkLatency(ctx, nodes)
		cancel()
	}

	d.node = nodeServer{
		k8sClient:            d.k8sClient,
		nodeID:               d.nodeID,
		authenticationSecret: d.authenticationSecret,
	}
	d.controller = controllerServer{
		k8sClient: d.k8sClient,
	}

	scheme, addr, err := parseEndpoint(d.endpoint)
	if err != nil {
		return err
	}

	listener, err := (&net.ListenConfig{}).Listen(context.Background(), scheme, addr)
	if err != nil {
		return err
	}

	// Sidecar containers run as root with all capabilities dropped (no
	// CAP_DAC_OVERRIDE). The plugin runs as uid 65532, so the default
	// socket mode 0755 leaves only the owner able to connect. Widen to
	// 0666 so sidecars can reach us through DAC alone.
	if scheme == "unix" {
		err = os.Chmod(addr, 0o666) //nolint:gosec,mnd
		if err != nil {
			return fmt.Errorf("chmod unix socket %q: %w", addr, err)
		}
	}

	csi.RegisterIdentityServer(d.grpcServer, d)
	csi.RegisterControllerServer(d.grpcServer, &d.controller)
	csi.RegisterNodeServer(d.grpcServer, &d.node)
	klog.InfoS("Listening for connection", "role", d.role, "address", listener.Addr().String())

	err = d.grpcServer.Serve(listener)
	if errors.Is(err, grpc.ErrServerStopped) {
		return nil
	}

	return err
}

// zeroingStopTimeout bounds how long Stop waits for zeroing workers to stop:
// enough for a flip in progress to finish its GPT write.
const zeroingStopTimeout = 10 * time.Second

func (d *Driver) Stop() {
	if d.grpcServer != nil {
		d.grpcServer.GracefulStop()
	}
	if d.stopCh == nil {
		return
	}
	close(d.stopCh)
	<-d.workerDone
	// gRPC and the reconciler are drained, so no new zeroing worker can start.
	volume.StopZeroing(zeroingStopTimeout)
}

func ValidateVolumeCapability(volumeCapability *csi.VolumeCapability) error {
	if volumeCapability == nil {
		return status.Error(codes.InvalidArgument, "Volume capability is not provided")
	}

	if volumeCapability.GetAccessMode() == nil {
		return status.Error(codes.InvalidArgument, "Volume access mode is not provided")
	}

	supported := map[csi.VolumeCapability_AccessMode_Mode]struct{}{
		csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER:      {},
		csi.VolumeCapability_AccessMode_SINGLE_NODE_READER_ONLY: {},
	}
	requested := volumeCapability.GetAccessMode().GetMode()
	if _, ok := supported[requested]; !ok {
		return status.Error(codes.InvalidArgument, "Volume access mode not supported")
	}

	block := volumeCapability.GetBlock()
	mount := volumeCapability.GetMount()

	if mount == nil && block == nil {
		return status.Error(codes.InvalidArgument, "Must specify either mount or block volume capability")
	}

	if mount != nil && block != nil {
		return status.Error(codes.InvalidArgument, "Both mount and block volume capabilities are not supported")
	}

	if block != nil {
		return status.Error(codes.InvalidArgument, "Block volume capability is not supported")
	}

	fsType := mount.GetFsType()
	if len(fsType) > 0 && fsType != volume.FilesystemTypeXFS {
		return status.Error(codes.InvalidArgument, "Only xfs filesystem is supported")
	}

	return nil
}

func (d *Driver) runWorker() {
	defer close(d.workerDone)
	for {
		select {
		case <-d.stopCh:
			return
		case task := <-d.taskQueue:
			task()
		}
	}
}

func parseEndpoint(endpoint string) (string, string, error) { //nolint:revive // named results is overkill here
	uri, err := url.Parse(endpoint)
	if err != nil {
		return "", "", fmt.Errorf("could not parse endpoint: %w", err)
	}

	addr := path.Join(uri.Host, filepath.FromSlash(uri.Path))

	scheme := strings.ToLower(uri.Scheme)
	switch scheme {
	case "tcp":
	case "unix":
		addr = path.Join("/", addr)

		err := os.Remove(addr)
		if err != nil && !os.IsNotExist(err) {
			return "", "", fmt.Errorf("could not remove unix domain socket %q: %w", addr, err)
		}
	default:
		return "", "", fmt.Errorf("%w: %s", ErrUnsupportedProtocol, scheme)
	}

	return scheme, addr, nil
}

func addCacheAndLogging(ctx context.Context, request any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	methodName := csilog.MethodNameFromUnaryInfo(info)
	volumeID := csilog.VolumeIDFromRequest(request)
	if volumeID == "" {
		volumeID = csilog.VolumeIDFromIncomingMetadata(ctx)
	}
	ctx = csilog.ContextWithVolumeID(ctx, methodName, volumeID)
	ctx = devicecache.NewContext(ctx)

	// Probe is silenced here: it only enqueues ReconcileNode, whose own start/finish logs carry the meaningful duration,
	// or the controller's Secret ensure, which logs a creation or a failure itself.
	if methodName == "Probe" {
		return handler(ctx, request)
	}

	startTime := time.Now()
	csilog.LogInfoS(ctx, methodName+": call started")

	response, err := handler(ctx, request)

	duration := time.Since(startTime)
	statusCode := status.Code(err).String()
	csilog.LogInfoS(ctx, methodName+": call finished", "status", statusCode, "duration", fmt.Sprintf("%.3fs", duration.Seconds()))

	return response, err
}

func (d *Driver) initKubeClient() error {
	if d.k8sClient != nil {
		return nil
	}

	clusterConfig, err := rest.InClusterConfig()
	if err != nil {
		kubeconfig := os.Getenv("KUBECONFIG")
		clusterConfig, err = clientcmd.BuildConfigFromFlags("", kubeconfig)
		if err != nil {
			return fmt.Errorf("failed to build kubeconfig: %w", err)
		}
	}

	scheme := runtime.NewScheme()
	err = k8sscheme.AddToScheme(scheme)
	if err != nil {
		return fmt.Errorf("failed to add k8s scheme: %w", err)
	}
	err = meshstorv1.AddToScheme(scheme)
	if err != nil {
		return fmt.Errorf("failed to add meshstor scheme: %w", err)
	}

	rawClient, err := client.New(clusterConfig, client.Options{Scheme: scheme})
	if err != nil {
		return fmt.Errorf("failed to create k8s client: %w", err)
	}
	d.k8sClient = k8s.NewClient(rawClient)

	return nil
}

// reprobeSelectedDevices makes the kernel read the partition table of every
// selected drive again. A driver killed between a table write and its reprobe
// leaves an entry the kernel does not list, and a retry that does not see it
// creates a second partition for the same column. A failure only warns.
//
// A drive that was reprobed also gets a partition table with room for every
// partition number. Before the first create is the time for it: no volume
// waits for the drive yet.
func reprobeSelectedDevices(ctx context.Context, k8sClient *k8s.Client, nodeID string) {
	nodes, err := nodeinfo.ListNodes(ctx, k8sClient, nodeID)
	if err != nil {
		csilog.LogWarningS(ctx, "selected drives not reprobed at start: failed to get nodes info", "error", err)

		return
	}
	// No size asked: the unlisted entry may have taken its drive's last free space.
	devices, err := nodes[nodeID].GetSelectedDevices(ctx, 0)
	if err != nil {
		csilog.LogWarningS(ctx, "selected drives not reprobed at start: failed to get selected devices", "error", err)

		return
	}
	for _, device := range devices {
		err = goparted.ProbeDevice(ctx, device.Spec.Device)
		if err != nil {
			csilog.LogWarningS(ctx, "drive not reprobed at start", "device", device.Spec.Device, "error", err)

			continue
		}
		enlarged, err := goparted.EnlargePartitionTable(ctx, device.Spec.Device)
		if err != nil {
			csilog.LogWarningS(ctx, "partition table not made longer, so the drive takes no more partitions than before", "device", device.Spec.Device, "error", err)
		}
		if enlarged {
			csilog.LogInfoS(ctx, "partition table made longer, so the drive takes up to 255 partitions", "device", device.Spec.Device)
		}
	}
	err = goparted.UdevSettle(ctx)
	if err != nil {
		csilog.LogWarningS(ctx, "udev did not settle after the reprobe at start", "error", err)
	}
}
