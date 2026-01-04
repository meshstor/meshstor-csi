package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/meshstor/meshstor-csi/pkg/blkidprobe"
)

//nolint:revive // it is readable
func main() {
	if len(os.Args) == 2 && os.Args[1] == "all" {
		devices, err := blkidprobe.ProcessAllDevices()
		if err != nil {
			_, _ = fmt.Fprintln(os.Stderr, err.Error())

			os.Exit(1)
		}

		for _, dev := range devices {
			fmt.Printf( //nolint:forbidigo // it is not debug
				"Name: %s, ParentName: %s, Type: %s, Transport: %s, UUID: %s, PartUUID: %s\n",
				dev.Name, dev.ParentName, dev.DevType, dev.DevTransport, dev.UUID, dev.PartUUID,
			)
		}

		return
	}

	if len(os.Args) != 3 { //nolint:mnd // command line arguments
		_, _ = fmt.Fprintf(os.Stderr, "usage: %s <device> <tag> OR %s all\n", filepath.Base(os.Args[0]), filepath.Base(os.Args[0]))
		os.Exit(2) //nolint:mnd // 2 is the standard error code for command line arguments error
	}

	device := os.Args[1]
	tag := strings.ToUpper(os.Args[2])

	value, err := blkidprobe.LookupValue(device, tag)
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err.Error())
		os.Exit(1)
	}

	_, _ = fmt.Fprintln(os.Stdout, value)
}
