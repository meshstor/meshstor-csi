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
	"csi-driver-meshstor/pkg/csi"
	"flag"
	"fmt"
	"os"

	"k8s.io/klog"
)

func main() {
	endpoint := flag.String("endpoint", "unix://tmp/csi.sock", "CSI Endpoint")
	version := flag.Bool("version", false, "Print the version and exit.")
	nodeID := flag.String("nodeid", "", "Node ID")

	flag.Parse()

	if *nodeID == "" {
		klog.Fatalln("nodeID must be provided")
	}

	if *version {
		info, err := csi.GetVersionJSON()
		if err != nil {
			klog.Fatalln(err)
		}
		//nolint:forbidigo,revive // it is ok to print version info to stdout
		fmt.Println(info)
		os.Exit(0)
	}

	drv := csi.NewDriver(*endpoint, *nodeID)
	if err := drv.Run(); err != nil {
		klog.Fatalln(err)
	}
}
