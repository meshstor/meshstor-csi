# CLAUDE.md

MeshStor CSI is a Kubernetes CSI driver for distributed block storage: it partitions local NVMe drives, exports partitions to remote nodes via NVMe-oF, and assembles them into Linux MD RAID arrays with an XFS filesystem. The driver runs as one binary in two roles, auto-detected by the presence of `/sys/kernel/config/nvmet`: **Controller** (StatefulSet, 1 replica) handles CreateVolume/DeleteVolume/ListVolumes; **Node** (DaemonSet, every node) handles NodeStage/NodePublish, disk partitioning, NVMe-oF export/import, MD assembly, XFS format/mount, and a 10s reconciliation loop. Full picture: `README.md` and <https://docs.meshstor.io>.

## Data Safety (MANDATORY)

This driver manages live user data on replicated block storage; data loss or corruption is catastrophic. Before ANY change touching the data path — GPT/partition edits, MD member add/remove, NVMe-oF export/import, mount/format, UUID derivation — you MUST:

- Evaluate whether it can drop, overwrite, truncate, mis-order, or expose stale/torn data, and name the failure mode explicitly.
- Account for interruption at every lifecycle stage (kernel panic, NVMe-oF transport drop, node/network loss during create, assemble, member add/remove, degraded operation, rebuild/resync, expand, stop, teardown).
- Fail closed, verify live device/holder state before destructive actions, and never reduce redundancy without confirming it is safe.

## High Availability (HA) Placement (MANDATORY)

A volume is RAID 10 — a stripe (`stripeWidth` columns) of mirrors (`replicaCount` copies per column). Three hard placement invariants; any create/replace/heal/relocate/expand that cannot satisfy ALL three MUST fail closed. They are enforced in distinct homes: **mirror anti-affinity**, **full copy per node** (`stripeWidth` partitions per fresh node), and the **capacity** precondition:

- **Mirror anti-affinity:** a node MUST NOT hold two members of the same mirror — co-locating both copies makes the node a single point of failure for that data.
- **Full copy per node:** each participating node MUST hold one member of every mirror — a complete, independent copy — so any single survivor node can rebuild a degraded array.
- **One column per drive:** each NVMe drive MUST hold at most one column of a given volume — so a node can serve a volume only when its `stripeWidth` does not exceed the node's NVMe drive count, with each column placed on a distinct drive.

## Idempotency (reconciliation-driven)

Every operation MUST be safe to retry and re-run, converging to the same end state whether invoked once or many times. Check live state before acting; make destructive actions conditional on it; never assume a prior step ran exactly once. Rebuild/resync recovery MUST be robust (e.g. member selection for `AssembleMDDevice` in `NodeStageVolume`).

## Build & Test

- `make help` lists all targets. Common: `make build`, `make lint`, `make vet`.
- `sudo make test` — unit tests need root (creates a loop device, runs mdadm). Most package tests do NOT; only the root tests — the test files that import `test/testdevice` — need root + a real block device via `TEST_DEVICE`, and skip otherwise. Do NOT prefix other tests with `sudo`.
- `make test-nonroot` runs the same `go test` without root or a loop device; the root tests skip. CI's `test.yml` runs it, and `sudo make test` in a second job.
- The root tests use only `TEST_DEVICE` (default `/dev/loop777`) and the md array names `TEST_MD_DEVICE` / `TEST_MS_DEVICE` (`md777` / `ms777`), all Makefile variables. Another checkout runs `sudo make test` at the same time by naming its own: `sudo make test TEST_DEVICE=/dev/loop778 TEST_MD_DEVICE=md778 TEST_MS_DEVICE=ms778`. A new root test builds its md array with `testdevice.MDDeviceName`, never a fixed name.
- Single test: `go test -count=1 -gcflags="all=-l" -run TestName ./internal/volume/`. The `-gcflags="all=-l"` is REQUIRED — tests use `gomonkey`, which needs inlining disabled.
- `make test-e2e` runs e2e on a Kind cluster.
- After editing `api/v1/*_types.go`, run `make manifests generate` to regenerate CRDs, ClusterRoles, and DeepCopy methods.

## Architecture

CRs are cluster-scoped; Go types live in `api/v1/*_types.go`. `MeshStorVolume` (`msvol`) tracks volume spec (capacity, replicaCount, stripeWidth) and per-node partition/MD status; `MeshStorNodeDevice` (`msnd`) tracks per-node block devices (model, serial, size, free space).

Packages: `internal/csidriver` (gRPC + CSI identity/controller/node), `internal/volume` (lifecycle: partition, MD, NVMe-oF transport, mount), `internal/mdraid` (`mdadm`), `internal/nvmeof` (`nvme-cli` export/import), `internal/reconciler` (background export/delete/re-add loop), `internal/nodeinfo` (placement scoring), `internal/volumeid` (deterministic UUID derivation), `internal/k8s` (CR/node/pod client), `internal/network` (NVMe-oF transport and address selection), `internal/devicecache` (block device scan cached per CSI call), `internal/volumelock` (per-volume try-lock), `pkg/goparted` (GPT + XFS via `go-diskfs`), `pkg/blkid` (sysfs block info), `pkg/udevsettle` (wait for udevd's queue to drain), `pkg/csilog` (logging with CSI method and volume ID).

## Conventions & Workflow

- Coding conventions live in `.cursorrules` — idiomatic naming + the allowed-abbreviation list, the device/partition/mdDevice/fs naming prefixes, early returns, no `if`-initializer, no proxy/wrapper functions, and Conventional Commits (body explains WHAT and WHY). They apply to all Go here. `golangci-lint` (v2, line length 200) and `copywrite` (Apache-2.0 headers) enforce the rest via `make lint`.
- Commit unsigned; if signing is enabled, override per-commit with `git -c commit.gpgsign=false commit`. Do not probe `SSH_AUTH_SOCK` — ssh-agent is frequently unavailable in non-interactive shells.
- `docs/` is gitignored — design specs/plans there stay local; a session once force-added them, so do NOT `git add` or force-add (`git add -f`) them.
- MUST NOT create pull requests unless explicitly asked.
