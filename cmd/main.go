// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"k8s.io/klog/v2"

	"github.com/meshstor/meshstor-csi/internal/csidriver"
)

func main() {
	endpoint := flag.String("endpoint", "unix://tmp/csi.sock", "CSI Endpoint")
	version := flag.Bool("version", false, "Print the version and exit.")
	nodeID := flag.String("nodeid", "", "Node ID")
	role := flag.String("role", "", "Role: controller or node")

	flag.Parse()

	if *role == "" {
		fileInfo, err := os.Stat("/sys/kernel/config/nvmet")
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			klog.Fatalf("failed to stat /sys/kernel/config/nvmet: %v", err)
		}
		if err == nil && fileInfo.IsDir() {
			*role = "node"
		} else {
			*role = "controller"
		}
	} else if *role != "controller" && *role != "node" {
		klog.Fatalf("invalid role: %s (must be 'controller' or 'node')", *role)
	}

	if *nodeID == "" {
		klog.Fatalln("nodeID must be provided")
	}

	if *version {
		info, err := csidriver.GetVersionJSON()
		if err != nil {
			klog.Fatalln(err)
		}

		fmt.Println(info) //nolint:forbidigo,revive // it is ok to print version info to stdout
		os.Exit(0)
	}

	driver := csidriver.NewDriver(*endpoint, *nodeID, *role)

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan)

	go handleSignals(sigChan, driver)

	err := driver.Run()
	if err != nil {
		klog.Fatalln(err)
	}
}

func isIgnoredSignal(sig os.Signal) bool {
	switch sig {
	case syscall.SIGCHLD, syscall.SIGURG, syscall.SIGPIPE:
		return true
	default:
		return false
	}
}

func handleSignals(sigChan <-chan os.Signal, driver *csidriver.Driver) {
	for sig := range sigChan {
		if isIgnoredSignal(sig) {
			continue
		}

		klog.InfoS("Received signal", "signal", sig)

		if !isTerminationSignal(sig) {
			continue
		}

		klog.InfoS("Initiating graceful shutdown, waiting for in-flight gRPC calls to complete", "signal", sig)
		driver.Stop()

		return
	}
}

func isTerminationSignal(sig os.Signal) bool {
	switch sig {
	case syscall.SIGINT, syscall.SIGTERM, syscall.SIGQUIT:
		return true
	default:
		return false
	}
}
