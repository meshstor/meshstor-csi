// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"flag"
	"fmt"
	"os"

	"k8s.io/apimachinery/pkg/runtime"
	k8sscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

const (
	exitOK          = 0
	exitPartialFail = 1
	exitUsage       = 2
)

// runOptions bundles command-line flags into a single value passed
// through the call graph; keeps individual signatures small and
// avoids golangci-lint's flag-parameter complaint.
type runOptions struct {
	apply bool
	force bool
}

type plannedRetire struct {
	drive     string
	partition blkid.DeviceInfo
}

func main() {
	apply := flag.Bool("apply", false, "Commit changes; without this flag, the tool only prints a plan.")
	force := flag.Bool("force", false, "Also retire 'stale' partitions (CR exists but does not claim this node/UUID) and 'split-brain' partitions.")
	flag.Parse()

	os.Exit(run(runOptions{apply: *apply, force: *force}))
}

//nolint:funlen // one linear flow: inputs, plan, dangling records, apply
func run(opts runOptions) int {
	ctx := context.Background()

	localNodeID := os.Getenv("NODE_NAME")
	if localNodeID == "" {
		_, _ = fmt.Fprintln(os.Stderr, "NODE_NAME environment variable is not set")

		return exitUsage
	}

	cli, err := newKubeClient()
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "build kube client: %v\n", err)

		return exitUsage
	}

	devices, err := cli.ListNodeDevices(ctx)
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "list MeshStorNodeDevice: %v\n", err)

		return exitUsage
	}
	drives := localDriveNames(devices, localNodeID)
	if len(drives) == 0 {
		_, _ = fmt.Fprintf(os.Stdout, "node: %s — no MeshStorNodeDevice drives, nothing to do\n", localNodeID)

		return exitOK
	}

	volumes, err := cli.ListVolumes(ctx)
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "list MeshStorVolume: %v\n", err)

		return exitUsage
	}
	claims := buildClaims(volumes)
	prefixes := buildVolumePrefixes(volumes)

	_, _ = fmt.Fprintf(os.Stdout, "node: %s, drives from MeshStorNodeDevice: %v\n\n", localNodeID, drives)

	retireQueue, counts, total, seen := planDrives(ctx, drives, localNodeID, claims, prefixes, opts)

	// A record needs no partition to stay valid; it goes with the PVC, so it
	// is listed here and left in both modes.
	for _, vol := range volumes {
		for _, record := range vol.Status.QuarantinedPartitions {
			if record.NodeID != localNodeID || seen[record.PartitionUUID] {
				continue
			}
			_, _ = fmt.Fprintf(os.Stdout, "record uuid=%s  volume=%s  status=record without partition (removed with the PVC)\n", record.PartitionUUID, vol.Name)
		}
	}

	_, _ = fmt.Fprintf(os.Stdout, "summary: %d partitions scanned, %d claimed, %d unknown, %d stale, %d malformed, %d split-brain\n",
		total, counts[bucketClaimed], counts[bucketUnknown], counts[bucketStale], counts[bucketMalformed], counts[bucketSplitBrain])

	if !opts.apply {
		_, _ = fmt.Fprintf(os.Stdout, "plan: would remove %d partition(s) (use --apply to commit)\n", len(retireQueue))

		return exitOK
	}

	return applyRetire(ctx, cli, localNodeID, opts, retireQueue)
}

// planDrives walks every drive, prints per-partition status, and returns
// the queue of partitions to retire, per-bucket counts, the total, and the
// UUIDs it saw.
//
//nolint:revive // the seen UUIDs ride with the plan; a result struct for one caller adds nothing
func planDrives(
	ctx context.Context,
	drives []string,
	localNodeID string,
	claims map[claimKey]string,
	prefixes map[string]struct{},
	opts runOptions,
) ([]plannedRetire, map[bucket]int, int, map[string]bool) {
	var queue []plannedRetire
	counts := map[bucket]int{}
	total := 0
	seen := map[string]bool{}

	for _, drive := range drives {
		_, _ = fmt.Fprintf(os.Stdout, "drive %s\n", drive)
		parts := listMeshstorPartitions(ctx, drive)
		if len(parts) == 0 {
			_, _ = fmt.Fprint(os.Stdout, "  (no meshstor partitions)\n\n")
			continue
		}
		for _, partition := range parts {
			total++
			seen[partition.PartitionUUID] = true
			cls := classify(partition, localNodeID, claims, prefixes, opts.force)
			counts[cls.bucket]++
			retire := shouldRetire(cls.bucket, opts.force)
			_, _ = fmt.Fprintf(os.Stdout, "  %s  uuid=%s  label=%s  status=%s  action=%s\n",
				partition.Name, partition.PartitionUUID, partition.PartitionLabel, cls.bucket,
				planAction(retire, cls.bucket, opts.apply))
			if retire {
				queue = append(queue, plannedRetire{drive: drive, partition: partition})
			}
		}
		_, _ = fmt.Fprintln(os.Stdout)
	}

	return queue, counts, total, seen
}

// planAction renders the per-partition action label shown in the plan.
func planAction(retire bool, b bucket, apply bool) string {
	switch {
	case !retire && (b == bucketStale || b == bucketSplitBrain):
		return "skipped (use --force)"
	case retire && !apply:
		return "will-remove"
	case retire && apply:
		return "remove (pending)"
	default:
		return "leave"
	}
}

// applyRetire re-resolves each candidate against fresh CR state, then
// runs teardownAndRetire; a split-brain partition's record goes after its
// erase. Returns exitOK if every retire and removal succeeded;
// exitPartialFail otherwise.
//
//nolint:funlen // one loop over the queue; the record removal follows its erase inline
func applyRetire(
	ctx context.Context,
	cli *k8s.Client,
	localNodeID string,
	opts runOptions,
	queue []plannedRetire,
) int {
	if len(queue) == 0 {
		_, _ = fmt.Fprintln(os.Stdout, "\nplan: nothing to remove")

		return exitOK
	}

	volumes, err := cli.ListVolumes(ctx)
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "re-list MeshStorVolume: %v\n", err)

		return exitUsage
	}
	claims := buildClaims(volumes)
	prefixes := buildVolumePrefixes(volumes)

	removed := 0
	failed := 0
	skipped := 0

	for _, item := range queue {
		cls := classify(item.partition, localNodeID, claims, prefixes, opts.force)
		if !shouldRetire(cls.bucket, opts.force) {
			_, _ = fmt.Fprintf(os.Stdout, "  skip %s on %s: re-classified as %s after fresh CR list\n",
				item.partition.Name, item.drive, cls.bucket)
			skipped++

			continue
		}
		_, _ = fmt.Fprintf(os.Stdout, "  applying %s on %s (status=%s)\n", item.partition.Name, item.drive, cls.bucket)
		err = teardownAndRetire(ctx, item.partition)
		if err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "    failed: %v\n", err)
			failed++

			continue
		}
		if cls.bucket != bucketSplitBrain {
			removed++

			continue
		}
		// The record goes only after the erase: a partition without one is no
		// longer dropped by the scans, and adoption could take it.
		volumeName := claims[claimKey{nodeID: localNodeID, partitionUUID: item.partition.PartitionUUID}]
		err = cli.RemoveVolumeQuarantinedPartition(ctx, volumeName, localNodeID, item.partition.PartitionUUID)
		if err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "    erased, but its record in %s stays until the PVC goes: %v\n", volumeName, err)
			failed++

			continue
		}
		removed++
	}

	_, _ = fmt.Fprintf(os.Stdout, "\nremoved: %d, failed: %d, skipped: %d\n", removed, failed, skipped)
	if failed > 0 {
		return exitPartialFail
	}

	return exitOK
}

func newKubeClient() (*k8s.Client, error) {
	cfg, err := rest.InClusterConfig()
	if err != nil {
		cfg, err = clientcmd.BuildConfigFromFlags("", os.Getenv("KUBECONFIG"))
		if err != nil {
			return nil, fmt.Errorf("kubeconfig: %w", err)
		}
	}

	scheme := runtime.NewScheme()
	err = k8sscheme.AddToScheme(scheme)
	if err != nil {
		return nil, fmt.Errorf("add k8s scheme: %w", err)
	}
	err = meshstorv1.AddToScheme(scheme)
	if err != nil {
		return nil, fmt.Errorf("add meshstor scheme: %w", err)
	}

	rawClient, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		return nil, fmt.Errorf("controller-runtime client: %w", err)
	}

	return k8s.NewClient(rawClient), nil
}
