<p align="center">
  <img src="./.github/assets/logo-hero.png" alt="MeshStor CSI" width="240">
</p>

**Distributed block storage for bare-metal Kubernetes — replicated NVMe volumes with no external dependencies, kernel-grade performance and reliability without operating a separate storage cluster.**

<p align="center">
  <a href="./LICENSE"><img src="https://img.shields.io/github/license/meshstor/meshstor-csi" alt="License: Apache-2.0"></a>
  <a href="https://github.com/meshstor/meshstor-csi/releases"><img src="https://img.shields.io/github/v/release/meshstor/meshstor-csi" alt="Latest Release"></a>
</p>

---

> **Origin.** MeshStor was designed by engineers who have spent a decade running databases on Kubernetes in production. Reliability targets, latency targets, and recovery behavior were chosen with those workloads in mind from the first commit rather than retrofitted later. Any database, AI workload, or stateful application benefits from that rigor; latency-sensitive workloads benefit most.

---

## How It Works

```mermaid
flowchart LR
    A["1. Partition\nlocal NVMe drives\nvia GPT"] --> B["2. Export partitions\nto remote nodes\nvia NVMe-oF"]
    B --> C["3. Assemble\nMD RAID array\non workload side"]
    C --> D["4. Mount XFS\nfilesystem\nto pod"]
```

The node that runs the pod selects which other nodes should host partitions, based on RDMA support, network latency, and available capacity. Each node manages its own partitions, exports, and imports through a reconciliation loop that runs every 10 seconds.

---

## ⚡ Native NVMe Performance

Volumes are backed by GPT partitions on local NVMe drives, exported to remote nodes using NVMe-oF — over TCP on any IP network, or over RDMA (RoCEv2 on Ethernet, or InfiniBand) when supported. The Linux kernel handles every read and write. There are no userspace proxies, no protocol translation, no extra copies for replication, and almost no CPU overhead.

For AI workloads, NVIDIA GPUDirect Storage runs in native mode: reads and writes go straight over PCIe between the GPU and the NVMe drive or RDMA NIC, and completely skip the CPU and system memory.

For a layer-by-layer walkthrough of the data path, see [Architecture](https://docs.meshstor.io/concepts/architecture/). <!-- Restore when performance.md is proofread: For an analysis of where the overhead lives, see [Performance](https://docs.meshstor.io/concepts/performance/). -->

## 🛡️ Kernel-Level Replication

Replication uses Linux MD RAID1 and RAID10 — the same subsystem that has protected data in production Linux systems for decades. There is no custom replication protocol to debug or distrust. When a network partition heals or a node returns, MD's resync logic brings the array back to clean state automatically.

For the failure semantics and resync behavior, see [Replication](https://docs.meshstor.io/concepts/replication/) and [Self-Healing](https://docs.meshstor.io/operations/self-healing/).

## 🧩 Zero External Dependencies

No etcd cluster, no separate storage control plane, no additional agents. MeshStor runs as a single binary deployed as a StatefulSet (controller) and a DaemonSet (node plugin) in your existing Kubernetes cluster. The control plane lives in the same Kubernetes API server you already operate.

For the component breakdown, see [Internals](https://docs.meshstor.io/concepts/internals/).

---

## Quickstart

**1. Disable udev MD auto-assembly of MeshStor devices on each node** (one-time prerequisite):

```bash
sudo tee /etc/udev/rules.d/10-mdadm-no-udev-assemble.rules > /dev/null <<'EOF'
# Keep udev from assembling MeshStor's MD members; other MD arrays still assemble.
SUBSYSTEM!="block", GOTO="md_no_udev_end"
ACTION=="remove", GOTO="md_no_udev_end"
ENV{ID_FS_TYPE}=="", IMPORT{builtin}="blkid"
ENV{ID_PART_ENTRY_UUID}=="77777[0-9][0-9][0-9]-*", ENV{ANACONDA}="1"
ATTR{nguid}=="77777[0-9][0-9][0-9]-*", ENV{ANACONDA}="1"
ATTR{md/uuid}=="77777[0-9][0-9][0-9]-*", ENV{ANACONDA}="1"
ATTR{ms/uuid}=="77777[0-9][0-9][0-9]-*", ENV{ANACONDA}="1"
ENV{ID_FS_TYPE}=="linux_raid_member", ENV{ID_FS_UUID}=="77777[0-9][0-9][0-9]-*", ENV{ANACONDA}="1"
LABEL="md_no_udev_end"
EOF
sudo udevadm control --reload-rules
sudo udevadm trigger
sudo mkdir -p /etc/mdadm
echo 'ARRAY UUID=77777000:00000000:00000000:00000001' | sudo tee -a /etc/mdadm/mdadm.conf
```

> Without this, udev auto-assembles MD arrays as soon as it sees `linux_raid_member` devices, racing MeshStor's reconciler. The rule matches only MeshStor devices, so the node's own MD arrays still assemble. See [Prerequisites](https://docs.meshstor.io/getting-started/prerequisites/) for the full node-side checklist.

On Ubuntu, then rebuild the initramfs, which keeps its own copy of both files:

```bash
sudo update-initramfs -u -k all
```

**2. Set the NVMe timeouts to 5 s on each node**, then reboot it. Without this, a hung drive can hide a broken array for about 2 minutes:

```bash
sudo tee /etc/modprobe.d/meshstor-nvme.conf > /dev/null <<'EOF'
options nvme_core io_timeout=5 admin_timeout=5
EOF
sudo update-initramfs -u -k all   # Ubuntu
sudo dracut -f --regenerate-all   # RHEL, Rocky Linux, AlmaLinux
```

**3. Load the NVMe-oF kernel modules on each node** (with RDMA, add `nvme_rdma` and `nvmet_rdma`):

```bash
sudo modprobe nvme_tcp
sudo modprobe nvmet_tcp
sudo tee /etc/modules-load.d/meshstor.conf > /dev/null <<'EOF'
nvme_tcp
nvmet_tcp
EOF
```

**4. Allow MeshStor to use the NVMe drives of each node.** It creates partitions only in unallocated GPT space and never touches existing ones:

```bash
kubectl label node <node-name> meshstor.io/selected-block-devices=any
```

**5. Install the chart:**

```bash
helm install meshstor-csi oci://repo.meshstor.io/meshstor/charts/meshstor-csi \
  --namespace meshstor --create-namespace
```

Full walkthrough — including a sample PVC and verification — at https://docs.meshstor.io/getting-started/installation/.

---

## Documentation

📘 Full documentation: **<https://docs.meshstor.io/>**

- [Architecture](https://docs.meshstor.io/concepts/architecture/) — how a write travels from pod to disk, layer by layer
- [Comparison](https://docs.meshstor.io/why/comparison/) — head-to-head with Longhorn, Mayastor, Rook-Ceph, LINSTOR, and local storage CSIs
- [Installation](https://docs.meshstor.io/getting-started/installation/) — deploy MeshStor and create your first volume
- [Project Status](https://docs.meshstor.io/why/project-status/) — Technical Preview maturity statement

## Project Status

**Technical Preview.** See [project status](https://docs.meshstor.io/why/project-status/) for the maturity statement and what to expect.

## License

Apache-2.0 — see [LICENSE](./LICENSE).
