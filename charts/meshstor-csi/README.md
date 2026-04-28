# meshstor-csi

![Version: 0.1.0](https://img.shields.io/badge/Version-0.1.0-informational?style=flat-square) ![Type: application](https://img.shields.io/badge/Type-application-informational?style=flat-square) ![AppVersion: 0.1.0](https://img.shields.io/badge/AppVersion-0.1.0-informational?style=flat-square)

meshstor-csi is a Kubernetes CSI driver that provides distributed block
storage using NVMe-oF transport and Linux MD RAID.

**Homepage:** <https://github.com/meshstor/meshstor-csi>

## Maintainers

| Name | Email | Url |
| ---- | ------ | --- |
| Mykola Marzhan | <mykola@meshstor.io> |  |

## Source Code

* <https://github.com/meshstor/meshstor-csi>

## Requirements

Kubernetes: `>=1.27.0-0`

## Values

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| commonAnnotations | object | `{}` | Annotations merged into workload metadata (StatefulSet, DaemonSet). Pod-level annotations belong under `<component>.podAnnotations`. |
| commonLabels | object | `{}` | Labels merged into every rendered resource (via the labels helper). Useful for cost allocation tags, Argo CD app labels, etc. |
| controller | object | `{"affinity":{},"containerSecurityContext":{"privileged":true},"extraEnv":[],"extraVolumeMounts":[],"extraVolumes":[],"livenessProbe":{"failureThreshold":5,"httpGet":{"path":"/healthz","port":"healthz"},"initialDelaySeconds":10,"periodSeconds":10,"timeoutSeconds":3},"nodeSelector":{"kubernetes.io/os":"linux"},"podAnnotations":{},"podLabels":{},"podSecurityContext":{"seccompProfile":{"type":"RuntimeDefault"}},"priorityClassName":"system-cluster-critical","readinessProbe":{},"resources":{},"sidecarSecurityContext":{"allowPrivilegeEscalation":false,"capabilities":{"drop":["ALL"]},"readOnlyRootFilesystem":true,"seccompProfile":{"type":"RuntimeDefault"}},"startupProbe":{},"terminationGracePeriodSeconds":300,"tolerations":[{"key":"CriticalAddonsOnly","operator":"Exists"}]}` | Controller StatefulSet. Single replica — no leader election in the driver binary or csi-provisioner sidecar, so >1 would cause duplicate provision calls. |
| controller.containerSecurityContext | object | `{"privileged":true}` | Security context for the main csi-plugin container. The driver runs mdadm, nvme-cli, mount(2), and bind-mounts /dev and /sys/kernel/config, so `privileged: true` is required. `privileged: true` already grants all Linux capabilities, so `capabilities.add` is left empty by default. Users who set `privileged: false` will need to add SYS_ADMIN and anything else the driver depends on. |
| controller.livenessProbe | object | `{"failureThreshold":5,"httpGet":{"path":"/healthz","port":"healthz"},"initialDelaySeconds":10,"periodSeconds":10,"timeoutSeconds":3}` | Probes for the main csi-plugin container. Replace the entire map to override. |
| controller.nodeSelector | object | `{"kubernetes.io/os":"linux"}` | Default to Linux nodes only; prevents scheduling to Windows nodes. |
| controller.podSecurityContext | object | `{"seccompProfile":{"type":"RuntimeDefault"}}` | Pod-level security context. RuntimeDefault seccomp is safe for privileged containers and required by Pod Security Admission baseline. |
| controller.sidecarSecurityContext | object | `{"allowPrivilegeEscalation":false,"capabilities":{"drop":["ALL"]},"readOnlyRootFilesystem":true,"seccompProfile":{"type":"RuntimeDefault"}}` | Security context applied to CSI sidecar containers (csi-provisioner, csi-resizer, livenessprobe). Sidecars don't need privilege. |
| controller.terminationGracePeriodSeconds | int | `300` | Pod termination grace period. Must exceed worst-case in-flight NodeStageVolume (mdadm --create + mkfs.xfs + NVMe-oF connect retries) so a rolling upgrade doesn't SIGKILL mid-orchestration. |
| crds | object | `{"annotations":{},"enabled":true,"keep":true}` | CRD lifecycle. `crds.enabled=false` lets GitOps users manage CRDs out of band. `crds.keep=true` adds `helm.sh/resource-policy: keep` so `helm uninstall` does NOT delete CRDs. Setting `keep=false` allows uninstall to delete the CRDs — which cascades to delete every MeshStorVolume and destroys data. |
| defaultRelocationReservePercent | int | `10` | Cluster-wide default for the relocation reserve. Each node keeps roughly this percent of its raw capacity free so a failed node's RAID-10 replicas can be relocated to survivors. Set to 0 to disable the gate. Per-node overrides via the `meshstor.io/relocation-reserve-percent` label. |
| extraObjects | list | `[]` | Escape hatch for arbitrary user-supplied resources. Each entry is rendered through `tpl` against the release context, so template expressions in the entry body work as expected. Useful for NetworkPolicies, ConfigMaps, extra StorageClasses, alert rules, etc., without forking the chart. |
| fullnameOverride | string | `""` | Override the full name used for all resources. When set, takes precedence over `nameOverride` and the chart name. |
| image | object | `{"pullPolicy":"IfNotPresent","registry":"ghcr.io","repository":"meshstor/meshstor-csi","tag":""}` | Manager binary image. `tag` defaults to the chart's `appVersion`. |
| imagePullSecrets | list | `[]` | Image pull secrets. Accepts a single name, a list of names, or a list of `{name: ...}` dicts. The chart references existing secrets; it does NOT create them from username/password. |
| nameOverride | string | `""` | Override the chart name used to construct resource names. |
| node | object | `{"affinity":{},"containerSecurityContext":{"privileged":true},"extraEnv":[],"extraVolumeMounts":[],"extraVolumes":[],"kubeletDir":"/var/lib/kubelet","livenessProbe":{"failureThreshold":5,"httpGet":{"path":"/healthz","port":"healthz"},"initialDelaySeconds":10,"periodSeconds":10,"timeoutSeconds":3},"nodeSelector":{"kubernetes.io/os":"linux"},"podAnnotations":{},"podLabels":{},"podSecurityContext":{"seccompProfile":{"type":"RuntimeDefault"}},"priorityClassName":"system-node-critical","readinessProbe":{},"resources":{},"sidecarSecurityContext":{"allowPrivilegeEscalation":false,"capabilities":{"drop":["ALL"]},"readOnlyRootFilesystem":true,"seccompProfile":{"type":"RuntimeDefault"}},"startupProbe":{},"terminationGracePeriodSeconds":300,"tolerations":[{"operator":"Exists"}],"updateStrategy":{"rollingUpdate":{"maxUnavailable":1}}}` | Node DaemonSet. Scheduled on every Linux node by default. |
| node.containerSecurityContext | object | `{"privileged":true}` | Security context for the main csi-plugin container. Bind-mounts /dev, /sys/kernel/config, the kubelet dir with Bidirectional propagation, and runs mdadm/nvme-cli — `privileged: true` is required. |
| node.livenessProbe | object | `{"failureThreshold":5,"httpGet":{"path":"/healthz","port":"healthz"},"initialDelaySeconds":10,"periodSeconds":10,"timeoutSeconds":3}` | Probes for the main csi-plugin container. Replace the entire map to override. |
| node.nodeSelector | object | `{"kubernetes.io/os":"linux"}` | Default to Linux nodes only; prevents scheduling to Windows nodes. |
| node.podSecurityContext | object | `{"seccompProfile":{"type":"RuntimeDefault"}}` | Pod-level security context. RuntimeDefault seccomp is safe for privileged containers and required by Pod Security Admission baseline. |
| node.sidecarSecurityContext | object | `{"allowPrivilegeEscalation":false,"capabilities":{"drop":["ALL"]},"readOnlyRootFilesystem":true,"seccompProfile":{"type":"RuntimeDefault"}}` | Security context applied to CSI sidecar containers (node-driver-registrar, livenessprobe). Sidecars don't need privilege. |
| node.terminationGracePeriodSeconds | int | `300` | Pod termination grace period. Must exceed worst-case in-flight NodeStageVolume (mdadm --create + mkfs.xfs + NVMe-oF connect retries) so a rolling upgrade doesn't SIGKILL mid-orchestration. |
| node.tolerations | list | `[{"operator":"Exists"}]` | Land on every node, including tainted ones. |
| node.updateStrategy | object | `{"rollingUpdate":{"maxUnavailable":1}}` | DaemonSet rolling-update strategy. `maxUnavailable` controls how many node pods can be unavailable during upgrade. Integer or percent string. |
| rbac | object | `{"create":true}` | RBAC creation toggle. Set to `false` if cluster admins manage RBAC out of band (Argo, sealed-secrets, vault, etc.). |
| serviceAccount | object | `{"controller":{"annotations":{},"create":true,"name":""},"node":{"annotations":{},"create":true,"name":""}}` | ServiceAccount creation. Split per role so users can attach IRSA / Workload Identity annotations to only the controller SA, for example. |
| serviceAccount.controller.name | string | `""` | Explicit controller SA name. Defaults to `{fullname}-controller`. |
| serviceAccount.node.name | string | `""` | Explicit node SA name. Defaults to `{fullname}-node`. |
| sidecars | object | `{"livenessprobe":{"image":{"pullPolicy":"IfNotPresent","registry":"registry.k8s.io","repository":"sig-storage/livenessprobe","tag":"v2.18.0"},"resources":{}},"nodeDriverRegistrar":{"image":{"pullPolicy":"IfNotPresent","registry":"registry.k8s.io","repository":"sig-storage/csi-node-driver-registrar","tag":"v2.16.0"},"resources":{}},"provisioner":{"image":{"pullPolicy":"IfNotPresent","registry":"registry.k8s.io","repository":"sig-storage/csi-provisioner","tag":"v6.2.0"},"resources":{}},"resizer":{"image":{"pullPolicy":"IfNotPresent","registry":"registry.k8s.io","repository":"sig-storage/csi-resizer","tag":"v2.1.0"},"resources":{}}}` | CSI sidecar images. Versions are pinned here so a sidecar bump is one focused change. |
| storageClasses | list | `[{"allowVolumeExpansion":true,"allowedTopologies":[],"annotations":{},"isDefault":true,"labels":{},"mountOptions":[],"name":"meshstor-replicated","parameters":{"memberMissingTimeout":"900","replicaCount":"2","stripeWidth":"1"},"reclaimPolicy":"Delete"},{"allowVolumeExpansion":true,"allowedTopologies":[],"annotations":{},"isDefault":false,"labels":{},"mountOptions":[],"name":"meshstor-local-storage","parameters":{"memberMissingTimeout":"900","replicaCount":"1","stripeWidth":"1"},"reclaimPolicy":"Delete"}]` | StorageClasses created by the chart. Each entry becomes one StorageClass. Set to `[]` to skip StorageClass creation entirely.  volumeBindingMode is not configurable per SC: the driver does not consume CSI topology hints today, but WaitForFirstConsumer still defers CreateVolume until a pod is scheduled — avoiding zombie PVs from PVCs that are never claimed. Hardcoded to WaitForFirstConsumer.  allowedTopologies passes through to the StorageClass but is not honored by the driver: node placement is done by internal/nodeinfo independent of Kubernetes topology. Setting it will not constrain where MeshStor replicas land. |
| tests | object | `{"enabled":false,"image":{"pullPolicy":"IfNotPresent","registry":"ghcr.io","repository":"meshstor/meshstor-test","tag":"edge"},"size":"1Gi","storageClassName":"meshstor-replicated"}` | `helm test` resources. Disabled by default — `helm test` will provision a PVC on the target cluster and attempt to mount it, which requires working node hardware (NVMe drives, kernel nvmet). Enable when running against a real cluster to smoke-test the driver end-to-end. |

