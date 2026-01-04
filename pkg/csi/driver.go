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
	"k8s.io/klog"
	"sigs.k8s.io/controller-runtime/pkg/client"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
)

const (
	// DriverName to be registered.
	DriverName = "io.meshstor.csi.mesh-tcp"
)

var ErrUnsupportedProtocol = errors.New("unsupported protocol")

type Driver struct {
	csi.UnimplementedIdentityServer

	controllerServer
	nodeServer

	srv       *grpc.Server
	endpoint  string
	k8sClient client.Client
}

// NewDriver creates a new driver.
func NewDriver(endpoint string, nodeID string) *Driver {
	klog.Infof(
		"Driver: %v version %v commit %v date %v",
		DriverName,
		driverVersion,
		gitCommit,
		buildDate,
	)

	driver := &Driver{endpoint: endpoint}
	driver.controllerServer = newControllerServer(driver)
	driver.nodeServer = newNodeServer(nodeID, driver)

	return driver
}

func (d *Driver) Run() error {
	err := d.initKubeClient()
	if err != nil {
		return err
	}

	scheme, addr, err := ParseEndpoint(d.endpoint)
	if err != nil {
		return err
	}

	listener, err := (&net.ListenConfig{}).Listen(context.Background(), scheme, addr)
	if err != nil {
		return err
	}

	logGRPC := func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		klog.Infof("GRPC call: %s", info.FullMethod)

		resp, err := handler(ctx, req)
		if err != nil {
			klog.Errorf("GRPC error: %v", err)
		}

		return resp, err
	}
	opts := []grpc.ServerOption{
		grpc.UnaryInterceptor(logGRPC),
	}
	d.srv = grpc.NewServer(opts...)
	csi.RegisterIdentityServer(d.srv, d)
	csi.RegisterControllerServer(d.srv, d)
	csi.RegisterNodeServer(d.srv, d)
	klog.Infof("Listening for connection on address: %#v", listener.Addr())

	return d.srv.Serve(listener)
}

func (d *Driver) Stop() {
	if d.srv != nil {
		d.srv.GracefulStop()
	}
}

//nolint:revive,cyclop // it is just long, not complex
func (d *Driver) ValidateVolumeCapability(volCap *csi.VolumeCapability) error {
	if volCap == nil {
		return status.Error(codes.InvalidArgument, "Volume capability is not provided")
	}

	if volCap.GetAccessMode() == nil {
		return status.Error(codes.InvalidArgument, "Volume access mode is not provided")
	}

	supported := map[csi.VolumeCapability_AccessMode_Mode]struct{}{
		csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER:      {},
		csi.VolumeCapability_AccessMode_SINGLE_NODE_READER_ONLY: {},
	}
	requested := volCap.GetAccessMode().GetMode()
	if _, ok := supported[requested]; !ok {
		return status.Error(codes.InvalidArgument, "Volume access mode not supported")
	}

	blk := volCap.GetBlock()
	mnt := volCap.GetMount()

	if mnt == nil && blk == nil {
		return status.Error(codes.InvalidArgument, "Must specify either mount or block volume capability")
	}

	if mnt != nil && blk != nil {
		return status.Error(codes.InvalidArgument, "Both mount and block volume capabilities are not supported")
	}

	if blk != nil {
		return status.Error(codes.InvalidArgument, "Block volume capability is not supported")
	}

	fsType := mnt.GetFsType()
	if len(fsType) > 0 && fsType != "xfs" && fsType != "ext4" {
		return status.Error(codes.InvalidArgument, "Only xfs and ext4 filesystems are supported")
	}

	return nil
}

func ParseEndpoint(endpoint string) (string, string, error) {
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

	cfg, err := rest.InClusterConfig()
	if err != nil {
		kubeconfig := os.Getenv("KUBECONFIG")
		cfg, err = clientcmd.BuildConfigFromFlags("", kubeconfig)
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

	d.k8sClient, err = client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		return fmt.Errorf("failed to create k8s client: %w", err)
	}

	return nil
}
