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

package main

import (
	"errors"
	"flag"
	"fmt"
	"os"

	"github.com/meshstor/meshstor-csi/pkg/csi"
	"k8s.io/klog"
)

//nolint:revive,cyclop // it is still readable
func main() {
	endpoint := flag.String("endpoint", "unix://tmp/csi.sock", "CSI Endpoint")
	version := flag.Bool("version", false, "Print the version and exit.")
	nodeID := flag.String("nodeid", "", "Node ID")
	role := flag.String("role", "", "Role: controller or node")

	flag.Parse()

	if *role == "" {
		fileInfo, err := os.Stat("/sys/kernel/config/nvmet")
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			klog.Fatalf("Failed to stat /sys/kernel/config/nvmet: %v", err)
		}
		if err == nil && fileInfo.IsDir() {
			*role = "node"
		} else {
			*role = "controller"
		}
	} else if *role != "controller" && *role != "node" {
		klog.Fatalf("Invalid role: %s. Must be controller or node.", *role)
	}

	if *nodeID == "" {
		klog.Fatalln("nodeID must be provided")
	}

	if *version {
		info, err := csi.GetVersionJSON()
		if err != nil {
			klog.Fatalln(err)
		}

		fmt.Println(info) //nolint:forbidigo,revive // it is ok to print version info to stdout
		os.Exit(0)
	}

	err := csi.NewDriver(*endpoint, *nodeID, *role).Run()
	if err != nil {
		klog.Fatalln(err)
	}
}
