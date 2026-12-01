{{/*
Expand the name of the chart.
*/}}
{{- define "earmark.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Create a default fully qualified app name.
*/}}
{{- define "earmark.fullname" -}}
{{- if .Values.fullnameOverride }}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- .Release.Name | trunc 63 | trimSuffix "-" }}
{{- end }}
{{- end }}

{{/*
Image tag — defaults to Chart.AppVersion.
*/}}
{{- define "earmark.imageTag" -}}
{{- .Values.image.tag | default .Chart.AppVersion }}
{{- end }}

{{/*
Full container image reference (repository:tag) — shared by both Deployments
and the evalBackfill CronJob so every pod runs the same build.
*/}}
{{- define "earmark.image" -}}
{{- printf "%s:%s" .Values.image.repository (include "earmark.imageTag" .) }}
{{- end }}

{{/*
Common labels (all resources).
*/}}
{{- define "earmark.labels" -}}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
app.kubernetes.io/name: {{ include "earmark.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
app.kubernetes.io/part-of: earmark-stack
{{- end }}

{{/*
Selector labels shared by BOTH deployments — used by the Service to target mcp pods.
The Service only routes to mcp pods, so selector must include the component label.
*/}}
{{- define "earmark.selectorLabels" -}}
app.kubernetes.io/name: {{ include "earmark.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{/*
MCP component: name, selector labels.
*/}}
{{- define "earmark.mcp.name" -}}
{{- printf "%s-mcp" (include "earmark.fullname" .) | trunc 63 | trimSuffix "-" }}
{{- end }}

{{- define "earmark.mcp.selectorLabels" -}}
app.kubernetes.io/name: {{ include "earmark.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/component: mcp-server
{{- end }}

{{/*
Ingest component: name, selector labels.
*/}}
{{- define "earmark.ingest.name" -}}
{{- printf "%s-ingest" (include "earmark.fullname" .) | trunc 63 | trimSuffix "-" }}
{{- end }}

{{- define "earmark.ingest.selectorLabels" -}}
app.kubernetes.io/name: {{ include "earmark.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/component: ingest
{{- end }}

{{/*
evalBackfill component: name (the CronJob; Jobs/pods derive their names from it).
Truncated to 52 chars: the CronJob controller appends an 11-char "-<timestamp>"
suffix to Job names, which must stay within 63.
*/}}
{{- define "earmark.evalBackfill.name" -}}
{{- printf "%s-eval-backfill" (include "earmark.fullname" .) | trunc 52 | trimSuffix "-" }}
{{- end }}

{{/*
batch component: name of the `earmark batch` CronJob. Truncated to 52 chars for
the same reason as earmark.evalBackfill.name (the Job-name timestamp suffix).
*/}}
{{- define "earmark.batch.name" -}}
{{- printf "%s-batch" (include "earmark.fullname" .) | trunc 52 | trimSuffix "-" }}
{{- end }}

{{/*
Config checksum annotation — roll pods when ConfigMap/env config changes.
Pass the entire .Values.config as the checksum source.
*/}}
{{/*
Name of the Secret holding DATABASE_URL (and, with cnpg.enabled, the CNPG
bootstrap username/password). Default "<fullname>-pg-credentials".
*/}}
{{- define "earmark.databaseSecretName" -}}
{{- .Values.databaseSecret.name | default (printf "%s-pg-credentials" (include "earmark.fullname" .)) }}
{{- end }}

{{/*
Name of the CNPG Cluster (its services are <name>-rw / -ro / -r).
*/}}
{{- define "earmark.cnpg.clusterName" -}}
{{- printf "%s-pg" (include "earmark.fullname" .) }}
{{- end }}

{{/*
Name of the Secret holding the CNPG backup S3 credentials.
Default "<fullname>-s3-backup".
*/}}
{{- define "earmark.cnpg.s3SecretName" -}}
{{- .Values.cnpg.backup.existingSecret | default (printf "%s-s3-backup" (include "earmark.fullname" .)) }}
{{- end }}

{{/*
Name of the books PVC. Default "<fullname>-books".
*/}}
{{- define "earmark.booksPvcName" -}}
{{- .Values.booksPvcName | default (printf "%s-books" (include "earmark.fullname" .)) }}
{{- end }}

{{- define "earmark.configChecksum" -}}
checksum/config: {{ .Values.config | toJson | sha256sum }}
{{- end }}

{{/*
Shared container env block (database + app config) — avoids duplication across
the two Deployments and the evalBackfill CronJob (which must load the identical
AI_ENDPOINTS/AI_ROLES so the judge it runs is the one the Deployments see).
*/}}
{{- define "earmark.commonEnv" -}}
- name: DATABASE_URL
  valueFrom:
    secretKeyRef:
      name: {{ include "earmark.databaseSecretName" . | quote }}
      key: {{ required "databaseSecret.key is required" .Values.databaseSecret.key | quote }}
- name: BOOKS_DIR
  value: {{ .Values.config.booksDir | quote }}
- name: EMBEDDINGS_BASE_URL
  value: {{ required "config.embeddingsBaseURL is required" .Values.config.embeddingsBaseURL | quote }}
- name: EMBEDDINGS_MODEL
  value: {{ .Values.config.embeddingsModel | quote }}
- name: STALE_JOB_TIMEOUT
  value: {{ .Values.config.staleJobTimeout | quote }}
{{- /*
  SCAN_INTERVAL (CONTRACT §2.4): cadence of the monitor's recurring BOOKS_DIR
  walk. fsnotify does not fire for writes made by another NFS client, so this is
  the backstop that actually discovers new books. "0" disables it.
*/}}
- name: SCAN_INTERVAL
  value: {{ .Values.config.scanInterval | quote }}
- name: CHUNK_SIZE
  value: {{ .Values.config.chunkSize | quote }}
{{- /*
  LOG_FORMAT (CONTRACT §2.4): "json" selects the structured slog JSON handler
  (parseable in Loki); "pretty" (or unset) keeps the human-readable handler.
  Both pods share this via commonEnv.
*/}}
- name: LOG_FORMAT
  value: {{ .Values.config.logFormat | quote }}
{{- with .Values.config.libraryCollections }}
- name: LIBRARY_COLLECTIONS
  value: {{ toJson . | quote }}
{{- end }}
{{- with .Values.config.asrServers }}
- name: ASR_SERVERS
  value: {{ toJson . | quote }}
{{- end }}
{{- /*
  AI endpoint registry (CONTRACT §2.14). Pass-through JSON, same precedent as
  ASR_SERVERS above. When aiEndpoints is empty the env vars are omitted and the
  app synthesizes a `_legacy` embeddings endpoint from EMBEDDINGS_BASE_URL/
  EMBEDDINGS_MODEL — so the legacy path stays intact. When aiEndpoints is set,
  aiRoles.embeddings is required (the app fails closed without it); guard at
  render time, mirroring the absURL/absToken guard below.
*/}}
{{- if and .Values.config.aiEndpoints (not (and .Values.config.aiRoles .Values.config.aiRoles.embeddings)) }}
{{- fail "config.aiEndpoints is set but config.aiRoles.embeddings is empty. AI_ROLES.embeddings is required when AI_ENDPOINTS is set (CONTRACT §2.14): set config.aiRoles.embeddings to the id of an embeddings endpoint, or clear config.aiEndpoints to use the legacy EMBEDDINGS_* path." }}
{{- end }}
{{- with .Values.config.aiEndpoints }}
- name: AI_ENDPOINTS
  value: {{ toJson . | quote }}
{{- end }}
{{- with .Values.config.aiRoles }}
- name: AI_ROLES
  value: {{ toJson . | quote }}
{{- end }}
{{- /*
  AI gateway bearer token (CONTRACT §2.14). An AI_ENDPOINTS entry names the env
  var holding its key via apiKeyEnv; this injects that var from
  secrets.aiApiKey.existingSecret. Both pods load config (and fail closed if a
  named var is missing), so it lives in commonEnv. Omitted when existingSecret
  is empty.
*/}}
{{- with .Values.secrets.aiApiKey.existingSecret }}
- name: {{ required "secrets.aiApiKey.envName is required" $.Values.secrets.aiApiKey.envName | quote }}
  valueFrom:
    secretKeyRef:
      name: {{ . | quote }}
      key: {{ $.Values.secrets.aiApiKey.key | quote }}
{{- end }}
{{- /*
  Eval-layer chat endpoint (CONTRACT §2.15). Standalone EVAL_CHAT_* env vars
  consumed by internal/eval when a chat endpoint (e.g. vLLM) exists. Each is
  emitted only when set, so an unset evalChat leaves the eval layer unconfigured
  (eval is on-demand and degrades gracefully). EVAL_CHAT_API_KEY is a plain value
  passthrough for now — move it to a secretKeyRef if the endpoint needs a real
  credential.
*/}}
{{- with .Values.config.evalChat.baseURL }}
- name: EVAL_CHAT_BASE_URL
  value: {{ . | quote }}
{{- end }}
{{- with .Values.config.evalChat.model }}
- name: EVAL_CHAT_MODEL
  value: {{ . | quote }}
{{- end }}
{{- with .Values.config.evalChat.apiKey }}
- name: EVAL_CHAT_API_KEY
  value: {{ . | quote }}
{{- end }}
{{- /*
  In-pipeline eval (CONTRACT §2.15): when true, the embed worker runs the eval
  judge on each transcript's chunks BEFORE embedding. Emitted only when enabled;
  unset → the app default (false; eval stays on-demand). Cost is bounded by the
  batch coordinator (run_limit) — leave off unless running the batched pipeline.
*/}}
{{- if .Values.config.evalInPipeline }}
- name: EVAL_IN_PIPELINE
  value: "true"
{{- end }}
{{- /*
  Strict-linear eval gate (CONTRACT §2.15): when true, embed waits on eval.
  The gate needs the in-pipeline judge, so fail render fast if it's on without
  evalInPipeline (mirrors the app's fail-closed startup — surface the bad combo
  here so it never reaches a CrashLooping pod).
*/}}
{{- if .Values.config.evalGatesEmbed }}
{{- if not .Values.config.evalInPipeline }}
{{- fail "config.evalGatesEmbed is true but config.evalInPipeline is false. The eval gate requires the in-pipeline judge (CONTRACT §2.15) — set config.evalInPipeline: true, or disable config.evalGatesEmbed." }}
{{- end }}
- name: EVAL_GATES_EMBED
  value: "true"
{{- end }}
- name: METADATA_PROVIDER
  value: {{ .Values.config.metadataProvider | quote }}
{{- /*
  ABS atomicity guard: ABS_TOKEN is required whenever ABS_URL is set
  (CONTRACT §2.4). Without this, a URL-but-no-token config silently degrades
  to the path provider at runtime (the Go factory falls back rather than
  crashing) — confusing to debug. Fail fast at render time instead.
*/}}
{{- if and .Values.config.absURL (not .Values.secrets.absToken.existingSecret) }}
{{- fail "config.absURL is set but secrets.absToken.existingSecret is empty. ABS_TOKEN is required when ABS_URL is set (CONTRACT §2.4): set secrets.absToken.existingSecret, or clear config.absURL to use the path provider." }}
{{- end }}
{{- with .Values.config.absURL }}
- name: ABS_URL
  value: {{ . | quote }}
{{- end }}
{{- with .Values.config.absLibraryID }}
- name: ABS_LIBRARY_ID
  value: {{ . | quote }}
{{- end }}
{{- with .Values.secrets.absToken.existingSecret }}
- name: ABS_TOKEN
  valueFrom:
    secretKeyRef:
      name: {{ . | quote }}
      key: {{ $.Values.secrets.absToken.key | quote }}
{{- end }}
{{- /*
  MODELS_FILE (CONTRACT §2.18): the model registry, rendered from
  config.models into the <fullname>-models ConfigMap and mounted read-only.
  Unset → no env var, no mount (no pins).
*/}}
{{- if .Values.config.models }}
- name: MODELS_FILE
  value: /etc/earmark/models.yaml
{{- end }}
{{- end }}

{{/*
extraEnv collision guard — shared by mcp.extraEnv, ingest.extraEnv and
evalBackfill.extraEnv so all three behave identically.

extraEnv is additions only: a name that is already set would leave a duplicate
env entry (API-server "hides previous definition" warnings, SSA / ArgoCD diff
churn on the `name` merge key) and silently fork that workload's config from
the others'. Fail the render instead.

Call with a dict:
  root     the root context (.)
  key      the values path of the list, used in the error message (e.g. "mcp.extraEnv")
  env      the list itself
  reserved (optional) names the calling template sets itself, outside
           earmark.commonEnv (e.g. the Deployment's own env block)
Renders nothing; fails the render on a collision.
*/}}
{{- define "earmark.extraEnvGuard" -}}
{{- $common := dict }}
{{- range (include "earmark.commonEnv" .root | fromYamlArray) }}
{{- $_ := set $common .name true }}
{{- end }}
{{- $own := dict }}
{{- range (.reserved | default list) }}
{{- $_ := set $own . true }}
{{- end }}
{{- $key := .key }}
{{- range .env }}
{{- if hasKey $common .name }}
{{- fail (printf "%s sets %q, which the chart's shared env (earmark.commonEnv) already sets. extraEnv is additions only — change %s through the chart's config/secrets values so every workload agrees." $key .name .name) }}
{{- end }}
{{- if hasKey $own .name }}
{{- fail (printf "%s sets %q, which this workload's own env already sets. extraEnv is additions only." $key .name) }}
{{- end }}
{{- end }}
{{- end }}


{{/*
Shared volumeMounts for both containers.
*/}}
{{- define "earmark.volumeMounts" -}}
- name: books
  mountPath: {{ .Values.config.booksDir }}
  readOnly: true
- name: tmp
  mountPath: /tmp
{{- with include "earmark.modelsVolumeMount" . }}{{ . | nindent 0 }}{{- end }}
{{- end }}

{{/*
Model registry mount/volume (CONTRACT §2.18) — every pod that gets
earmark.commonEnv gets MODELS_FILE when config.models is set, so every such
pod (both Deployments AND the evalBackfill CronJob, which judges and therefore
stamps propose recipes) must mount the file too, or startup fails closed on an
unreadable MODELS_FILE. Each renders nothing when config.models is unset.
*/}}
{{- define "earmark.modelsVolumeMount" -}}
{{- if .Values.config.models -}}
- name: models
  mountPath: /etc/earmark
  readOnly: true
{{- end }}
{{- end }}

{{- define "earmark.modelsVolume" -}}
{{- if .Values.config.models -}}
- name: models
  configMap:
    name: {{ include "earmark.fullname" . }}-models
{{- end }}
{{- end }}

{{/*
Shared volumes spec for both pods.
*/}}
{{- define "earmark.volumes" -}}
- name: books
  persistentVolumeClaim:
    claimName: {{ include "earmark.booksPvcName" . | quote }}
    readOnly: true
- name: tmp
  emptyDir: {}
{{- with include "earmark.modelsVolume" . }}{{ . | nindent 0 }}{{- end }}
{{- end }}
