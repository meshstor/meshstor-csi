# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Project Overview

MeshStor CSI is a Kubernetes CSI (Container Storage Interface) driver that provides distributed block storage using NVMe-oF (NVMe over Fabrics) transport and Linux MD RAID. It creates replicated volumes by partitioning local NVMe drives, exporting partitions to remote nodes via NVMe-oF, and assembling them into MD RAID arrays with XFS filesystem.

## Data Safety (MANDATORY)

This driver manages live user data on replicated block storage, where data loss or corruption is catastrophic.

**Before proposing ANY code change — including refactors, optimizations, bugfixes, and seemingly trivial edits — you MUST evaluate whether it introduces a risk of data loss or corruption.** This is mandatory and non-negotiable.

The evaluation MUST consider, at minimum:

- **Direct data-path damage** — any path that could drop, overwrite, truncate, mis-order, or expose stale/torn data. High-risk areas: partition (GPT) edits, MD member add/remove, NVMe-oF export/import, mount/format, and UUID derivation.
- **Interruption at any lifecycle stage** — a kernel panic, NVMe-oF transport disruption, or node/network failure can happen anytime, including creation, assembly, member add/remove, degraded operation, rebuild/resync recovery, expansion, stop, or teardown. Code MUST take into account the possibility of interruption at every stage and handle its consequences. Rebuild/resync recovery MUST be robust (e.g. member selection for `AssembleMDDevice` in `NodeStageVolume`).

Always perform this evaluation. State it explicitly whenever a change touches the data path (partition/GPT, MD, NVMe-oF, mount, format, or UUID-derivation code) or carries non-trivial risk — and in those cases, name the failure mode and choose the safest approach: fail closed, verify live device/holder state before destructive actions, and never reduce redundancy without confirming it is safe.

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

Run a single test:
```bash
go test -count=1 -gcflags="all=-l" -run TestName ./internal/volume/
```

The `-gcflags="all=-l"` flag is required because tests use `gomonkey` for monkey-patching, which needs inlining disabled.

Most tests run without root. Only `internal/csidriver/sanity_test.go` and `pkg/goparted/goparted_test.go` need root and a real block device; they skip unless `TEST_DEVICE` is set:
```bash
sudo TEST_DEVICE=/dev/loop777 go test -count=1 -gcflags="all=-l" -run TestName ./pkg/goparted/
```
All other tests MUST NOT be prefixed with `sudo`.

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

Go types live in `api/v1/*_types.go`. After editing them you MUST run `make manifests generate` to regenerate CRDs, ClusterRoles, and DeepCopy methods.

### Volume Lifecycle Flow

1. Controller creates `MeshStorVolume` CR
2. Node creates local partition on a selected NVMe drive via GPT
3. Node scores remote nodes and requests partitions in the CR
4. Reconciler on remote nodes creates partitions and exports them via NVMe-oF
5. Node imports remote partitions, assembles MD RAID array, formats XFS
6. Node mounts the MD device at the target path

## Code Style

- Code SHOULD follow an idempotent architecture: operations MUST be safe to retry and re-run, converging to the same end state whether invoked once or many times. This is reconciliation-driven code — every step can be retried after partial completion, crash, or restart, so check current state before acting, make destructive actions conditional on live state, and never assume a prior step ran exactly once.
- Use idiomatic Go naming; identifiers SHOULD NOT use abbreviations except: `ctx`, `err`, `req`, `resp`, `md/MD`, `fs/FS`, `id/ID`, `uuid/UUID`, `csi/CSI`, `k8s/K8s`, `api/API`, `cr/CR`, `nvmeof/NVMeoF`, `stats/Stats`
- SHOULD use early returns and SHOULD NOT use `else` after `return`
- MUST NOT declare variables inside an `if` initializer (e.g., avoid `if err := doThing(); err != nil`)
- SHOULD NOT create proxy/wrapper functions whose only job is to call another function with a fixed argument (e.g., `Foo()` that just calls `internalFoo(true)`). Each layer of indirection costs the reader a jump without adding an abstraction. If tempted to wrap, ask whether the wrapper adds a meaningful invariant; if not, export the underlying function (rename if too internal) and call it directly. A helper MUST NOT be extracted purely to satisfy a linter such as `nestif` — use `//nolint:nestif` or restructure instead.
- Variable naming conventions for devices:
  - `device*` for root disk (e.g., `deviceName` = "nvme0n1")
  - `partition*` for partition (e.g., `partitionName` = "nvme0n1p3")
  - `mdDevice*` for MD RAID (e.g., `mdDeviceName` = "md0")
  - `fs*` for filesystem (e.g., `fsUUID`)
- Git commits: Conventional Commits (`type(scope): summary`). The body MUST explain WHAT and WHY.
- Commits MUST be created unsigned, and you MUST NOT probe or set `SSH_AUTH_SOCK` to use an SSH signing key — ssh-agent is frequently unavailable in non-interactive shells. If commit signing is ever enabled in git config, override it per-commit with `git -c commit.gpgsign=false commit …`.

## Linting

golangci-lint v2 with nearly all linters enabled. Key settings:
- Max line length: 200
- Local import prefix: `github.com/meshstor/meshstor-csi`
- Formatters: gofmt, gofumpt, goimports, golines
- `spec/` directory is excluded from linting

## Other

- MUST NOT create pull requests unless explicitly asked by the user.
- The `docs/` directory is gitignored (`.gitignore:40`). Design specs and implementation plans written under `docs/` (e.g., `docs/superpowers/specs/`, `docs/superpowers/plans/`) are intentionally kept local — you MUST NOT `git add` or commit them, and MUST NOT use `git add -f` to bypass the ignore rule unless the user explicitly asks.

## License

Apache-2.0. All source files MUST have copyright headers (enforced by `copywrite` tool via `make lint`). Config in `.copywrite.hcl`.
