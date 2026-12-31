{{/*
Expand the name of the chart.
*/}}
{{- define "collectorctrl-operator.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Create a default fully qualified app name.
*/}}
{{- define "collectorctrl-operator.fullname" -}}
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

{{/*
Create chart name and version as used by the chart label.
*/}}
{{- define "collectorctrl-operator.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Common labels
*/}}
{{- define "collectorctrl-operator.labels" -}}
helm.sh/chart: {{ include "collectorctrl-operator.chart" . }}
{{ include "collectorctrl-operator.selectorLabels" . }}
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}

{{/*
Selector labels
*/}}
{{- define "collectorctrl-operator.selectorLabels" -}}
app.kubernetes.io/name: {{ include "collectorctrl-operator.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{/*
Create the name of the service account to use
*/}}
{{- define "collectorctrl-operator.serviceAccountName" -}}
{{- if .Values.serviceAccount.create }}
{{- default (include "collectorctrl-operator.fullname" .) .Values.serviceAccount.name }}
{{- else }}
{{- default "default" .Values.serviceAccount.name }}
{{- end }}
{{- end }}

{{/*
The injector: the Deployment that serves the pod webhook. Its name label differs
from the observer's, whose Deployment selects by it.
*/}}
{{- define "collectorctrl-operator.injectorName" -}}
{{- printf "%s-injector" (include "collectorctrl-operator.fullname" . | trunc 54 | trimSuffix "-") }}
{{- end }}

{{- define "collectorctrl-operator.injectorSelectorLabels" -}}
app.kubernetes.io/name: {{ printf "%s-injector" (include "collectorctrl-operator.name" . | trunc 54 | trimSuffix "-") }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{- define "collectorctrl-operator.injectorLabels" -}}
helm.sh/chart: {{ include "collectorctrl-operator.chart" . }}
{{ include "collectorctrl-operator.injectorSelectorLabels" . }}
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}

{{- define "collectorctrl-operator.injectorServiceAccountName" -}}
{{- if .Values.serviceAccount.create }}
{{- default (include "collectorctrl-operator.injectorName" .) .Values.instrumentation.webhook.serviceAccountName }}
{{- else }}
{{- default (include "collectorctrl-operator.serviceAccountName" .) .Values.instrumentation.webhook.serviceAccountName }}
{{- end }}
{{- end }}

{{/*
Refuse values that would render an unsafe or broken auto-instrumentation setup.
Included first in webhook.yaml, the template Helm renders first, so the user
sees these messages instead of a nil pointer error.
*/}}
{{- define "collectorctrl-operator.validateInstrumentation" -}}
{{- if not (and .Values.instrumentation (kindIs "map" .Values.instrumentation.webhook)) }}
{{- fail "chart defaults for instrumentation are missing: --reuse-values drops the defaults of a newer chart. Upgrade with --reset-then-reuse-values (Helm 3.14 or later) or with your full values file (-f)" }}
{{- end }}
{{- if and .Values.instrumentation.enabled (not .Values.rbac.clusterScoped) }}
{{- fail "instrumentation.enabled=true needs rbac.clusterScoped=true: a namespace-scoped operator cannot limit canaries or revert failing pods in the namespaces its webhook would change" }}
{{- end }}
{{- end }}
