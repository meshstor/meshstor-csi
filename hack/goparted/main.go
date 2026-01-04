package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"

	"github.com/google/uuid"

	"github.com/meshstor/meshstor-csi/pkg/goparted"
)

func main() {
	if len(os.Args) != 4 { //nolint:mnd // 4 is the number of arguments for the command line
		_, _ = fmt.Fprintf(os.Stderr, "Usage: %s <device> <partition name> <partition size>\n", filepath.Base(os.Args[0]))
		os.Exit(2) //nolint:mnd // 2 is the standard error code for command line arguments error
	}

	device := os.Args[1]
	partitionName := os.Args[2]
	partitionSizeBytes, err := strconv.ParseUint(os.Args[3], 10, 64)
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "Failed to parse partition size: %s\n", err)
		os.Exit(1)
	}
	partitionUUID := uuid.New().String()

	err = goparted.CreatePartition(device, partitionName, partitionUUID, partitionSizeBytes)
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "Failed to create partition: %s\n", err)
		os.Exit(1)
	}
}
