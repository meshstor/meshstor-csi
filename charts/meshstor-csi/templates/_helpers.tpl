{{/*
Expand the name of the chart.
*/}}
{{- define "meshstor.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Fully qualified app name. Defaults to the chart name (e.g., "meshstor-csi")
so workload names are stable regardless of release name — matching the
convention used by cluster-singleton storage charts (aws-ebs-csi-driver,
aws-efs-csi-driver, longhorn, rook-ceph). Truncated to 63 chars for the
Kubernetes name bound. Use `fullnameOverride` to run multiple instances
in the same namespace.
*/}}
{{- define "meshstor.fullname" -}}
{{- if .Values.fullnameOverride }}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}
{{- end }}

{{/*
Controller resource name — `<fullname>-controller`. Use in StatefulSet,
controller Service, PDB, ClusterRole, (Cluster)RoleBinding, Role, ServiceAccount
so every controller-scoped resource moves in lockstep with the StatefulSet.
*/}}
{{- define "meshstor.controller.fullname" -}}
{{- printf "%s-controller" (include "meshstor.fullname" .) | trunc 63 | trimSuffix "-" -}}
{{- end }}

{{/*
Node resource name — `<fullname>-node`. Used for the DaemonSet and its SA/RBAC.
*/}}
{{- define "meshstor.node.fullname" -}}
{{- printf "%s-node" (include "meshstor.fullname" .) | trunc 63 | trimSuffix "-" -}}
{{- end }}

{{/*
Common labels applied to every rendered resource. User-supplied
`.Values.commonLabels` are merged in last and win on key collisions.
*/}}
{{- define "meshstor.labels" -}}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{ include "meshstor.selectorLabels" . }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- with .Values.commonLabels }}
{{ toYaml . }}
{{- end }}
{{- end }}

{{/*
Emits "true" when the StorageClass `.name` of the map `.storageClasses` is
rendered as the cluster default. `meshstor-replicated` is one by default, so
it gives way to any other class with `isDefault: true`.
*/}}
{{- define "meshstor.isDefaultStorageClass" -}}
{{- $isDefault := (index .storageClasses .name).isDefault }}
{{- if eq .name "meshstor-replicated" }}
{{- range $sc := omit .storageClasses .name }}
{{- if $sc.isDefault }}
{{- $isDefault = false }}
{{- end }}
{{- end }}
{{- end }}
{{- if $isDefault }}true{{ end }}
{{- end }}

{{/*
Common annotations applied to every rendered resource that opts in with
`{{- include "meshstor.annotations" . | nindent N }}`. Emits nothing when
`.Values.commonAnnotations` is empty.
*/}}
{{- define "meshstor.annotations" -}}
{{- with .Values.commonAnnotations }}
{{- toYaml . }}
{{- end }}
{{- end }}

{{/*
Selector labels — stable across upgrades. DO NOT add version here.
*/}}
{{- define "meshstor.selectorLabels" -}}
app.kubernetes.io/name: {{ include "meshstor.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{/*
Manager image reference. Falls back to .Chart.AppVersion when image.tag is
empty so chart and binary stay in lockstep by default.
*/}}
{{- define "meshstor.image" -}}
{{- $registry := .Values.image.registry -}}
{{- $repository := .Values.image.repository -}}
{{- $tag := default .Chart.AppVersion .Values.image.tag -}}
{{- printf "%s/%s:%s" $registry $repository $tag -}}
{{- end }}

{{/*
Sidecar image reference. Pass a sidecar dict like .Values.sidecars.provisioner.
*/}}
{{- define "meshstor.sidecarImage" -}}
{{- printf "%s/%s:%s" .image.registry .image.repository .image.tag -}}
{{- end }}

{{/*
Controller ServiceAccount name. Explicit override wins; otherwise tracks
the controller fullname.
*/}}
{{- define "meshstor.controllerServiceAccountName" -}}
{{- if .Values.serviceAccount.controller.name -}}
{{- .Values.serviceAccount.controller.name -}}
{{- else -}}
{{- include "meshstor.controller.fullname" . -}}
{{- end -}}
{{- end }}

{{/*
Node ServiceAccount name. Explicit override wins; otherwise tracks the
node fullname.
*/}}
{{- define "meshstor.nodeServiceAccountName" -}}
{{- if .Values.serviceAccount.node.name -}}
{{- .Values.serviceAccount.node.name -}}
{{- else -}}
{{- include "meshstor.node.fullname" . -}}
{{- end -}}
{{- end }}

{{/*
NVMe-oF authentication Secret name — `<fullname>-nvmeof-auth`. Passed to both
csi-plugin containers as --nvmeof-auth-secret and named in the Roles that
grant access to it, so the three stay in lockstep. The controller creates the
Secret at runtime; the chart never renders it.
*/}}
{{- define "meshstor.nvmeofAuthSecretName" -}}
{{- printf "%s-nvmeof-auth" (include "meshstor.fullname" .) | trunc 63 | trimSuffix "-" -}}
{{- end }}

{{/*
imagePullSecrets — polymorphic helper accepting any of:

  imagePullSecrets: my-secret
  imagePullSecrets: [my-secret, other-secret]
  imagePullSecrets:
    - name: my-secret
    - name: other-secret

Renders the canonical "imagePullSecrets:" block with [{name: ...}] entries,
or renders nothing when the value is empty/nil.
*/}}
{{- define "meshstor.imagePullSecrets" -}}
{{- $secrets := .Values.imagePullSecrets -}}
{{- if $secrets -}}
imagePullSecrets:
{{- if kindIs "string" $secrets }}
  - name: {{ $secrets | quote }}
{{- else }}
{{- range $secrets }}
{{- if kindIs "string" . }}
  - name: {{ . | quote }}
{{- else }}
  - name: {{ .name | quote }}
{{- end }}
{{- end }}
{{- end }}
{{- end -}}
{{- end }}
