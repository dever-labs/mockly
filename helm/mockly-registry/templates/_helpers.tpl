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
app.kubernetes.io/version: {{ include "mockly-registry.imageTag" . | default .Chart.AppVersion | quote }}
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

{{/*
The Mockly version the chart runs: image.tag, otherwise the chart's appVersion.
Empty when neither says anything: in a git checkout appVersion is the
placeholder 0.0.0, which is not an image that exists.
*/}}
{{- define "mockly-registry.imageTag" -}}
{{- if .Values.image.tag -}}
{{- .Values.image.tag -}}
{{- else if ne .Chart.AppVersion "0.0.0" -}}
{{- .Chart.AppVersion -}}
{{- end -}}
{{- end -}}

{{/*
repository:tag[@digest]. The tag stays in the reference when a digest is set;
with a digest and no tag it is repository@digest. With neither, a chart from a
git checkout has nothing to run and refuses to render.
*/}}
{{- define "mockly-registry.image" -}}
{{- $tag := include "mockly-registry.imageTag" . -}}
{{- if and $tag .Values.image.digest -}}
{{- printf "%s:%s@%s" .Values.image.repository $tag .Values.image.digest -}}
{{- else if $tag -}}
{{- printf "%s:%s" .Values.image.repository $tag -}}
{{- else if .Values.image.digest -}}
{{- printf "%s@%s" .Values.image.repository .Values.image.digest -}}
{{- else -}}
{{- fail (printf "no image version: this chart was not packaged by a release (appVersion is the placeholder %s), so set image.tag to a released Mockly version (for example --set image.tag=0.18.0) or image.digest; or install a released chart from oci://ghcr.io/dever-labs/charts/mockly-registry, which runs the image of its own version" .Chart.AppVersion) -}}
{{- end -}}
{{- end -}}

{{/*
GOMEMLIMIT for the registry: goMemLimit.percent of the container's memory
limit, in bytes. Empty when there is no limit, or when the limit is written in a
form this does not read (an exponent, say); the Deployment then passes the limit
itself through the downward API.
*/}}
{{- define "mockly-registry.goMemLimitBytes" -}}
{{- $limit := "" -}}
{{- with .Values.resources -}}{{- with .limits -}}{{- with .memory -}}{{- $limit = toString . -}}{{- end -}}{{- end -}}{{- end -}}
{{- $units := dict "" 1 "k" 1000 "M" 1000000 "G" 1000000000 "T" 1000000000000 "Ki" 1024 "Mi" 1048576 "Gi" 1073741824 "Ti" 1099511627776 -}}
{{- if regexMatch "^[0-9]+(\\.[0-9]+)?(k|M|G|T|Ki|Mi|Gi|Ti)?$" $limit -}}
{{- $number := regexFind "^[0-9]+(\\.[0-9]+)?" $limit -}}
{{- $unit := trimPrefix $number $limit -}}
{{- mulf (float64 $number) (get $units $unit) (divf (float64 .Values.goMemLimit.percent) 100.0) | floor | int64 -}}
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
{{- /* Limits. Helm reads numbers from values as float64, which toYaml could
       write in exponent notation (1.2e+10) that the server would not parse,
       so integers and byte sizes are written out here. */ -}}
{{- $l := $r.limits | default dict -}}
{{- range $key, $field := dict
      "max_connections" "maxConnections"
      "max_concurrent_uploads" "maxConcurrentUploads"
      "max_versions_per_pack" "maxVersionsPerPack" -}}
  {{- if hasKey $l $field -}}
    {{- $_ := set $cfg $key (int64 (index $l $field)) -}}
  {{- end -}}
{{- end -}}
{{- /* Written only when it is not the server's default (2): config scanners
       (Trivy KSV-0109) take a ConfigMap line "<anything>_token: <value>" for a
       stored secret. */ -}}
{{- if and (hasKey $l "maxConcurrentUploadsPerToken") (ne (int64 $l.maxConcurrentUploadsPerToken) 2) -}}
  {{- $_ := set $cfg "max_concurrent_uploads_per_token" (int64 $l.maxConcurrentUploadsPerToken) -}}
{{- end -}}
{{- range $key, $field := dict
      "min_transfer_rate" "minTransferRate"
      "min_free_bytes" "minFreeBytes"
      "max_storage_bytes" "maxStorageBytes"
      "max_namespace_bytes" "maxNamespaceBytes" -}}
  {{- if hasKey $l $field -}}
    {{- $v := index $l $field -}}
    {{- $_ := set $cfg $key (ternary (toString $v) (int64 $v) (kindIs "string" $v)) -}}
  {{- end -}}
{{- end -}}
{{- with $l.maxUploadDuration -}}
  {{- $_ := set $cfg "max_upload_duration" (toString .) -}}
{{- end -}}
{{- if $r.tokensFile.enabled -}}
  {{- /* The tokens live in a ConfigMap of their own, which the server reloads
         when it changes; this file (and so checksum/config) doesn't hold them. */ -}}
  {{- $_ := set $cfg "tokens" list -}}
  {{- $_ := set $cfg "tokens_file" (include "mockly-registry.tokensFile" .) -}}
{{- else -}}
  {{- $_ := set $cfg "tokens" (include "mockly-registry.tokens" . | fromYaml).tokens -}}
{{- end -}}
{{- with $r.upstream -}}
  {{- if .url -}}
    {{- $up := dict "url" .url "allow_anonymous_proxy" .allowAnonymousProxy -}}
    {{- if .tokenEnv -}}
      {{- $_ := set $up "token_env" .tokenEnv -}}
    {{- end -}}
    {{- if .namespaces -}}
      {{- $_ := set $up "namespaces" .namespaces -}}
    {{- end -}}
    {{- with .indexTTL -}}
      {{- $_ := set $up "index_ttl" (toString .) -}}
    {{- end -}}
    {{- if hasKey . "maxLookupsPerSecond" -}}
      {{- $_ := set $up "max_lookups_per_second" (float64 .maxLookupsPerSecond) -}}
    {{- end -}}
    {{- if hasKey . "honorRemovals" -}}
      {{- $_ := set $up "honor_removals" .honorRemovals -}}
    {{- end -}}
    {{- if hasKey . "maxConcurrentLookups" -}}
      {{- $_ := set $up "max_concurrent_lookups" (int64 .maxConcurrentLookups) -}}
    {{- end -}}
    {{- $_ := set $cfg "upstream" $up -}}
  {{- end -}}
{{- end -}}
{{- toYaml (mergeOverwrite $cfg (deepCopy ($r.extraConfig | default dict))) -}}
{{- end -}}

{{/*
The tokens, as the YAML document "tokens: [...]": what registry.yaml holds
inline, or, with registry.tokensFile.enabled, the tokens ConfigMap.
*/}}
{{- define "mockly-registry.tokens" -}}
{{- $tokens := list -}}
{{- range $i, $t := .Values.registry.tokens -}}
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
  {{- /* An empty read list means something (only the publish namespaces). */ -}}
  {{- if hasKey $t "read" -}}
    {{- $_ := set $token "read" ($t.read | default list) -}}
  {{- end -}}
  {{- with $t.expires -}}
    {{- $_ := set $token "expires" (toString .) -}}
  {{- end -}}
  {{- if $t.admin -}}
    {{- $_ := set $token "admin" true -}}
  {{- end -}}
  {{- $tokens = append $tokens $token -}}
{{- end -}}
{{- toYaml (dict "tokens" $tokens) -}}
{{- end -}}

{{/* Where the tokens ConfigMap is mounted (a directory: no subPath, so the
     kubelet's updates reach the pod), and the file the server reads. */}}
{{- define "mockly-registry.tokensDir" -}}/etc/mockly-registry-tokens{{- end -}}
{{- define "mockly-registry.tokensFile" -}}{{ include "mockly-registry.tokensDir" . }}/access.yaml{{- end -}}

{{/* True when the rendered config reads a token from the environment. */}}
{{- define "mockly-registry.needsEnvSecret" -}}
{{- $needs := false -}}
{{- range .Values.registry.tokens -}}
  {{- if .env -}}{{- $needs = true -}}{{- end -}}
{{- end -}}
{{- if and .Values.registry.upstream.url .Values.registry.upstream.tokenEnv -}}{{- $needs = true -}}{{- end -}}
{{- if $needs -}}true{{- end -}}
{{- end -}}
