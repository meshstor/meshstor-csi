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
Common labels applied to every rendered resource.
*/}}
{{- define "meshstor.labels" -}}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{ include "meshstor.selectorLabels" . }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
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
Controller ServiceAccount name. Explicit override wins; otherwise
{fullname}-controller.
*/}}
{{- define "meshstor.controllerServiceAccountName" -}}
{{- if .Values.serviceAccount.controller.name -}}
{{- .Values.serviceAccount.controller.name -}}
{{- else -}}
{{- printf "%s-controller" (include "meshstor.fullname" .) -}}
{{- end -}}
{{- end }}

{{/*
Node ServiceAccount name. Explicit override wins; otherwise {fullname}-node.
*/}}
{{- define "meshstor.nodeServiceAccountName" -}}
{{- if .Values.serviceAccount.node.name -}}
{{- .Values.serviceAccount.node.name -}}
{{- else -}}
{{- printf "%s-node" (include "meshstor.fullname" .) -}}
{{- end -}}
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
