# meshstor-csi

![Version: 0.2.0](https://img.shields.io/badge/Version-0.2.0-informational?style=flat-square) ![Type: application](https://img.shields.io/badge/Type-application-informational?style=flat-square) ![AppVersion: v0.2.0](https://img.shields.io/badge/AppVersion-v0.2.0-informational?style=flat-square)

meshstor-csi is a Kubernetes CSI driver that provides distributed block storage using NVMe-oF transport and Linux MD RAID.

**Homepage:** <https://docs.meshstor.io>

## Values

| Key | Description | Type | Default |
|-----|-------------|------|---------|
| commonAnnotations | Annotations merged into workload metadata (StatefulSet, DaemonSet). Pod-level annotations belong under `<component>.podAnnotations`. | object | `{}` |
| commonLabels | Labels merged into every rendered resource (via the labels helper). Useful for cost allocation tags, Argo CD app labels, etc. | object | `{}` |
| controller.affinity | Pod affinity / anti-affinity. When empty AND `replicaCount` > 1 AND `defaultAntiAffinityTopologyKey` is non-empty, the chart synthesizes a hard anti-affinity rule using that topology key. Setting any value here disables that synthesis. | object | `{}` |
| controller.containerSecurityContext | Security context for the main csi-plugin container. The controller only talks to the Kubernetes API; it does not need device access. The block below satisfies Pod Security Admission `restricted`. | object | `{"allowPrivilegeEscalation":false,"capabilities":{"drop":["ALL"]},"privileged":false,"readOnlyRootFilesystem":true,"runAsNonRoot":true,"runAsUser":65532,"seccompProfile":{"type":"RuntimeDefault"}}` |
| controller.defaultAntiAffinityTopologyKey | Topology key for the synthesized hard pod anti-affinity rule. Renders only when `replicaCount` > 1 AND `affinity` is empty. Default `kubernetes.io/hostname` prevents two controller pods on the same node. Use `topology.kubernetes.io/zone` for per-zone spread (requires zone labels on nodes). Set to `""` to disable synthesis on single-node clusters or when supplying a custom `affinity:` value. | string | `"kubernetes.io/hostname"` |
| controller.extraEnv | Extra env vars merged into the csi-plugin container. | list | `[]` |
| controller.extraVolumeMounts | Extra volume mounts on the csi-plugin container. Pair with `extraVolumes`. | list | `[]` |
| controller.extraVolumes | Extra pod volumes (e.g. projected tokens, ConfigMaps). Pair with `extraVolumeMounts`. | list | `[]` |
| controller.livenessProbe | Liveness probe for the csi-plugin container. Replace the entire map to override. | object | `{"failureThreshold":5,"httpGet":{"path":"/healthz","port":"healthz"},"initialDelaySeconds":10,"periodSeconds":10,"timeoutSeconds":3}` |
| controller.nodeSelector | Default to Linux nodes only; prevents scheduling to Windows nodes. | object | `{"kubernetes.io/os":"linux"}` |
| controller.podAnnotations | Annotations applied to controller pod metadata only. Use `commonAnnotations` for workload (StatefulSet) metadata. | object | `{}` |
| controller.podDisruptionBudget.enabled | Render the PodDisruptionBudget. Takes effect only when `replicaCount` > 1. | bool | `true` |
| controller.podDisruptionBudget.maxUnavailable | Maximum number of controller pods that can be unavailable during voluntary disruptions. Integer or percent string (e.g. `"50%"`). | int | `1` |
| controller.podDisruptionBudget.minAvailable | Minimum number of controller pods that must remain available. Integer or percent string. Mutually exclusive with `maxUnavailable`. | string | `nil` |
| controller.podLabels | Labels applied to controller pod metadata only. Use `commonLabels` for workload (StatefulSet) metadata. | object | `{}` |
| controller.podSecurityContext | Pod-level security context. RuntimeDefault seccomp + non-root UID satisfy Pod Security Admission `restricted`. | object | `{"fsGroup":65532,"runAsGroup":65532,"runAsNonRoot":true,"runAsUser":65532,"seccompProfile":{"type":"RuntimeDefault"}}` |
| controller.priorityClassName | Scheduling priority for the controller pod. `system-cluster-critical` lets the kubelet preempt non-critical workloads if the cluster is full. | string | `"system-cluster-critical"` |
| controller.readinessProbe | Readiness probe for the csi-plugin container. Empty by default; liveness alone is sufficient for the controller. Replace the entire map to override. | object | `{}` |
| controller.replicaCount | Number of controller pods. Defaults to 1. Set to 2+ for HA — relies on csi-provisioner / csi-resizer leader election to keep a single active provisioner. When >1, the chart renders a PodDisruptionBudget and (unless disabled) a hard pod anti-affinity rule by hostname. | int | `1` |
| controller.resources | Resource requests/limits for the csi-plugin container. Empty by default (cluster decides). | object | `{}` |
| controller.sidecarSecurityContext | Security context applied to CSI sidecar containers (csi-provisioner, csi-resizer, livenessprobe). Sidecars don't need privilege. | object | `{"allowPrivilegeEscalation":false,"capabilities":{"drop":["ALL"]},"readOnlyRootFilesystem":true,"seccompProfile":{"type":"RuntimeDefault"}}` |
| controller.startupProbe | Startup probe for the csi-plugin container. Empty by default. Replace the entire map to override. | object | `{}` |
| controller.terminationGracePeriodSeconds | Pod termination grace period. Must exceed worst-case in-flight NodeStageVolume (mdadm --create + mkfs.xfs + NVMe-oF connect retries) so a rolling upgrade doesn't SIGKILL mid-orchestration. | int | `300` |
| controller.tolerations | Tolerations for the controller pod. Defaults tolerate the `CriticalAddonsOnly` taint so the controller can land on dedicated critical-addon nodes. | list | `[{"key":"CriticalAddonsOnly","operator":"Exists"}]` |
| crds.annotations | Extra annotations applied to each rendered CRD. | object | `{}` |
| crds.enabled | Render the chart's CustomResourceDefinitions. Set to `false` when CRDs are managed out of band (Argo CD, sealed-secrets, vault, etc.). | bool | `true` |
| crds.keep | Add `helm.sh/resource-policy: keep` so `helm uninstall` does NOT delete CRDs. Setting to `false` allows uninstall to delete the CRDs — which cascades to delete every MeshStorVolume and destroys data. | bool | `true` |
| defaultRebuildSpeedLimit | Cluster-wide default for the rebuild speed limit: the average speed, as a quantity in bits per second (`3Gi` is 384 MiB/s), the unit of the `kubernetes.io/ingress-bandwidth` pod annotation, at which md may rebuild, resync or scrub each MeshStor array of a node. The default is about a third of the speed of a 10 Gbit/s storage link; raise it on a faster storage network. md enforces it as an average over about 30 seconds, not as a steady rate. A bare number is bits per second, not the KiB per second md's own speed limits use. Set to 0 to leave md's own limit. Per-node overrides via the `meshstor.io/rebuild-speed-limit` annotation. | string | `"3Gi"` |
| defaultRelocationReservePercent | Cluster-wide default for the relocation reserve. Each node keeps roughly this percent of its raw capacity free so a failed node's RAID-10 replicas can be relocated to survivors. Set to 0 to disable the gate. Per-node overrides via the `meshstor.io/relocation-reserve-percent` annotation. | int | `10` |
| extraObjects | Escape hatch for arbitrary user-supplied resources. Each entry is rendered through `tpl` against the release context, so template expressions in the entry body work as expected. Useful for NetworkPolicies, ConfigMaps, extra StorageClasses, alert rules, etc., without forking the chart. | list | `[]` |
| fullnameOverride | Override the full name used for all resources. When set, takes precedence over `nameOverride` and the chart name. | string | `""` |
| image.pullPolicy | Image pull policy. One of `Always`, `IfNotPresent`, `Never`. | string | `"IfNotPresent"` |
| image.registry | Container registry hosting the manager image. | string | `"repo.meshstor.io"` |
| image.repository | Image repository within the registry. | string | `"meshstor/meshstor-csi"` |
| image.tag | Image tag. Empty string falls back to the chart's `appVersion`. | string | `""` |
| imagePullSecrets | Image pull secrets. Accepts a single name, a list of names, or a list of `{name: ...}` dicts. The chart references existing secrets; it does NOT create them from username/password. | list | `[]` |
| nameOverride | Override the chart name used to construct resource names. | string | `""` |
| node.affinity | Pod affinity / anti-affinity for node pods. Empty by default — the DaemonSet already runs at most one pod per node. | object | `{}` |
| node.containerSecurityContext | Security context for the main csi-plugin container. Bind-mounts /dev, /sys/kernel/config, the kubelet dir with Bidirectional propagation, and runs mdadm/nvme-cli — `privileged: true` is required. `runAsUser: 0` overrides the image's non-root `USER 65532`: the node plugin must run as root because containerd does not make privileged caps effective for a non-root uid (it could neither bind the CSI socket in the root-owned kubelet plugin dir nor run mknod/mount/mdadm). The controller stays non-root; only the node DaemonSet runs as root. | object | `{"privileged":true,"runAsGroup":0,"runAsUser":0}` |
| node.extraEnv | Extra env vars merged into the csi-plugin container. | list | `[]` |
| node.extraVolumeMounts | Extra volume mounts on the csi-plugin container. Pair with `extraVolumes`. | list | `[]` |
| node.extraVolumes | Extra pod volumes (e.g. host paths, ConfigMaps). Pair with `extraVolumeMounts`. | list | `[]` |
| node.kubeletDir | Kubelet root directory. The CSI socket and bind-mount targets live under this path; must match the kubelet's `--root-dir` flag. | string | `"/var/lib/kubelet"` |
| node.livenessProbe | Liveness probe for the csi-plugin container. Replace the entire map to override. | object | `{"failureThreshold":5,"httpGet":{"path":"/healthz","port":"healthz"},"initialDelaySeconds":10,"periodSeconds":10,"timeoutSeconds":3}` |
| node.nodeSelector | Default to Linux nodes only; prevents scheduling to Windows nodes. | object | `{"kubernetes.io/os":"linux"}` |
| node.podAnnotations | Annotations applied to node pod metadata only. Use `commonAnnotations` for workload (DaemonSet) metadata. | object | `{}` |
| node.podLabels | Labels applied to node pod metadata only. Use `commonLabels` for workload (DaemonSet) metadata. | object | `{}` |
| node.podSecurityContext | Pod-level security context. RuntimeDefault seccomp is safe for privileged containers and required by Pod Security Admission baseline. | object | `{"seccompProfile":{"type":"RuntimeDefault"}}` |
| node.priorityClassName | Scheduling priority for node pods. `system-node-critical` keeps the CSI node plugin running even under heavy node pressure. | string | `"system-node-critical"` |
| node.readinessProbe | Readiness probe for the csi-plugin container. Empty by default. Replace the entire map to override. | object | `{}` |
| node.resources | Resource requests/limits for the csi-plugin container. Empty by default (cluster decides). | object | `{}` |
| node.sidecarSecurityContext | Security context applied to CSI sidecar containers (node-driver-registrar, livenessprobe). Sidecars don't need privilege. | object | `{"allowPrivilegeEscalation":false,"capabilities":{"drop":["ALL"]},"readOnlyRootFilesystem":true,"seccompProfile":{"type":"RuntimeDefault"}}` |
| node.startupProbe | Startup probe for the csi-plugin container. Empty by default. Replace the entire map to override. | object | `{}` |
| node.terminationGracePeriodSeconds | Pod termination grace period. Must exceed worst-case in-flight NodeStageVolume (mdadm --create + mkfs.xfs + NVMe-oF connect retries) so a rolling upgrade doesn't SIGKILL mid-orchestration. | int | `300` |
| node.tolerations | Land on every node, including tainted ones. | list | `[{"operator":"Exists"}]` |
| node.updateStrategy | DaemonSet rolling-update strategy. `maxUnavailable` controls how many node pods can be unavailable during upgrade. Integer or percent string. | object | `{"rollingUpdate":{"maxUnavailable":1}}` |
| rbac.create | Render the chart's ClusterRole / ClusterRoleBinding / Role / RoleBinding resources. Set to `false` when RBAC is managed out of band (Argo CD, sealed-secrets, vault, etc.). | bool | `true` |
| rebuildSyncIODepth | md `sync_io_depth` written on every MeshStor array: how much sync I/O md keeps in flight while the array also serves application I/O. A low value keeps a rebuild from taking application write throughput; an idle array syncs at full speed either way. Set to 0 to leave md's own depth (32). Ignored on kernels without `sync_io_depth`. | int | `4` |
| serviceAccount.controller.annotations | Annotations applied to the controller ServiceAccount only. Useful for IRSA / Workload Identity / GKE Workload Identity bindings. | object | `{}` |
| serviceAccount.controller.create | Create the controller ServiceAccount. Set to `false` to attach the controller pod to a pre-existing SA via `name`. | bool | `true` |
| serviceAccount.controller.name | Explicit controller SA name. Defaults to `{fullname}-controller`. | string | `""` |
| serviceAccount.node.annotations | Annotations applied to the node ServiceAccount only. | object | `{}` |
| serviceAccount.node.create | Create the node ServiceAccount. Set to `false` to attach the node pod to a pre-existing SA via `name`. | bool | `true` |
| serviceAccount.node.name | Explicit node SA name. Defaults to `{fullname}-node`. | string | `""` |
| sidecars.livenessprobe.image.pullPolicy | Image pull policy. One of `Always`, `IfNotPresent`, `Never`. | string | `"IfNotPresent"` |
| sidecars.livenessprobe.image.registry | Container registry hosting the livenessprobe image. | string | `"registry.k8s.io"` |
| sidecars.livenessprobe.image.repository | Image repository within the registry. | string | `"sig-storage/livenessprobe"` |
| sidecars.livenessprobe.image.tag | Image tag. | string | `"v2.18.0"` |
| sidecars.livenessprobe.resources | Resource requests/limits for the livenessprobe sidecar. | object | `{}` |
| sidecars.nodeDriverRegistrar.image.pullPolicy | Image pull policy. One of `Always`, `IfNotPresent`, `Never`. | string | `"IfNotPresent"` |
| sidecars.nodeDriverRegistrar.image.registry | Container registry hosting the node-driver-registrar image. | string | `"registry.k8s.io"` |
| sidecars.nodeDriverRegistrar.image.repository | Image repository within the registry. | string | `"sig-storage/csi-node-driver-registrar"` |
| sidecars.nodeDriverRegistrar.image.tag | Image tag. | string | `"v2.16.0"` |
| sidecars.nodeDriverRegistrar.resources | Resource requests/limits for the node-driver-registrar sidecar. | object | `{}` |
| sidecars.provisioner.image.pullPolicy | Image pull policy. One of `Always`, `IfNotPresent`, `Never`. | string | `"IfNotPresent"` |
| sidecars.provisioner.image.registry | Container registry hosting the csi-provisioner image. | string | `"registry.k8s.io"` |
| sidecars.provisioner.image.repository | Image repository within the registry. | string | `"sig-storage/csi-provisioner"` |
| sidecars.provisioner.image.tag | Image tag. | string | `"v6.2.0"` |
| sidecars.provisioner.resources | Resource requests/limits for the csi-provisioner sidecar. | object | `{}` |
| sidecars.resizer.image.pullPolicy | Image pull policy. One of `Always`, `IfNotPresent`, `Never`. | string | `"IfNotPresent"` |
| sidecars.resizer.image.registry | Container registry hosting the csi-resizer image. | string | `"registry.k8s.io"` |
| sidecars.resizer.image.repository | Image repository within the registry. | string | `"sig-storage/csi-resizer"` |
| sidecars.resizer.image.tag | Image tag. | string | `"v2.1.0"` |
| sidecars.resizer.resources | Resource requests/limits for the csi-resizer sidecar. | object | `{}` |
| storageClasses.meshstor-local-storage | StorageClass with one replica. Supports the same fields as `meshstor-replicated`. | object | `{"allowVolumeExpansion":true,"allowedTopologies":[],"annotations":{},"isDefault":false,"labels":{},"mountOptions":[],"parameters":{"bitmap":"internal","memberMissingTimeout":"900","memberRequestedTimeout":"300","ownerNotReadyTimeout":"360","replicaCount":"1","sectorSize":"512","stableWrites":"false","stripeWidth":"1","subsystem":"auto"},"reclaimPolicy":"Delete"}` |
| storageClasses.meshstor-replicated.allowVolumeExpansion | Allow PVC expansion (`spec.resources.requests.storage` increase). | bool | `true` |
| storageClasses.meshstor-replicated.allowedTopologies | Pass-through to `allowedTopologies` on the StorageClass. NOT honored by the driver — node placement is done by internal/nodeinfo independent of Kubernetes topology. Setting this will not constrain where MeshStor replicas land. | list | `[]` |
| storageClasses.meshstor-replicated.annotations | Extra annotations applied to the rendered StorageClass. | object | `{}` |
| storageClasses.meshstor-replicated.isDefault | Mark this StorageClass as the cluster default via the `storageclass.kubernetes.io/is-default-class: "true"` annotation. At most one StorageClass cluster-wide should be the default. | bool | `true` |
| storageClasses.meshstor-replicated.labels | Extra labels applied to the rendered StorageClass. | object | `{}` |
| storageClasses.meshstor-replicated.mountOptions | Default mount options for PVs provisioned by this StorageClass. | list | `[]` |
| storageClasses.meshstor-replicated.parameters.bitmap | mdadm write-intent bitmap mode: `"internal"` or `"lockless"` (default `"internal"`, immutable after creation). `"internal"` writes a portable v5 bitmap that assembles under any md/ms kernel. `"lockless"` is not recommended: the stability of the lockless bitmap (llbitmap) is not yet proven in real production environments. | string | `"internal"` |
| storageClasses.meshstor-replicated.parameters.memberMissingTimeout | Seconds before a missing MD member triggers reconciliation (re-add or re-export). Tune higher for flaky links to avoid spurious rebuilds. | string | `"900"` |
| storageClasses.meshstor-replicated.parameters.memberRequestedTimeout | Seconds a requested copy may stay uncarved on its node before the owner asks another node for it. Minimum 120, above NodeStage's 90 s wait. | string | `"300"` |
| storageClasses.meshstor-replicated.parameters.ownerNotReadyTimeout | Seconds the volume's owner node must stay NotReady before another node may take the volume over (default `"360"`, the attach-detach controller's force-detach wait; minimum `"60"`). A lower value moves a volume sooner only for pods that tolerate `node.kubernetes.io/not-ready` and `unreachable` for less than it; a takeover from a node that is still running discards or quarantines the old pod's writes made after it. | string | `"360"` |
| storageClasses.meshstor-replicated.parameters.replicaCount | Number of MD RAID members. `"1"` = local-only (no replication), `"2"` = mirrored (one local + one remote partition). | string | `"2"` |
| storageClasses.meshstor-replicated.parameters.sectorSize | Logical block size (bytes) every array member must report: `"512"` or `"4096"` (default `"512"`, immutable after creation). All members of a volume share this size, so provisioning needs at least `replicaCount` nodes whose drives report it; on all-4096-byte hardware set `"4096"` or volumes fail to provision with "not enough nodes". | string | `"512"` |
| storageClasses.meshstor-replicated.parameters.stableWrites | Keep data from changing while the kernel writes it to the mirrored partitions one after another: `"true"` or `"false"` (default `"false"`, stored in the volume at creation). With `"false"`, a program that changes its data during the write can leave the partitions different, with no error reported. `"true"` prevents that: for writes through the page cache on every kernel, for direct I/O only from kernel 7.0 on, where it costs one extra memory copy per direct read and write. | string | `"false"` |
| storageClasses.meshstor-replicated.parameters.stripeWidth | Stripe width across remote partitions. `"1"` disables striping; higher values stripe each replica across multiple remote drives. | string | `"1"` |
| storageClasses.meshstor-replicated.parameters.subsystem | Kernel RAID subsystem backing the array: `"auto"`, `"md"`, or `"ms"` (default `"auto"`, immutable after creation). `"auto"` uses the meshstor-md (`ms`) subsystem when its kernel module is loaded on the node (detected via `/proc/msstat`) and falls back to stock Linux `md` otherwise; `"md"` always pins stock MD RAID; `"ms"` requires the meshstor-md module loaded on every node hosting a member. | string | `"auto"` |
| storageClasses.meshstor-replicated.reclaimPolicy | Reclaim policy applied to dynamically provisioned PVs. | string | `"Delete"` |
| tests.enabled | Render `helm test` resources. Disabled by default — `helm test` will provision a PVC on the target cluster and attempt to mount it, which requires working node hardware (NVMe drives, kernel nvmet). Enable when running against a real cluster. | bool | `false` |
| tests.image.pullPolicy | Image pull policy. One of `Always`, `IfNotPresent`, `Never`. | string | `"IfNotPresent"` |
| tests.image.registry | Container registry hosting the meshstor-test image. | string | `"ghcr.io"` |
| tests.image.repository | Image repository within the registry. | string | `"meshstor/meshstor-test"` |
| tests.image.tag | Image tag. | string | `"edge"` |
| tests.size | Test PVC size. | string | `"1Gi"` |
| tests.storageClassName | StorageClass the test PVC binds against. Defaults to the chart's replicated SC; empty uses the cluster's default StorageClass. | string | `"meshstor-replicated"` |

