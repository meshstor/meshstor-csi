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
	"k8s.io/klog"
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

	srv      *grpc.Server
	endpoint string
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

	return &Driver{
		endpoint:         endpoint,
		controllerServer: newControllerServer(),
		nodeServer:       newNodeServer(nodeID),
	}
}

func (d *Driver) Run() error {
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
