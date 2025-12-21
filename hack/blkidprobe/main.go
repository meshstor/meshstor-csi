package main

import (
	"fmt"
	"meshstor-csi/pkg/blkidprobe"
	"os"
	"path/filepath"
	"strings"
)

func main() {
	if len(os.Args) != 3 { //nolint:mnd // command line arguments
		_, _ = fmt.Fprintf(os.Stderr, "usage: %s <device> <tag>\n", filepath.Base(os.Args[0]))
		os.Exit(2) //nolint:mnd,wsl_v5 // 2 is the standard error code for command line arguments error
	}

	device := os.Args[1]
	tag := strings.ToUpper(os.Args[2])

	value, err := blkidprobe.LookupValue(device, tag)
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err.Error())
		os.Exit(1) //nolint:wsl_v5 // it is readable
	}

	_, _ = fmt.Fprintln(os.Stdout, value)
}
