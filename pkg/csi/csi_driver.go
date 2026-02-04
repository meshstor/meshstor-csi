/*
Copyright 2025 Mykola Marzhan.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package csi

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

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/apimachinery/pkg/runtime"
	k8sscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
)

const (
	// DriverName to be registered.
	DriverName        = "io.meshstor.csi.mesh"
	MinimalVolumeSize = 512 * 1024 * 1024 // 512 MiB

	numberOfCopiesContextKey   = "numberOfCopies"
	numberOfCopiesDefaultValue = 2
	numberOfCopiesMinimumValue = 1
	drivesPerCopyContextKey    = "drivesPerCopy"
	drivesPerCopyDefaultValue  = 1
	drivesPerCopyMinimumValue  = 1
	writeBehindContextKey      = "writeBehind"
	writeBehindDefaultValue    = 0
	writeBehindMinimumValue    = 0
)

var ErrUnsupportedProtocol = errors.New("unsupported protocol")

type Driver struct {
	csi.UnimplementedIdentityServer

	controllerServer
	nodeServer

	grpcServer *grpc.Server
	endpoint   string
	k8sClient  client.Client
	role       string
}

// NewDriver creates a new driver.
func NewDriver(endpoint string, nodeID string, role string) *Driver {
	klog.InfoS(
		"Driver version info",
		"driverName", DriverName,
		"driverVersion", driverVersion,
		"gitCommit", gitCommit,
		"buildDate", buildDate,
	)

	driver := &Driver{endpoint: endpoint, role: role}
	driver.controllerServer = newControllerServer(driver)
	driver.nodeServer = newNodeServer(nodeID, driver)

	return driver
}

func (d *Driver) Run() error {
	err := d.initKubeClient()
	if err != nil {
		return err
	}

	scheme, addr, err := parseEndpoint(d.endpoint)
	if err != nil {
		return err
	}

	listener, err := (&net.ListenConfig{}).Listen(context.Background(), scheme, addr)
	if err != nil {
		return err
	}

	d.grpcServer = grpc.NewServer(
		grpc.UnaryInterceptor(logUnaryServerCall),
	)
	csi.RegisterIdentityServer(d.grpcServer, d)
	csi.RegisterControllerServer(d.grpcServer, d)
	csi.RegisterNodeServer(d.grpcServer, d)
	klog.InfoS("Listening for connection", "role", d.role, "address", listener.Addr().String())

	return d.grpcServer.Serve(listener)
}

func (d *Driver) Stop() {
	if d.grpcServer != nil {
		d.grpcServer.GracefulStop()
	}
}

func (d *Driver) ValidateVolumeCapability(volumeCapability *csi.VolumeCapability) error {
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
	if len(fsType) > 0 && fsType != "xfs" {
		return status.Error(codes.InvalidArgument, "Only xfs filesystem is supported")
	}

	return nil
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

	d.k8sClient, err = client.New(clusterConfig, client.Options{Scheme: scheme})
	if err != nil {
		return fmt.Errorf("failed to create k8s client: %w", err)
	}

	return nil
}
