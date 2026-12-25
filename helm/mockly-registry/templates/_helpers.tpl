{{/* Chart name, for app.kubernetes.io/name. */}}
{{- define "mockly-registry.name" -}}
{{- .Values.nameOverride | default .Chart.Name | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{/*
Name of every resource. The release name, as in the org's other charts: on the
homelab the HelmRelease is called after the product, and platform-owned
resources (PodMonitor, Gateway listener) refer to that name.
*/}}
{{- define "mockly-registry.fullname" -}}
{{- .Values.fullnameOverride | default .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "mockly-registry.labels" -}}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
app.kubernetes.io/name: {{ include "mockly-registry.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/version: {{ .Values.image.tag | default .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
app.kubernetes.io/part-of: mockly
{{- end -}}

{{/* Selects the registry pod only: the backup and test pods carry another component. */}}
{{- define "mockly-registry.selectorLabels" -}}
app.kubernetes.io/name: {{ include "mockly-registry.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/component: registry
{{- end -}}

{{- define "mockly-registry.serviceAccountName" -}}
{{- if .Values.serviceAccount.create -}}
{{- .Values.serviceAccount.name | default (include "mockly-registry.fullname" .) -}}
{{- else -}}
{{- .Values.serviceAccount.name | default "default" -}}
{{- end -}}
{{- end -}}

{{/* repository:tag[@digest]. The tag stays in the reference when a digest is set. */}}
{{- define "mockly-registry.image" -}}
{{- $ref := printf "%s:%s" .Values.image.repository (.Values.image.tag | default .Chart.AppVersion) -}}
{{- if .Values.image.digest -}}
{{- printf "%s@%s" $ref .Values.image.digest -}}
{{- else -}}
{{- $ref -}}
{{- end -}}
{{- end -}}

{{/* repository:tag[@digest] for a helper image given as {repository, tag, digest}. */}}
{{- define "mockly-registry.helperImage" -}}
{{- if .digest -}}
{{- printf "%s:%s@%s" .repository .tag .digest -}}
{{- else -}}
{{- printf "%s:%s" .repository .tag -}}
{{- end -}}
{{- end -}}

{{/* Where registry.yaml is mounted. */}}
{{- define "mockly-registry.configDir" -}}/etc/mockly-registry{{- end -}}
{{- define "mockly-registry.configFile" -}}{{ include "mockly-registry.configDir" . }}/registry.yaml{{- end -}}

{{/*
The server's `storage` directory: a directory below the volume's mount point,
not the mount point itself, so a filesystem's lost+found never sits inside the
served tree or the backup.
*/}}
{{- define "mockly-registry.storageDir" -}}
{{- $mount := .Values.persistence.mountPath | trimSuffix "/" -}}
{{- if .Values.persistence.subDirectory -}}
{{- printf "%s/%s" $mount (.Values.persistence.subDirectory | trimAll "/") -}}
{{- else -}}
{{- $mount -}}
{{- end -}}
{{- end -}}

{{- define "mockly-registry.claimName" -}}
{{- .Values.persistence.existingClaim | default (printf "%s-data" (include "mockly-registry.fullname" .)) -}}
{{- end -}}

{{/* The pod must outlive the server's own shutdown grace. */}}
{{- define "mockly-registry.terminationGracePeriodSeconds" -}}
{{- $grace := int .Values.registry.shutdownGraceSeconds -}}
{{- if kindIs "invalid" .Values.terminationGracePeriodSeconds -}}
{{- add $grace 10 -}}
{{- else -}}
{{- $t := int .Values.terminationGracePeriodSeconds -}}
{{- if le $t $grace -}}
{{- fail (printf "terminationGracePeriodSeconds (%d) must be greater than registry.shutdownGraceSeconds (%d)" $t $grace) -}}
{{- end -}}
{{- $t -}}
{{- end -}}
{{- end -}}

{{/*
registry.yaml, built from .Values.registry. The server rejects unknown keys, so
every key the chart writes is written here and nowhere else.
*/}}
{{- define "mockly-registry.config" -}}
{{- $r := .Values.registry -}}
{{- $cfg := dict
      "listen" (printf ":%d" (int $r.port))
      "metrics_listen" (printf ":%d" (int $r.metricsPort))
      "storage" (include "mockly-registry.storageDir" .)
      "private" $r.private
      "log_format" $r.logFormat
      "log_level" $r.logLevel
      "trust_proxy" $r.trustProxy
      "shutdown_grace" (printf "%ds" (int $r.shutdownGraceSeconds)) -}}
{{- $tokens := list -}}
{{- range $i, $t := $r.tokens -}}
  {{- if not $t.name -}}
    {{- fail (printf "registry.tokens[%d]: name is required" $i) -}}
  {{- end -}}
  {{- if and $t.sha256 $t.env -}}
    {{- fail (printf "registry.tokens[%d] (%s): set sha256 or env, not both" $i $t.name) -}}
  {{- end -}}
  {{- if not (or $t.sha256 $t.env) -}}
    {{- fail (printf "registry.tokens[%d] (%s): one of sha256 or env is required" $i $t.name) -}}
  {{- end -}}
  {{- $token := dict "name" $t.name -}}
  {{- if $t.sha256 -}}
    {{- $_ := set $token "sha256" $t.sha256 -}}
  {{- else -}}
    {{- $_ := set $token "env" $t.env -}}
  {{- end -}}
  {{- if $t.publish -}}
    {{- $_ := set $token "publish" $t.publish -}}
  {{- end -}}
  {{- $tokens = append $tokens $token -}}
{{- end -}}
{{- $_ := set $cfg "tokens" $tokens -}}
{{- with $r.upstream -}}
  {{- if .url -}}
    {{- $up := dict "url" .url "allow_anonymous_proxy" .allowAnonymousProxy -}}
    {{- if .tokenEnv -}}
      {{- $_ := set $up "token_env" .tokenEnv -}}
    {{- end -}}
    {{- if .namespaces -}}
      {{- $_ := set $up "namespaces" .namespaces -}}
    {{- end -}}
    {{- $_ := set $cfg "upstream" $up -}}
  {{- end -}}
{{- end -}}
{{- toYaml (mergeOverwrite $cfg (deepCopy ($r.extraConfig | default dict))) -}}
{{- end -}}

{{/* True when the rendered config reads a token from the environment. */}}
{{- define "mockly-registry.needsEnvSecret" -}}
{{- $needs := false -}}
{{- range .Values.registry.tokens -}}
  {{- if .env -}}{{- $needs = true -}}{{- end -}}
{{- end -}}
{{- if and .Values.registry.upstream.url .Values.registry.upstream.tokenEnv -}}{{- $needs = true -}}{{- end -}}
{{- if $needs -}}true{{- end -}}
{{- end -}}
