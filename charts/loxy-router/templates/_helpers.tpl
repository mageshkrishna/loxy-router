{{- define "loxy.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{- define "loxy.fullname" -}}
{{- if .Values.fullnameOverride }}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- $name := default .Chart.Name .Values.nameOverride }}
{{- if contains $name .Release.Name }}
{{- .Release.Name | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" }}
{{- end }}
{{- end }}
{{- end }}

{{- define "loxy.labels" -}}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" }}
{{ include "loxy.baseSelectorLabels" . }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}

{{/* Labels shared by every pod of the release. Never select on these alone. */}}
{{- define "loxy.baseSelectorLabels" -}}
app.kubernetes.io/name: {{ include "loxy.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{/* Router pods only: the component label keeps the bundled Redis pod out of
the router Service, PDB, spread constraints and ServiceMonitor. */}}
{{- define "loxy.selectorLabels" -}}
{{ include "loxy.baseSelectorLabels" . }}
app.kubernetes.io/component: router
{{- end }}

{{- define "loxy.epp" -}}
{{- eq .Values.mode "endpointPicker" -}}
{{- end }}

{{/* Headless Service LoxyRouter resolves to find model-server pods. */}}
{{- define "loxy.discoveryService" -}}
{{- if .Values.discovery.serviceName -}}
{{- .Values.discovery.serviceName -}}
{{- else -}}
{{- printf "%s-model-pods.%s.svc.cluster.local" (include "loxy.fullname" .) .Release.Namespace -}}
{{- end -}}
{{- end }}

{{- define "loxy.redisAddr" -}}
{{- if .Values.state.redis.addr -}}
{{- .Values.state.redis.addr -}}
{{- else if .Values.redis.deploy -}}
{{- printf "%s-redis:6379" (include "loxy.fullname" .) -}}
{{- end -}}
{{- end }}

{{- define "loxy.redisSecretName" -}}
{{- if .Values.state.redis.existingSecret -}}
{{- .Values.state.redis.existingSecret -}}
{{- else -}}
{{- printf "%s-redis" (include "loxy.fullname" .) -}}
{{- end -}}
{{- end }}

{{- define "loxy.multiReplica" -}}
{{- or (gt (int .Values.replicaCount) 1) .Values.autoscaling.enabled -}}
{{- end }}

{{/* Fail early on combinations that would route badly or not at all. */}}
{{- define "loxy.validate" -}}
{{- if not (has .Values.mode (list "endpointPicker" "proxy")) }}
{{- fail "mode must be endpointPicker or proxy" }}
{{- end }}
{{- if not (has .Values.state.backend (list "memory" "redis")) }}
{{- fail "state.backend must be memory or redis" }}
{{- end }}
{{- if and (eq (include "loxy.multiReplica" .) "true") (eq .Values.state.backend "memory") (not .Values.state.allowSplitState) }}
{{- fail "More than one replica with state.backend=memory: each replica would see only part of the load. Set state.backend=redis (with redis.deploy=true or state.redis.addr), or set state.allowSplitState=true to accept per-replica limits." }}
{{- end }}
{{- if and (eq .Values.state.backend "redis") (not (include "loxy.redisAddr" .)) }}
{{- fail "state.backend=redis needs state.redis.addr or redis.deploy=true" }}
{{- end }}
{{- if not (has .Values.discovery.mode (list "kubernetes" "dns")) }}
{{- fail "discovery.mode must be kubernetes or dns" }}
{{- end }}
{{- if and .Values.discovery.enabled (not .Values.discovery.ports) }}
{{- fail "discovery.ports must list at least one port" }}
{{- end }}
{{- if and (not .Values.discovery.enabled) (not .Values.router.backends) }}
{{- fail "Nothing to route to: enable discovery or list router.backends" }}
{{- end }}
{{- end }}

{{- define "loxy.serviceAccountName" -}}
{{- if .Values.serviceAccount.create -}}
{{- default (include "loxy.fullname" .) .Values.serviceAccount.name -}}
{{- else -}}
{{- default "default" .Values.serviceAccount.name -}}
{{- end -}}
{{- end }}
