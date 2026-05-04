# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Project Overview

MeshStor CSI is a Kubernetes CSI (Container Storage Interface) driver that provides distributed block storage using NVMe-oF (NVMe over Fabrics) transport and Linux MD RAID. It creates replicated volumes by partitioning local NVMe drives, exporting partitions to remote nodes via NVMe-oF, and assembling them into MD RAID arrays with XFS filesystem.

## Build & Test Commands

```bash
make build              # Build binaries (bin/manager, bin/goparted, bin/meshstor-cleanup, bin/csi-client)
make lint               # Run go-licenses, copywrite headers, golangci-lint
make fmt                # Run go fmt + shfmt
make vet                # Run go vet
sudo make test          # Run unit tests (requires root: creates loop device, runs mdadm)
make test-e2e           # Run e2e tests on Kind cluster (calls hack/redeploy.sh first)
make docker-build       # Build container image
make manifests          # Generate CRDs and ClusterRoles via controller-gen
make generate           # Generate DeepCopy methods via controller-gen
```

Run a single test (requires root for tests that use loop devices/mdadm):
```bash
sudo TEST_DEVICE=/dev/loop777 go test -count=1 -gcflags="all=-l" -run TestName ./internal/volume/
```

The `-gcflags="all=-l"` flag is required because tests use `gomonkey` for monkey-patching, which needs inlining disabled.

## Architecture

The driver runs as a single binary (`cmd/main.go`) in two roles, auto-detected by presence of `/sys/kernel/config/nvmet`:

- **Controller** (StatefulSet, 1 replica): handles `CreateVolume`, `DeleteVolume`, `ListVolumes`, `GetCapacity`. Creates/manages `MeshStorVolume` CRs.
- **Node** (DaemonSet, every node): handles `NodeStageVolume`, `NodePublishVolume`, and the reconciliation loop. Manages local disk partitions, NVMe-oF export/import, MD RAID assembly, and XFS formatting.

### Key internal packages

- `internal/csidriver/` - gRPC server, CSI identity/controller/node implementations
- `internal/volume/` - volume lifecycle: partition creation/removal, MD RAID operations, NVMe-oF transport, mount/unmount
- `internal/nvmeof/` - NVMe-oF target (export) and host (import) operations via `nvme-cli`
- `internal/mdraid/` - MD RAID create/assemble/stop/add-members via `mdadm`
- `internal/reconciler/` - background reconciliation: exports partitions, processes deletions, re-adds imported partitions to MD arrays
- `internal/k8s/` - Kubernetes client wrapper for CRs, nodes, pods
- `internal/nodeinfo/` - node scoring for partition placement (prefers RDMA, low latency, sufficient space)
- `internal/volumeid/` - deterministic UUID derivation from volume name (partition UUID, MD UUID, filesystem UUID, NVMEoF namespace ID)
- `internal/devicecache/` - per-request cache of block device info from sysfs
- `pkg/blkid/` - block device info from `/sys/block/` (sysfs), build-tagged for stub in non-Linux
- `pkg/goparted/` - GPT partition management via `go-diskfs`, XFS formatting
- `pkg/csilog/` - structured logging with volume ID context

### Custom Resources (cluster-scoped)

- `MeshStorVolume` (`msvol`) - tracks volume spec (capacity, replicaCount, stripeWidth) and status (partitions per node, MD state, sync percentage)
- `MeshStorNodeDevice` (`msnd`) - tracks per-node block devices (model, serial, size, free space)

### Volume Lifecycle Flow

1. Controller creates `MeshStorVolume` CR
2. Node creates local partition on a selected NVMe drive via GPT
3. Node scores remote nodes and requests partitions in the CR
4. Reconciler on remote nodes creates partitions and exports them via NVMe-oF
5. Node imports remote partitions, assembles MD RAID array, formats XFS
6. Node mounts the MD device at the target path

## Code Style

- Use idiomatic Go naming; avoid abbreviations except: `ctx`, `err`, `req`, `resp`, `md/MD`, `fs/FS`, `id/ID`, `uuid/UUID`, `csi/CSI`, `k8s/K8s`, `api/API`, `cr/CR`, `nvmeof/NVMeoF`, `stats/Stats`
- Use early returns; avoid `else` after `return`
- Do NOT use variable declaration inside `if` initializer (e.g., avoid `if err := doThing(); err != nil`)
- Variable naming conventions for devices:
  - `device*` for root disk (e.g., `deviceName` = "nvme0n1")
  - `partition*` for partition (e.g., `partitionName` = "nvme0n1p3")
  - `mdDevice*` for MD RAID (e.g., `mdDeviceName` = "md0")
  - `fs*` for filesystem (e.g., `fsUUID`)
- Git commits: Conventional Commits (`type(scope): summary`). Body must explain WHAT and WHY.

## Linting

golangci-lint v2 with nearly all linters enabled. Key settings:
- Max line length: 200
- Local import prefix: `github.com/meshstor/meshstor-csi`
- Formatters: gofmt, gofumpt, goimports, golines
- `spec/` directory is excluded from linting

## Other

- Do NOT create pull requests unless explicitly asked by the user.

## License

Apache-2.0. All source files must have copyright headers (enforced by `copywrite` tool via `make lint`). Config in `.copywrite.hcl`.
