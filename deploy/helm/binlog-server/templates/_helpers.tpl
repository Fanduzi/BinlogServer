{{/*
Expand the name of the chart.
*/}}
{{- define "binlog-server.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Create a default fully qualified app name.
*/}}
{{- define "binlog-server.fullname" -}}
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
{{- define "binlog-server.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Common labels.
*/}}
{{- define "binlog-server.labels" -}}
helm.sh/chart: {{ include "binlog-server.chart" . }}
{{ include "binlog-server.selectorLabels" . }}
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}

{{/*
Base selector labels.
*/}}
{{- define "binlog-server.selectorLabels" -}}
app.kubernetes.io/name: {{ include "binlog-server.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{/*
Component selector labels.
*/}}
{{- define "binlog-server.componentSelectorLabels" -}}
{{ include "binlog-server.selectorLabels" .root }}
app.kubernetes.io/component: {{ .component }}
{{- end }}

{{/*
Component labels (common + component).
*/}}
{{- define "binlog-server.componentLabels" -}}
{{ include "binlog-server.labels" .root }}
app.kubernetes.io/component: {{ .component }}
{{- end }}

{{/*
Create the name of the service account to use.
*/}}
{{- define "binlog-server.serviceAccountName" -}}
{{- if .Values.serviceAccount.create }}
{{- default (include "binlog-server.fullname" .) .Values.serviceAccount.name }}
{{- else }}
{{- default "default" .Values.serviceAccount.name }}
{{- end }}
{{- end }}

{{/*
Container image reference.
*/}}
{{- define "binlog-server.image" -}}
{{- $tag := default .Chart.AppVersion .Values.image.tag }}
{{- printf "%s:%s" .Values.image.repository $tag }}
{{- end }}

{{/*
Validate enum configuration values early.
*/}}
{{- define "binlog-server.validateValues" -}}
{{- if not (or (eq .Values.mode "standalone") (eq .Values.mode "cluster")) }}
{{- fail (printf "Invalid mode %q: must be 'standalone' or 'cluster'" .Values.mode) }}
{{- end }}
{{- if not (or (eq .Values.config.cluster.storage "per_node") (eq .Values.config.cluster.storage "shared")) }}
{{- fail (printf "Invalid config.cluster.storage %q: must be 'per_node' or 'shared'" .Values.config.cluster.storage) }}
{{- end }}
{{- if not (or (eq .Values.config.api.auth.mode "bearer") (eq .Values.config.api.auth.mode "api_key")) }}
{{- fail (printf "Invalid config.api.auth.mode %q: must be 'bearer' or 'api_key'" .Values.config.api.auth.mode) }}
{{- end }}
{{- end }}

{{/*
Returns "true" when metadata MySQL is active (always true in cluster mode, or when meta.enabled / secrets.metaDsn is set).
*/}}
{{- define "binlog-server.metaEnabled" -}}
{{- if or (eq .Values.mode "cluster") .Values.meta.enabled (ne (default "" .Values.secrets.metaDsn) "") -}}
true
{{- end -}}
{{- end }}

{{/*
Returns "true" when the migrate pre-install/pre-upgrade Hook Job should be rendered.
*/}}
{{- define "binlog-server.migrateEnabled" -}}
{{- if and .Values.migrate.enabled (eq (include "binlog-server.metaEnabled" .) "true") -}}
true
{{- end -}}
{{- end }}

{{/*
Returns "true" when S3 / MinIO upload is configured.
*/}}
{{- define "binlog-server.uploadEnabled" -}}
{{- if and (ne (default "" .Values.config.upload.endpoint) "") (ne (default "" .Values.config.upload.bucket) "") -}}
true
{{- end -}}
{{- end }}

{{/*
Name of the Secret holding sensitive runtime credentials.
*/}}
{{- define "binlog-server.secretName" -}}
{{- if .Values.secrets.existingSecret }}
{{- .Values.secrets.existingSecret }}
{{- else }}
{{- include "binlog-server.fullname" . }}
{{- end }}
{{- end }}

{{/*
Name of the Secret used by the pre-install/pre-upgrade migrate hook Job.
Uses existingSecret when supplied; otherwise references a hook-scoped Secret created before the Job.
*/}}
{{- define "binlog-server.migrateSecretName" -}}
{{- if .Values.secrets.existingSecret }}
{{- .Values.secrets.existingSecret }}
{{- else }}
{{- printf "%s-migrate-secret" (include "binlog-server.fullname" .) }}
{{- end }}
{{- end }}

{{/*
Returns "true" when meta.tls is configured to a non-disabled mode.
*/}}
{{- define "binlog-server.metaTLSEnabled" -}}
{{- $mode := lower (trim (default "" .Values.meta.tls.mode)) -}}
{{- if and (ne $mode "") (ne $mode "disabled") -}}
true
{{- end -}}
{{- end }}

{{/*
Parse port integer from a listen address like ":8080" or "0.0.0.0:18081".
*/}}
{{- define "binlog-server.listenPort" -}}
{{- $parts := splitList ":" . -}}
{{- last $parts -}}
{{- end }}

{{/*
Common secret and runtime environment variables shared by standalone, control-plane, and worker pods.
*/}}
{{- define "binlog-server.commonEnv" -}}
{{- $secretName := include "binlog-server.secretName" . -}}
{{- $keys := .Values.secrets.secretKeys -}}
{{- $hasExisting := ne (default "" .Values.secrets.existingSecret) "" -}}
- name: PRODUCTION
  value: {{ .Values.production | quote }}
{{- if eq (include "binlog-server.metaEnabled" .) "true" }}
- name: BINLOG_SERVER_META_DSN
  valueFrom:
    secretKeyRef:
      name: {{ $secretName }}
      key: {{ $keys.metaDsn }}
      optional: {{ not (or $hasExisting (ne (default "" .Values.secrets.metaDsn) "")) }}
{{- end }}
{{- if or .Values.production $hasExisting (ne (default "" .Values.secrets.encryptionKey) "") }}
- name: BINLOG_SERVER_ENCRYPTION_KEY
  valueFrom:
    secretKeyRef:
      name: {{ $secretName }}
      key: {{ $keys.encryptionKey }}
      optional: {{ not (or .Values.production (ne (default "" .Values.secrets.encryptionKey) "")) }}
{{- end }}
{{- if .Values.config.api.auth.enabled }}
{{- if eq .Values.config.api.auth.mode "bearer" }}
- name: BINLOG_SERVER_API_AUTH_BEARER_TOKEN
  valueFrom:
    secretKeyRef:
      name: {{ $secretName }}
      key: {{ $keys.apiBearerToken }}
      optional: false
{{- else }}
- name: BINLOG_SERVER_API_AUTH_API_KEY
  valueFrom:
    secretKeyRef:
      name: {{ $secretName }}
      key: {{ $keys.apiKey }}
      optional: false
{{- end }}
{{- end }}
{{- if eq (include "binlog-server.uploadEnabled" .) "true" }}
- name: BINLOG_SERVER_UPLOAD_ACCESS_KEY
  valueFrom:
    secretKeyRef:
      name: {{ $secretName }}
      key: {{ $keys.uploadAccessKey }}
      optional: false
- name: BINLOG_SERVER_UPLOAD_SECRET_KEY
  valueFrom:
    secretKeyRef:
      name: {{ $secretName }}
      key: {{ $keys.uploadSecretKey }}
      optional: false
{{- end }}
{{- if and (ne (default "" .Values.config.notify.webhookUrl) "") (or $hasExisting (ne (default "" .Values.secrets.notifyWebhookToken) "")) }}
- name: BINLOG_SERVER_NOTIFY_WEBHOOK_TOKEN
  valueFrom:
    secretKeyRef:
      name: {{ $secretName }}
      key: {{ $keys.notifyWebhookToken }}
      optional: true
{{- end }}
{{- if and (eq .Values.mode "standalone") (ne (include "binlog-server.metaEnabled" .) "true") (or $hasExisting (ne (default "" .Values.secrets.standaloneTaskKey) "")) }}
- name: BINLOG_SERVER_TASK_KEY
  valueFrom:
    secretKeyRef:
      name: {{ $secretName }}
      key: {{ $keys.standaloneTaskKey }}
      optional: true
{{- end }}
{{- if or $hasExisting (ne (default "" .Values.secrets.verifyDrillDsn) "") }}
- name: BINLOG_SERVER_VERIFY_DRILL_DSN
  valueFrom:
    secretKeyRef:
      name: {{ $secretName }}
      key: {{ $keys.verifyDrillDsn }}
      optional: true
{{- end }}
{{- end }}

{{/*
Common volumeMounts for binlog-server pods (config, writable logs/tmp, data dir, optional TLS certs).
*/}}
{{- define "binlog-server.commonVolumeMounts" -}}
- name: config
  mountPath: /etc/binlog-server
  readOnly: true
- name: data
  mountPath: {{ .Values.config.dataDir }}
- name: logs
  mountPath: /app/logs
- name: tmp
  mountPath: /tmp
{{- if and (eq (include "binlog-server.metaTLSEnabled" .) "true") .Values.meta.tls.existingSecret }}
- name: meta-tls
  mountPath: /etc/binlog-server/meta-tls
  readOnly: true
{{- end }}
{{- if and (eq (include "binlog-server.uploadEnabled" .) "true") .Values.config.upload.tls.existingSecret }}
- name: upload-tls
  mountPath: /etc/binlog-server/upload-tls
  readOnly: true
{{- end }}
{{- end }}

{{/*
Common non-data volumes for binlog-server pods.
*/}}
{{- define "binlog-server.commonVolumes" -}}
- name: config
  configMap:
    name: {{ include "binlog-server.fullname" . }}
- name: logs
  emptyDir: {}
- name: tmp
  emptyDir: {}
{{- if and (eq (include "binlog-server.metaTLSEnabled" .) "true") .Values.meta.tls.existingSecret }}
- name: meta-tls
  secret:
    secretName: {{ .Values.meta.tls.existingSecret }}
    defaultMode: 0400
{{- end }}
{{- if and (eq (include "binlog-server.uploadEnabled" .) "true") .Values.config.upload.tls.existingSecret }}
- name: upload-tls
  secret:
    secretName: {{ .Values.config.upload.tls.existingSecret }}
    defaultMode: 0400
{{- end }}
{{- end }}
