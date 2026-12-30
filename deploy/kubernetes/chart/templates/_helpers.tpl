{{/* Common template helpers for CubeSandbox chart. */}}
{{- define "cube.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "cube.fullname" -}}
{{- if .Values.fullnameOverride -}}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- $name := default .Chart.Name .Values.nameOverride -}}
{{- if contains $name .Release.Name -}}
{{- .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{- define "cube.labels" -}}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | quote }}
app.kubernetes.io/name: {{ include "cube.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end -}}

{{- define "cube.requireLifecycleDrain" -}}
{{- range .items -}}
{{- $labels := .metadata.labels | default dict -}}
{{- if and (eq (index $labels "app.kubernetes.io/instance") $.release.Name) (eq (index $labels "app.kubernetes.io/component") "lifecycle-manager") -}}
{{- fail (printf "upgrade blocked: %s/%s still exists in namespace %s. Stop and drain the previous lifecycle executor, remove its Deployment with foreground propagation, and wait for its ReplicaSets and Pods to disappear before upgrading" $.kind .metadata.name $.release.Namespace) -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{- define "cube.selectorLabels" -}}
app.kubernetes.io/name: {{ include "cube.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{- /*
Render "<repository>:<tag>" for an image dict. Legacy helper used everywhere
in the chart. Does NOT apply global.imageRegistry; call sites for
Cube-owned images should use `cube.cubeImage` instead.
*/}}
{{- define "cube.image" -}}
{{- printf "%s:%s" .repository .tag -}}
{{- end -}}

{{- /*
Official Cube TCR hosts that global.imageRegistry may rewrite.
*/}}
{{- define "cube.officialImageRegistries" -}}
cube-sandbox-int.tencentcloudcr.com,cube-sandbox-cn.tencentcloudcr.com
{{- end -}}

{{- /*
Render "<repository>:<tag>" for a Cube-owned image. Call as:
  include "cube.cubeImage" (dict "image" .Values.images.master "context" $)
When global.imageRegistry is set, the leading host of .repository is
rewritten to it — but only if it is an official Cube TCR host
(cube.officialImageRegistries); other repositories render unchanged.
Without it the output is identical to cube.image.
*/}}
{{- define "cube.cubeImage" -}}
{{- $image := .image -}}
{{- $ctx := .context -}}
{{- $repo := $image.repository -}}
{{- $override := (default (dict) $ctx.Values.global).imageRegistry | default "" -}}
{{- $host := index (splitList "/" $repo) 0 -}}
{{- $official := splitList "," (include "cube.officialImageRegistries" .context) -}}
{{- if and $override (has $host $official) -}}
  {{- $parts := splitList "/" $repo -}}
  {{- if gt (len $parts) 1 -}}
    {{- $repo = printf "%s/%s" (trimSuffix "/" $override) (join "/" (rest $parts)) -}}
  {{- else -}}
    {{- $repo = printf "%s/%s" (trimSuffix "/" $override) $repo -}}
  {{- end -}}
{{- end -}}
{{- printf "%s:%s" $repo $image.tag -}}
{{- end -}}

{{- define "cube.timezoneEnv" -}}
{{- with .Values.global.timezone }}
- name: TZ
  value: {{ . | quote }}
{{- end }}
{{- end -}}

{{- define "cube.controlPlanePlacement" -}}
{{- with .Values.placement.controlPlane.nodeSelector }}
nodeSelector:
  {{- toYaml . | nindent 2 }}
{{- end }}
{{- with .Values.placement.controlPlane.tolerations }}
tolerations:
  {{- toYaml . | nindent 2 }}
{{- end }}
{{- end -}}

{{- define "cube.computePlacement" -}}
{{- with .Values.placement.compute.nodeSelector }}
nodeSelector:
  {{- toYaml . | nindent 2 }}
{{- end }}
{{- with .Values.placement.compute.affinity }}
affinity:
  {{- toYaml . | nindent 2 }}
{{- end }}
{{- with .Values.placement.compute.tolerations }}
tolerations:
  {{- toYaml . | nindent 2 }}
{{- end }}
{{- end -}}

{{- /* Helm tests except node-runtime-test: both plane taints, no nodeSelector. */ -}}
{{- define "cube.testPlacement" -}}
{{- $tolerations := concat (.Values.placement.controlPlane.tolerations | default list) (.Values.placement.compute.tolerations | default list) -}}
{{- with $tolerations }}
tolerations:
  {{- toYaml . | nindent 2 }}
{{- end }}
{{- end -}}

{{- define "cube.pvmPlacement" -}}
{{- $root := . -}}
{{- $gateEnabled := eq (include "cube.startupGateEnabled" .) "true" -}}
{{- with .Values.placement.pvm.nodeSelector }}
nodeSelector:
  {{- toYaml . | nindent 2 }}
{{- end }}
{{- with .Values.placement.pvm.affinity }}
affinity:
  {{- toYaml . | nindent 2 }}
{{- end }}
{{- if .Values.placement.pvm.tolerations }}
tolerations:
  {{- toYaml .Values.placement.pvm.tolerations | nindent 2 }}
  {{- if $gateEnabled }}
  - key: {{ $root.Values.bootstrap.pvmHostKernel.startupGate.taintKey }}
    operator: Exists
    effect: {{ $root.Values.bootstrap.pvmHostKernel.startupGate.effect }}
  {{- end }}
{{- else if $gateEnabled }}
tolerations:
  - key: {{ $root.Values.bootstrap.pvmHostKernel.startupGate.taintKey }}
    operator: Exists
    effect: {{ $root.Values.bootstrap.pvmHostKernel.startupGate.effect }}
{{- end }}
{{- end -}}

{{/* Shared env for cube-node-pvm init + hold (fingerprint + gate identity). */}}
{{- define "cube.pvmHostCommonEnv" -}}
- name: NODE_NAME
  valueFrom:
    fieldRef:
      fieldPath: spec.nodeName
- name: POD_NAMESPACE
  valueFrom:
    fieldRef:
      fieldPath: metadata.namespace
- name: HOST_ROOT
  value: /host
- name: STATE_DIR
  value: {{ .Values.hostPaths.bootstrapState | quote }}
- name: PVM_ENABLED
  value: "1"
- name: DESIRED_KERNEL_PATTERN
  value: {{ .Values.bootstrap.pvmHostKernel.desiredKernelPattern | quote }}
- name: KERNEL_BOOT_ARGS
  value: {{ .Values.bootstrap.pvmHostKernel.bootArgs | quote }}
- name: STARTUP_GATE_ENABLED
  value: {{ ternary "true" "false" .Values.bootstrap.pvmHostKernel.startupGate.enabled | quote }}
- name: STARTUP_GATE_TAINT_KEY
  value: {{ .Values.bootstrap.pvmHostKernel.startupGate.taintKey | quote }}
- name: STARTUP_GATE_TAINT_EFFECT
  value: {{ .Values.bootstrap.pvmHostKernel.startupGate.effect | quote }}
{{- end -}}

{{/* Proxy Service FQDN and cluster-DNS enablement helpers. */}}

{{- define "cube.nodeServiceAccountName" -}}
{{- if .Values.serviceAccount.create -}}
{{- printf "%s-node" (include "cube.fullname" .) -}}
{{- else -}}
{{- default "default" .Values.serviceAccount.name -}}
{{- end -}}
{{- end -}}

{{- define "cube.releaseIdentityHash" -}}
{{- printf "%s/%s" .Release.Namespace .Release.Name | sha256sum | trunc 10 -}}
{{- end -}}

{{- define "cube.nodeClusterRoleName" -}}
{{- $base := include "cube.fullname" . | trunc 41 | trimSuffix "-" -}}
{{- printf "cube-node-%s-%s" $base (include "cube.releaseIdentityHash" .) -}}
{{- end -}}

{{- define "cube.masterName" -}}
{{- printf "%s-master" (include "cube.fullname" .) -}}
{{- end -}}

{{- define "cube.opsAgentName" -}}
{{- printf "%s-ops-agent" (include "cube.fullname" .) -}}
{{- end -}}

{{- /*
ops-agent deploys on compute nodes whenever a CubeOps endpoint is reachable:
the built-in control plane, or an external one (compute-only mode).
*/ -}}
{{- define "cube.opsAgentEnabled" -}}
{{- if and .Values.cubeNode.enabled (or (eq (include "cube.opsEnabled" .) "true") .Values.externalControlPlane.enabled) -}}true{{- else -}}false{{- end -}}
{{- end -}}

{{- define "cube.apiName" -}}
{{- printf "%s-api" (include "cube.fullname" .) -}}
{{- end -}}

{{- define "cube.templateCenterName" -}}
{{- printf "%s-templatecenter" (include "cube.fullname" .) -}}
{{- end -}}

{{- define "cube.trustedCaConfigMapName" -}}
{{- printf "%s-trusted-ca" (include "cube.fullname" .) -}}
{{- end -}}

{{- define "cube.cubemastercliName" -}}
{{- printf "%s-cubemastercli" (include "cube.fullname" .) -}}
{{- end -}}

{{- define "cube.cubeopscliName" -}}
{{- printf "%s-cubeopscli" (include "cube.fullname" .) -}}
{{- end -}}

{{- define "cube.webuiName" -}}
{{- printf "%s-webui" (include "cube.fullname" .) -}}
{{- end -}}

{{- define "cube.opsName" -}}
{{- printf "%s-ops" (include "cube.fullname" .) -}}
{{- end -}}

{{- define "cube.opsEnabled" -}}
{{- $ops := default dict .Values.cubeOps -}}
{{- if and .Values.controlPlane.enabled (dig "enabled" true $ops) -}}true{{- else -}}false{{- end -}}
{{- end -}}

{{- define "cube.opsDefaultPausedReleaseRatio" -}}
{{- $ops := default dict .Values.cubeOps -}}
{{- $raw := index $ops "defaultPausedReleaseRatio" -}}
{{- $str := "" -}}
{{- if not (kindIs "invalid" $raw) -}}
{{- $str = trim (toString $raw) -}}
{{- end -}}
{{- if ne $str "" -}}
{{- $str -}}
{{- else -}}
{{- $liveOps := lookup "apps/v1" "Deployment" .Release.Namespace (include "cube.opsName" .) -}}
{{- if $liveOps -}}
{{- $liveRatio := "" -}}
{{- range (dig "spec" "template" "spec" "containers" (list) $liveOps) -}}
{{- if eq (.name | default "") "cube-ops" -}}
{{- range (.env | default list) -}}
{{- if eq (.name | default "") "CUBE_OPS_DEFAULT_PAUSED_RELEASE_RATIO" -}}
{{- $liveRatio = trim (toString (.value | default "")) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- if ne $liveRatio "" -}}
{{- $liveRatio -}}
{{- else -}}
0
{{- end -}}
{{- else if or ((.Values.cubeCubestor).enabled) ((.Values.cubeJuiceFS).enabled) -}}
1
{{- else -}}
0
{{- end -}}
{{- end -}}
{{- end -}}

{{- define "cube.opsFQDN" -}}
{{- printf "%s.%s.svc.%s" (include "cube.opsName" .) .Release.Namespace (include "cube.clusterDomain" .) -}}
{{- end -}}

{{- define "cube.opsUpstream" -}}
{{- $override := dig "opsUpstream" "" (default dict .Values.webui) | trimSuffix "/" -}}
{{- if $override -}}
{{- $override -}}
{{- else -}}
{{- printf "http://%s:%v" (include "cube.opsFQDN" .) .Values.cubeOps.service.port -}}
{{- end -}}
{{- end -}}

{{- define "cube.webuiProxyUpstream" -}}
{{- $override := dig "proxyUpstream" "" (default dict .Values.webui) | trimSuffix "/" -}}
{{- if $override -}}
{{- $override -}}
{{- else if eq (include "cube.proxyEnabled" .) "true" -}}
{{- printf "http://%s:%v" (include "cube.proxyServiceFQDN" .) .Values.cubeProxy.ports.http.containerPort -}}
{{- else -}}
{{- "" -}}
{{- end -}}
{{- end -}}

{{/*
WebUI OpenResty config: static SPA + /opsapi|/cubeapi/v1/SDK → CubeOps, optional /sandbox/ → CubeProxy.
Rendered into cube-webui-config and checksum'd so edits roll the Deployment.
*/}}
{{- define "cube.webuiNginxConf" -}}
{{- $opsUpstream := include "cube.opsUpstream" . -}}
{{- $proxyUpstream := include "cube.webuiProxyUpstream" . -}}
worker_processes auto;

events {
    worker_connections 1024;
}

http {
    include /usr/local/openresty/nginx/conf/mime.types;
    default_type application/octet-stream;

    sendfile on;
    tcp_nopush on;
    tcp_nodelay on;
    keepalive_timeout 65;

    gzip on;
    gzip_types text/plain text/css application/javascript application/json application/xml;

    map $http_upgrade $connection_upgrade {
        default upgrade;
        ''      '';
    }

    server {
        listen 80;
        server_name _;

        root /usr/share/nginx/html;
        index index.html;

        location = /cubeapi {
            return 308 /cubeapi/;
        }

        {{- if $proxyUpstream }}
        location ^~ /sandbox/ {
            proxy_http_version 1.1;
            proxy_set_header Host $host;
            proxy_set_header X-Real-IP $remote_addr;
            proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
            proxy_set_header X-Forwarded-Proto $scheme;
            proxy_set_header Upgrade $http_upgrade;
            proxy_set_header Connection $connection_upgrade;
            proxy_read_timeout 7206s;
            proxy_send_timeout 7206s;

            proxy_pass {{ $proxyUpstream }};
        }
        {{- end }}

        location /opsapi/ {
            proxy_http_version 1.1;
            proxy_set_header Host $host;
            proxy_set_header X-Real-IP $remote_addr;
            proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
            proxy_set_header X-Forwarded-Proto $scheme;
            client_max_body_size 8g;
            proxy_request_buffering off;
            proxy_read_timeout 1800s;
            proxy_send_timeout 1800s;

            proxy_pass {{ $opsUpstream }}/api/;
        }

        location /cubeapi/v1/ {
            proxy_http_version 1.1;
            proxy_set_header Host $host;
            proxy_set_header X-Real-IP $remote_addr;
            proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
            proxy_set_header X-Forwarded-Proto $scheme;
            client_max_body_size 8g;
            proxy_read_timeout 1800s;
            proxy_send_timeout 1800s;

            rewrite ^/cubeapi/v1/(.*)$ /api/v1/sdk/$1 break;
            proxy_pass {{ $opsUpstream }};
        }

        location = /health {
            proxy_pass {{ $opsUpstream }}/health;
        }

        location ~ ^/(sandboxes|v2/sandboxes|templates|snapshots) {
            if ($http_authorization = "") {
                return 418;
            }
            add_header Vary "Authorization" always;
            add_header Cache-Control "no-store" always;
            proxy_http_version 1.1;
            proxy_set_header Host $host;
            proxy_set_header X-Real-IP $remote_addr;
            proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
            proxy_set_header X-Forwarded-Proto $scheme;
            client_max_body_size 8g;
            proxy_read_timeout 1800s;
            proxy_send_timeout 1800s;

            rewrite ^/(.*)$ /api/v1/sdk/$1 break;
            proxy_pass {{ $opsUpstream }};
        }

        error_page 418 = @spa_fallback;
        location @spa_fallback {
            root /usr/share/nginx/html;
            try_files /index.html =404;
            add_header Vary "Authorization" always;
            add_header Cache-Control "no-store, no-cache, must-revalidate" always;
        }

        location /assets/ {
            try_files $uri =404;
            expires 1y;
            add_header Cache-Control "public, immutable";
        }

        location / {
            try_files $uri $uri/ /index.html;
        }
    }
}
{{- end -}}

{{- define "cube.nodeName" -}}
{{- printf "%s-node" (include "cube.fullname" .) -}}
{{- end -}}

{{- define "cube.nodeInstallerName" -}}
{{- printf "%s-node-installer" (include "cube.fullname" .) -}}
{{- end -}}

{{- define "cube.nodeBootstrapName" -}}
{{- printf "%s-node-bootstrap" (include "cube.fullname" .) -}}
{{- end -}}

{{- define "cube.nodePvmName" -}}
{{- printf "%s-node-pvm" (include "cube.fullname" .) -}}
{{- end -}}

{{- define "cube.proxyName" -}}
{{- printf "%s-proxy" (include "cube.fullname" .) -}}
{{- end -}}

{{- define "cube.proxyEnabled" -}}
{{- if and .Values.cubeProxy.enabled (or .Values.controlPlane.enabled (not .Values.externalControlPlane.enabled)) -}}true{{- else -}}false{{- end -}}
{{- end -}}

{{- define "cube.proxyServiceFQDN" -}}
{{- printf "%s.%s.svc.%s" (include "cube.proxyName" .) .Release.Namespace (include "cube.clusterDomain" .) -}}
{{- end -}}

{{- define "cube.configureClusterDNS" -}}
{{- if and .Values.cubeProxy.configureClusterDNS (eq (include "cube.proxyEnabled" .) "true") -}}true{{- else -}}false{{- end -}}
{{- end -}}

{{- define "cube.cubemastercliEnabled" -}}
{{- $cubemastercli := default dict .Values.cubemastercli -}}
{{- if and (dig "enabled" true $cubemastercli) (or .Values.controlPlane.enabled .Values.externalControlPlane.enabled) -}}true{{- else -}}false{{- end -}}
{{- end -}}

{{- define "cube.cubeopscliEnabled" -}}
{{- $cubeopscli := default dict .Values.cubeopscli -}}
{{- if and (dig "enabled" true $cubeopscli) (or (eq (include "cube.opsEnabled" .) "true") .Values.externalControlPlane.enabled) -}}true{{- else -}}false{{- end -}}
{{- end -}}

{{- define "cube.mysqlName" -}}
{{- printf "%s-mysql" (include "cube.fullname" .) -}}
{{- end -}}

{{- define "cube.redisName" -}}
{{- printf "%s-redis" (include "cube.fullname" .) -}}
{{- end -}}

{{- define "cube.minioName" -}}
{{- printf "%s-minio" (include "cube.fullname" .) -}}
{{- end -}}

{{- define "cube.secretName" -}}
{{- printf "%s-secret" (include "cube.fullname" .) -}}
{{- end -}}

{{- define "cube.masterConfigSecretName" -}}
{{- printf "%s-master-config" (include "cube.fullname" .) -}}
{{- end -}}

{{/*
Cluster default restart policy rendered into CubeMaster's cubelet_conf.
Empty or unset falls back to OnFailure, matching CubeMaster's default.
*/}}
{{- define "cube.masterDefaultRestartPolicy" -}}
{{- $raw := dig "defaultRestartPolicy" "" (default dict ((.Values.controlPlane).master)) -}}
{{- $policy := "" -}}
{{- if not (kindIs "invalid" $raw) -}}
{{- $policy = trim (toString $raw) -}}
{{- end -}}
{{- if eq $policy "" -}}
{{- $policy = "OnFailure" -}}
{{- end -}}
{{- if not (has $policy (list "OnFailure" "Never" "Always")) -}}
{{- fail (printf "controlPlane.master.defaultRestartPolicy must be OnFailure, Never, or Always (got %q)" $policy) -}}
{{- end -}}
{{- $policy -}}
{{- end -}}

{{/*
Rendered CubeMaster conf. The master Deployment checksums it so config edits roll Pods.
*/}}
{{- define "cube.masterConf" -}}
{{- tpl (.Files.Get "files/cube-master/conf.yaml") . -}}
{{- end -}}

{{/*
Master and Proxy load the same admin token from the release Secret. Reuse the
persisted key on upgrade unless an explicit rotation was requested.
*/}}
{{- define "cube.adminToken" -}}
{{- if .Values.cubeProxy.adminToken -}}
{{- .Values.cubeProxy.adminToken -}}
{{- else -}}
{{- $existing := lookup "v1" "Secret" .Release.Namespace (include "cube.secretName" .) -}}
{{- if and $existing $existing.data (index $existing.data "cube-admin-token") -}}
{{- index $existing.data "cube-admin-token" | b64dec -}}
{{- else -}}
{{- randAlphaNum 32 -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{- define "cube.templateCenterConfigSecretName" -}}
{{- printf "%s-templatecenter-config" (include "cube.fullname" .) -}}
{{- end -}}

{{/* Keep the callback token source identical in both Deployments. */}}
{{- define "cube.templateCallbackEnv" -}}
{{- $callback := .Values.controlPlane.templateCallback | default dict -}}
- name: CUBE_TEMPLATE_CALLBACK_TOKEN
  valueFrom:
    secretKeyRef:
      {{- if $callback.existingSecret }}
      name: {{ $callback.existingSecret | quote }}
      key: {{ $callback.existingSecretKey | default "token" | quote }}
      {{- else }}
      name: {{ include "cube.secretName" . }}
      key: cube-template-callback-token
      {{- end }}
{{- end -}}

{{/*
cube.templateCallbackToken resolves the chart-managed secret gating CubeTemplateCenter's
build-status callbacks to CubeMaster (POST /internal/template/jobs/:job_id/status;
both sides read it as CUBE_TEMPLATE_CALLBACK_TOKEN). Persisted as the
cube-template-callback-token key in the release Secret, looked up first so
upgrades keep the value stable. Like cube.adminToken, every consumer reads it
via secretKeyRef at runtime rather than from a rendered conf, so there is no
fresh-install double generation.
*/}}
{{- define "cube.templateCallbackToken" -}}
{{- $existing := lookup "v1" "Secret" .Release.Namespace (include "cube.secretName" .) -}}
{{- if and $existing $existing.data (index $existing.data "cube-template-callback-token") -}}
{{- index $existing.data "cube-template-callback-token" | b64dec -}}
{{- else -}}
{{- randAlphaNum 32 -}}
{{- end -}}
{{- end -}}

{{- define "cube.masterStoragePVCName" -}}
{{- if .Values.controlPlane.master.persistence.existingClaim -}}
{{- .Values.controlPlane.master.persistence.existingClaim -}}
{{- else -}}
{{- printf "%s-master-storage" (include "cube.fullname" .) -}}
{{- end -}}
{{- end -}}

{{/* Join a string or list into a comma-separated CubeOps warehouse env value. */}}
{{- define "cube.csvOrString" -}}
{{- if kindIs "string" . -}}
{{- . -}}
{{- else -}}
{{- join "," . -}}
{{- end -}}
{{- end -}}

{{- define "cube.mysqlPVCName" -}}
{{- if .Values.mysql.persistence.existingClaim -}}
{{- .Values.mysql.persistence.existingClaim -}}
{{- else -}}
{{- printf "%s-mysql-data" (include "cube.fullname" .) -}}
{{- end -}}
{{- end -}}

{{- define "cube.redisPVCName" -}}
{{- if .Values.redis.persistence.existingClaim -}}
{{- .Values.redis.persistence.existingClaim -}}
{{- else -}}
{{- printf "%s-redis-data" (include "cube.fullname" .) -}}
{{- end -}}
{{- end -}}

{{- define "cube.minioPVCName" -}}
{{- if .Values.minio.persistence.existingClaim -}}
{{- .Values.minio.persistence.existingClaim -}}
{{- else -}}
{{- printf "%s-minio-data" (include "cube.fullname" .) -}}
{{- end -}}
{{- end -}}

{{/*
Resolve PVC storageClassName for a stateful component (master / mysql / redis / minio).

Call as:
  include "cube.persistenceStorageClassName" (dict "root" . "component" .Values.mysql.persistence)

Precedence:
  1. component.storageClassName if non-empty (always wins)
  2. else persistence.storageClassName (top-level convenience key)
  3. else empty → omit the field so the cluster default StorageClass applies

Do not confuse with storageClass.create / storageClass.name (those create a
chart-owned StorageClass). This helper only picks which SC name a PVC binds to.
*/}}
{{- define "cube.persistenceStorageClassName" -}}
{{- $component := "" -}}
{{- if and .component (hasKey .component "storageClassName") -}}
{{- $component = .component.storageClassName | toString -}}
{{- end -}}
{{- if $component -}}
{{- $component -}}
{{- else if and .root.Values.persistence .root.Values.persistence.storageClassName -}}
{{- .root.Values.persistence.storageClassName | toString -}}
{{- end -}}
{{- end -}}

{{- define "cube.proxyCertSecretName" -}}
{{- if and (eq .Values.cubeProxy.tls.mode "existingSecret") .Values.cubeProxy.tls.existingSecret -}}
{{- .Values.cubeProxy.tls.existingSecret -}}
{{- else if .Values.cubeProxy.tls.secretName -}}
{{- .Values.cubeProxy.tls.secretName -}}
{{- else -}}
{{- printf "%s-proxy-certs" (include "cube.fullname" .) -}}
{{- end -}}
{{- end -}}

{{- define "cube.egressCASecretName" -}}
{{- if and (eq .Values.cubeEgress.ca.mode "existingSecret") .Values.cubeEgress.ca.existingSecret -}}
{{- .Values.cubeEgress.ca.existingSecret -}}
{{- else if .Values.cubeEgress.ca.secretName -}}
{{- .Values.cubeEgress.ca.secretName -}}
{{- else -}}
{{- printf "%s-egress-ca" (include "cube.fullname" .) -}}
{{- end -}}
{{- end -}}

{{- define "cube.volumeCosSecretName" -}}
{{- if .Values.volumeCos.existingSecret -}}
{{- .Values.volumeCos.existingSecret -}}
{{- else if .Values.volumeCos.secretName -}}
{{- .Values.volumeCos.secretName -}}
{{- else -}}
{{- printf "%s-volume-cos" (include "cube.fullname" .) -}}
{{- end -}}
{{- end -}}

{{- define "cube.volumeS3SecretName" -}}
{{- if ((.Values.volumeS3).existingSecret) -}}
{{- .Values.volumeS3.existingSecret -}}
{{- else if ((.Values.volumeS3).secretName) -}}
{{- .Values.volumeS3.secretName -}}
{{- else -}}
{{- printf "%s-volume-s3" (include "cube.fullname" .) -}}
{{- end -}}
{{- end -}}

{{- define "cube.volumeJuicefsConfigMapName" -}}
{{- printf "%s-volume-juicefs-config" (include "cube.fullname" .) | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{/*
Node mount cache; derived from hostPaths.dataCubelet so it always stays on a
host-backed, persistent directory.
*/}}
{{- define "cube.volumeJuicefsCacheDir" -}}
{{- printf "%s/jfs-volume-cache" (trimSuffix "/" .Values.hostPaths.dataCubelet) -}}
{{- end -}}

{{- define "cube.volumeJuicefsConf" -}}
{{- $v := .Values.volumeJuicefs -}}
{{ include "cube.confAssign" (dict "key" "META_URL" "value" (trim (toString ($v.metaURL | default "")))) }}
{{ include "cube.confAssign" (dict "key" "CACHE_DIR" "value" (include "cube.volumeJuicefsCacheDir" .)) }}
{{ include "cube.confAssign" (dict "key" "CACHE_SIZE" "value" $v.cacheSizeMB) }}
{{- if $v.mountOpts }}
{{ include "cube.confAssign" (dict "key" "MOUNT_OPTS" "value" $v.mountOpts) }}
{{- end }}
{{- end -}}

{{- define "cube.volumeJuicefsControllerFullname" -}}
{{- printf "%s-volume-juicefs-controller" (include "cube.fullname" .) | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "cube.volumeJuicefsControllerPort" -}}
9100
{{- end -}}

{{- define "cube.volumeJuicefsControllerEndpoint" -}}
{{- printf "%s.%s.svc.%s:%s" (include "cube.volumeJuicefsControllerFullname" .) .Release.Namespace (include "cube.clusterDomain" .) (include "cube.volumeJuicefsControllerPort" .) -}}
{{- end -}}

{{- define "cube.extraVolumePluginsConfigMapName" -}}
{{- printf "%s-volume-plugins-extra" (include "cube.fullname" .) | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "cube.extraVolumePluginsNodeEnabled" -}}
{{- $_ := include "cube.validateExtraVolumePlugins" . -}}
{{- $vp := default dict .Values.volumePlugins -}}
{{- $extra := default list $vp.extra -}}
{{- if and .Values.cubeNode.enabled (gt (len $extra) 0) -}}true{{- else -}}false{{- end -}}
{{- end -}}

{{- define "cube.validateExtraVolumePlugins" -}}
{{- $rawVP := .Values.volumePlugins -}}
{{- if and (not (kindIs "invalid" $rawVP)) (not (kindIs "map" $rawVP)) -}}
{{- fail "volumePlugins must be a map" -}}
{{- end -}}
{{- $vp := default dict $rawVP -}}
{{- $rawExtra := $vp.extra -}}
{{- if and (not (kindIs "invalid" $rawExtra)) (not (kindIs "slice" $rawExtra)) -}}
{{- fail "volumePlugins.extra must be a list" -}}
{{- end -}}
{{- $extra := default list $rawExtra -}}
{{- $masterEnabled := and .Values.controlPlane.enabled .Values.controlPlane.master.enabled -}}
{{- $nodeEnabled := .Values.cubeNode.enabled -}}
{{- $reserved := dict "s3" true "cos" true "juicefs" true -}}
{{- $seen := dict -}}
{{- range $i, $plugin := $extra -}}
{{- $entry := printf "volumePlugins.extra[%d]" $i -}}
{{- if not (kindIs "map" $plugin) -}}
{{- fail (printf "%s must be a map" $entry) -}}
{{- end -}}
{{- range $k, $_ := $plugin -}}
{{- if eq $k "type" -}}
{{- fail (printf "%s.type is not supported; set socketPath (rpc) or binaryPath (binary) under master and node instead" $entry) -}}
{{- else if not (has $k (list "name" "master" "node")) -}}
{{- fail (printf "%s.%s is not a supported field (allowed: name, master, node)" $entry $k) -}}
{{- end -}}
{{- end -}}
{{- if not (and (kindIs "string" $plugin.name) (regexMatch "^[A-Za-z0-9_-]+$" $plugin.name)) -}}
{{- fail (printf "%s.name must match [A-Za-z0-9_-]+" $entry) -}}
{{- end -}}
{{- $entry = printf "%s (%s)" $entry $plugin.name -}}
{{- if hasKey $reserved $plugin.name -}}
{{- fail (printf "%s uses a reserved volume plugin name" $entry) -}}
{{- end -}}
{{- if hasKey $seen $plugin.name -}}
{{- fail (printf "%s uses a duplicate volume plugin name" $entry) -}}
{{- end -}}
{{- $_ := set $seen $plugin.name true -}}
{{- range $roleSpec := list (dict "name" "master" "required" $masterEnabled) (dict "name" "node" "required" $nodeEnabled) -}}
{{- $role := $roleSpec.name -}}
{{- $present := hasKey $plugin $role -}}
{{- $cfg := index $plugin $role -}}
{{- if and $roleSpec.required (or (not $present) (kindIs "invalid" $cfg)) -}}
{{- fail (printf "%s.%s is required when %s is enabled" $entry $role (ternary "controlPlane.master" "cubeNode" (eq $role "master"))) -}}
{{- end -}}
{{- if and $present (not (kindIs "invalid" $cfg)) -}}
{{- if not (kindIs "map" $cfg) -}}
{{- fail (printf "%s.%s must be a map with socketPath or binaryPath" $entry $role) -}}
{{- end -}}
{{- $allowedKeys := list "socketPath" "binaryPath" -}}
{{- range $k, $_ := $cfg -}}
{{- if not (has $k $allowedKeys) -}}
{{- fail (printf "%s.%s.%s is not a supported field (allowed: %s)" $entry $role $k (join ", " $allowedKeys)) -}}
{{- end -}}
{{- end -}}
{{- $hasSocket := hasKey $cfg "socketPath" -}}
{{- $hasBinary := hasKey $cfg "binaryPath" -}}
{{- if and $hasSocket $hasBinary -}}
{{- fail (printf "%s.%s cannot set both socketPath and binaryPath" $entry $role) -}}
{{- end -}}
{{- if and (not $hasSocket) (not $hasBinary) -}}
{{- fail (printf "%s.%s must set either socketPath or binaryPath" $entry $role) -}}
{{- end -}}
{{- $pathField := ternary "socketPath" "binaryPath" $hasSocket -}}
{{- $path := index $cfg $pathField -}}
{{- if not (and (kindIs "string" $path) $path (not (regexMatch `[[:cntrl:]]|^ | $` $path))) -}}
{{- fail (printf "%s.%s.%s must be a nonempty string without control characters or surrounding spaces" $entry $role $pathField) -}}
{{- end -}}
{{- if and $hasSocket (regexMatch `^[A-Za-z][A-Za-z0-9+.-]*://$` $path) -}}
{{- fail (printf "%s.%s.socketPath must include an address after the scheme" $entry $role) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- range .Values.cubeNode.env -}}
{{- if eq .name "CUBE_EXTRA_VOLUME_PLUGINS_FILE" -}}
{{- fail "cubeNode.env must not override CUBE_EXTRA_VOLUME_PLUGINS_FILE; use volumePlugins.extra" -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{- define "cube.extraVolumePluginsNodeYAML" -}}
{{- $vp := default dict .Values.volumePlugins -}}
volume_plugins:
{{- range (default list $vp.extra) -}}
{{- if and (hasKey . "node") (kindIs "map" .node) }}
  - name: {{ .name | quote }}
    {{- if hasKey .node "socketPath" }}
    type: "rpc"
    socket_path: {{ .node.socketPath | quote }}
    {{- else }}
    type: "binary"
    binary_path: {{ .node.binaryPath | quote }}
    {{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{/* Chart MinIO is explicit: minio.enabled. Only deploys MinIO. */}}
{{- define "cube.minioBuiltinEnabled" -}}
{{- $minio := default dict .Values.minio -}}
{{- if and .Values.controlPlane.enabled (dig "enabled" true $minio) -}}true{{- else -}}false{{- end -}}
{{- end -}}

{{/* Operator-supplied S3 plugin config (not the MinIO bootstrap fill). */}}
{{- define "cube.volumeS3UserProvided" -}}
{{- $volumeS3 := default dict .Values.volumeS3 -}}
{{- if or (ne (($volumeS3.endpoint) | default "") "") (ne (($volumeS3.existingSecret) | default "") "") -}}true{{- else -}}false{{- end -}}
{{- end -}}

{{- define "cube.volumeS3ExternalEnabled" -}}
{{- include "cube.volumeS3UserProvided" . -}}
{{- end -}}

{{- define "cube.volumeS3Enabled" -}}
{{- if or (eq (include "cube.minioBuiltinEnabled" .) "true") (eq (include "cube.volumeS3UserProvided" .) "true") -}}true{{- else -}}false{{- end -}}
{{- end -}}

{{- define "cube.minioEndpoint" -}}
{{- printf "http://%s.%s.svc.%s:%v" (include "cube.minioName" .) .Release.Namespace (include "cube.clusterDomain" .) (.Values.minio.port | default 9000) -}}
{{- end -}}

{{/*
Render a bool env value that defaults to true. Helm's `default` treats
false as empty, so callers must not use `| default true` for these knobs.
*/}}
{{- define "cube.boolEnvDefaultTrue" -}}
{{- if kindIs "bool" . -}}
{{- ternary "true" "false" . -}}
{{- else -}}
true
{{- end -}}
{{- end -}}

{{/*
Control-plane console log switch. Defaults to true when controlPlane.logs (or
its console mapping) is omitted or null. Type-strict: controlPlane.logs and
controlPlane.logs.console must be maps and controlPlane.logs.console.enabled
must be a real boolean; `default dict` must not swallow false or coerce
strings, so invalid shapes fail rendering instead of inverting the value.
*/}}
{{- define "cube.consoleLogsEnabled" -}}
{{- $cp := .Values.controlPlane -}}
{{- if kindIs "invalid" $cp -}}{{- $cp = dict -}}{{- end -}}
{{- if not (kindIs "map" $cp) -}}{{- fail "controlPlane must be a map" -}}{{- end -}}
{{- $logs := $cp.logs -}}
{{- if kindIs "invalid" $logs -}}{{- $logs = dict -}}{{- end -}}
{{- if not (kindIs "map" $logs) -}}{{- fail "controlPlane.logs must be a map" -}}{{- end -}}
{{- $console := $logs.console -}}
{{- if kindIs "invalid" $console -}}{{- $console = dict -}}{{- end -}}
{{- if not (kindIs "map" $console) -}}{{- fail "controlPlane.logs.console must be a map with an enabled boolean" -}}{{- end -}}
{{- $enabled := true -}}
{{- if hasKey $console "enabled" -}}{{- $enabled = $console.enabled -}}{{- end -}}
{{- if not (kindIs "bool" $enabled) -}}{{- fail "controlPlane.logs.console.enabled must be a boolean" -}}{{- end -}}
{{- ternary "true" "false" $enabled -}}
{{- end -}}

{{/*
Return the explicit extra_conf.enable_host_mount from a live CubeMaster conf:
"true", "false", or "" when the key is absent/null (keep it omitted so
CubeMaster's legacy default applies). Fails on malformed YAML or a non-boolean.
*/}}
{{- define "cube.hostMountValueFromConf" -}}
{{- $conf := index . "conf" -}}
{{- $doc := fromYaml $conf -}}
{{- if hasKey $doc "Error" -}}
  {{- fail (printf "cannot parse live cube-master-config conf.yaml: %s" (index $doc "Error")) -}}
{{- end -}}
{{- $extra := index $doc "extra_conf" -}}
{{- if kindIs "invalid" $extra -}}
{{- else if not (kindIs "map" $extra) -}}
  {{- fail "live cube-master-config extra_conf must be a mapping" -}}
{{- else if hasKey $extra "enable_host_mount" -}}
  {{- $selected := index $extra "enable_host_mount" -}}
  {{- if kindIs "invalid" $selected -}}
  {{- else if kindIs "bool" $selected -}}
    {{- ternary "true" "false" $selected -}}
  {{- else -}}
    {{- fail "live cube-master-config extra_conf.enable_host_mount must be a boolean" -}}
  {{- end -}}
{{- end -}}
{{- end -}}

{{/*
Host-mount switch. Fresh installs default to false when hostMount.enabled is
omitted. On a real helm upgrade, if hostMount.enabled is omitted, preserve the
state already rendered into the live cube-master-config Secret: an explicit
true/false is kept, and a pre-switch config without the key stays without the
key (CubeMaster's legacy default applies). Offline/GitOps renders cannot read
the live Secret; set hostMount.enabled explicitly there.
Type-strict: hostMount must be a map and hostMount.enabled must be a real
boolean. A string "false" from --set-string must not enable host binds.
*/}}
{{- define "cube.hostMountEnabled" -}}
{{- $hm := .Values.hostMount -}}
{{- if kindIs "invalid" $hm -}}{{- $hm = dict -}}{{- end -}}
{{- if not (kindIs "map" $hm) -}}{{- fail "hostMount must be a map" -}}{{- end -}}
{{- if hasKey $hm "enabled" -}}
  {{- $enabled := $hm.enabled -}}
  {{- if not (kindIs "bool" $enabled) -}}{{- fail "hostMount.enabled must be a boolean" -}}{{- end -}}
  {{- ternary "true" "false" $enabled -}}
{{- else if .Release.IsUpgrade -}}
  {{- $live := lookup "v1" "Secret" .Release.Namespace (include "cube.masterConfigSecretName" .) -}}
  {{- if and $live (hasKey ($live.data | default dict) "conf.yaml") -}}
    {{- $conf := b64dec (index $live.data "conf.yaml") -}}
    {{- include "cube.hostMountValueFromConf" (dict "conf" $conf) -}}
  {{- else -}}
    {{- fail "hostMount.enabled is unset and the live cube-master-config Secret cannot be read to preserve host-mount on upgrade; set hostMount.enabled explicitly (true or false), or use helm upgrade --dry-run=server for a live preview" -}}
  {{- end -}}
{{- else -}}
  false
{{- end -}}
{{- end -}}

{{/*
cubeOps.s3.endpoint > volumeS3.endpoint > chart MinIO.
*/}}
{{- define "cube.opsS3Endpoint" -}}
{{- $s3 := default dict .Values.cubeOps.s3 -}}
{{- if ne (($s3.endpoint) | default "") "" -}}
{{- $s3.endpoint -}}
{{- else if ne (((.Values.volumeS3).endpoint) | default "") "" -}}
{{- .Values.volumeS3.endpoint -}}
{{- else if eq (include "cube.minioBuiltinEnabled" .) "true" -}}
{{- include "cube.minioEndpoint" . -}}
{{- end -}}
{{- end -}}

{{- define "cube.opsS3NodeEndpoint" -}}
{{- $s3 := default dict .Values.cubeOps.s3 -}}
{{- if ne (($s3.nodeEndpoint) | default "") "" -}}
{{- $s3.nodeEndpoint -}}
{{- else -}}
{{- include "cube.opsS3Endpoint" . -}}
{{- end -}}
{{- end -}}

{{- define "cube.opsS3SecretName" -}}
{{- $s3 := default dict .Values.cubeOps.s3 -}}
{{- if ne (($s3.existingSecret) | default "") "" -}}
{{- $s3.existingSecret -}}
{{- else -}}
{{- include "cube.secretName" . -}}
{{- end -}}
{{- end -}}

{{- define "cube.opsS3Bucket" -}}
{{- $s3 := default dict .Values.cubeOps.s3 -}}
{{- $s3.bucket | default "cube-ops" -}}
{{- end -}}

{{- define "cube.opsS3Region" -}}
{{- $s3 := default dict .Values.cubeOps.s3 -}}
{{- if ne (($s3.region) | default "") "" -}}
{{- $s3.region -}}
{{- else if ne (((.Values.volumeS3).region) | default "") "" -}}
{{- .Values.volumeS3.region -}}
{{- else -}}
us-east-1
{{- end -}}
{{- end -}}

{{/*
Artifact-store S3 env (CUBE_S3_*) for the cube-master and cube-templatecenter
pods when controlPlane.artifactStore.s3Backed=true. These are the exact names
TC's S3Config and CubeMaster's artifact_url_refresh read. Resolution mirrors
the one-click fill: volumeS3.* is the source of truth, chart MinIO the
fallback. AK/SK go through the release Secret (s3-artifact-* keys rendered in
secret.yaml) so they never appear in pod YAML.
*/}}
{{- define "cube.artifactS3Bucket" -}}
{{- $volumeS3 := default dict .Values.volumeS3 -}}
{{- if ne (($volumeS3.bucket) | default "") "" -}}
{{- $volumeS3.bucket -}}
{{- else -}}
{{- (.Values.minio).bucket | default "cube-volumes" -}}
{{- end -}}
{{- end -}}

{{/*
True when global.env already carries a COMPLETE CUBE_S3_* set (operator-managed
S3 env; the chart then injects nothing). Both the modern key names and the
legacy CUBE_S3_ACCESS_KEY / CUBE_S3_SECRET_KEY fallbacks the binaries still
read count as complete.
*/}}
{{- define "cube.globalEnvS3State" -}}
{{- $endpoint := false -}}
{{- $bucket := false -}}
{{- $ak := false -}}
{{- $sk := false -}}
{{- range ((.Values.global).env | default list) -}}
{{- $n := .name | default "" -}}
{{- if eq $n "CUBE_S3_ENDPOINT" }}{{- $endpoint = true -}}{{- end -}}
{{- if eq $n "CUBE_S3_BUCKET" }}{{- $bucket = true -}}{{- end -}}
{{- if or (eq $n "CUBE_S3_ACCESS_KEY_ID") (eq $n "CUBE_S3_ACCESS_KEY") }}{{- $ak = true -}}{{- end -}}
{{- if or (eq $n "CUBE_S3_SECRET_ACCESS_KEY") (eq $n "CUBE_S3_SECRET_KEY") }}{{- $sk = true -}}{{- end -}}
{{- end -}}
{{- if and $endpoint $bucket $ak $sk -}}complete{{- else if $endpoint -}}partial{{- else -}}absent{{- end -}}
{{- end -}}

{{/*
True when the chart can inject a COMPLETE CUBE_S3_* set into the master/TC
pods: endpoint resolvable (volumeS3.endpoint or builtin MinIO) and credentials
available in env-injectable form (volumeS3.accessKeyId + secretAccessKey
rendered into the release Secret, or the builtin MinIO root credentials).
volumeS3.existingSecret ships a volume-s3.conf FILE, not env keys, so it
cannot feed env injection -- combine it with global.env instead.
*/}}
{{- define "cube.artifactS3Injectable" -}}
{{- $volumeS3 := default dict .Values.volumeS3 -}}
{{- $hasPlainCreds := and (ne (($volumeS3.accessKeyId) | default "") "") (ne (($volumeS3.secretAccessKey) | default "") "") -}}
{{- if and (ne (include "cube.volumeS3EffectiveEndpoint" .) "") (or $hasPlainCreds (eq (include "cube.minioBuiltinEnabled" .) "true")) -}}true{{- else -}}false{{- end -}}
{{- end -}}

{{/* Select the last entry for a name, using the same order as the pod. */}}
{{- define "cube.lastEnvEntry" -}}
{{- $entry := dict -}}
{{- range .env -}}
{{- if eq .name $.name -}}{{- $entry = . -}}{{- end -}}
{{- end -}}
{{- toJson $entry -}}
{{- end -}}

{{/* Match the bundled MinIO Service's DNS names, regardless of URL spelling. */}}
{{- define "cube.isBuiltinMinioEndpoint" -}}
{{- $endpoint := .endpoint | trim | lower -}}
{{- $address := regexReplaceAll "^https?://" $endpoint "" -}}
{{- $authority := regexFind "^[^/?#]*" $address -}}
{{- $hostPort := regexReplaceAll "^.*@" $authority "" -}}
{{- $host := regexReplaceAll ":[0-9]*$" $hostPort "" | trimSuffix "." -}}
{{- $service := include "cube.minioName" .root | lower -}}
{{- $namespace := .root.Release.Namespace | lower -}}
{{- $domain := include "cube.clusterDomain" .root | lower | trimSuffix "." -}}
{{- $serviceInNamespace := printf "%s.%s" $service $namespace -}}
{{- $svc := printf "%s.svc" $serviceInNamespace -}}
{{- if has $host (list $service $serviceInNamespace $svc (printf "%s.%s" $svc $domain)) -}}
true
{{- end -}}
{{- end -}}

{{/* Apply the last pod env override. A valueFrom reference is unknown at render time. */}}
{{- define "cube.effectiveEnvValue" -}}
{{- $entry := include "cube.lastEnvEntry" . | fromJson -}}
{{- if $entry -}}
{{- $entry.value | default "" | toString -}}
{{- else -}}
{{- .default | default "" | toString -}}
{{- end -}}
{{- end -}}

{{/* Validate the effective style, preserving the type of Helm values. */}}
{{- define "cube.s3AddressingStyle" -}}
{{- $style := .default -}}
{{- $setting := .setting -}}
{{- $entry := include "cube.lastEnvEntry" . | fromJson -}}
{{- if $entry -}}
{{- $setting = printf "%s %s" .envSetting .name -}}
{{- $style = $entry.value -}}
{{- end -}}
{{- if not (kindIs "invalid" $style) -}}
{{- if not (and (kindIs "string" $style) (has ($style | toString | trim | lower) (list "" "auto" "path" "virtual"))) -}}
{{- fail (printf "%s must be empty, auto, path, or virtual" $setting) -}}
{{- end -}}
{{- $style | trim | lower -}}
{{- end -}}
{{- end -}}

{{/* Render the chart style; operator env entries override it. */}}
{{- define "cube.s3AddressingStyleEnv" -}}
{{- $style := .default | default "" | toString | trim | lower -}}
{{- if $style -}}
- name: {{ .name }}
  value: {{ $style | quote }}
{{- end -}}
{{- end -}}

{{/*
Path style for the artifact store S3 client (CUBE_S3_USE_PATH_STYLE). The
builtin MinIO is only reachable path-style: virtual-host addressing would
resolve <bucket>.cube-minio.<ns>.svc..., which cluster DNS cannot resolve
(the chart already writes -ouse_path_request_style into volume-s3.conf for
the same reason). An external volumeS3 endpoint keeps the binary default
(false = SDK automatic selection) unless the operator sets volumeS3.pathStyle.
An explicit artifactStore.s3AddressingStyle takes precedence in the binaries.
*/}}
{{- define "cube.artifactS3PathStyle" -}}
{{- $volumeS3 := default dict .Values.volumeS3 -}}
{{- if ne (($volumeS3.endpoint) | default "") "" -}}
{{- if hasKey $volumeS3 "pathStyle" -}}
{{- $volumeS3.pathStyle | toString -}}
{{- else -}}
false
{{- end -}}
{{- else -}}
true
{{- end -}}
{{- end -}}

{{/*
The CUBE_S3_* env block rendered into BOTH the cube-master and
cube-templatecenter Deployments. Credentials are injected only when
s3Backed=true and global.env does not already carry the set.
*/}}
{{- define "cube.artifactS3Env" -}}
{{- if and (((.Values.controlPlane.artifactStore).s3Backed) | default false) (eq (include "cube.globalEnvS3State" .) "absent") (eq (include "cube.artifactS3Injectable" .) "true") }}
- name: CUBE_S3_ENDPOINT
  value: {{ include "cube.volumeS3EffectiveEndpoint" . | quote }}
- name: CUBE_S3_BUCKET
  value: {{ include "cube.artifactS3Bucket" . | quote }}
- name: CUBE_S3_USE_PATH_STYLE
  value: {{ include "cube.artifactS3PathStyle" . | quote }}
- name: CUBE_S3_ACCESS_KEY_ID
  valueFrom:
    secretKeyRef:
      name: {{ include "cube.secretName" . }}
      key: s3-artifact-access-key-id
- name: CUBE_S3_SECRET_ACCESS_KEY
  valueFrom:
    secretKeyRef:
      name: {{ include "cube.secretName" . }}
      key: s3-artifact-secret-access-key
{{- end }}
{{- end -}}

{{/*
Effective S3 plugin endpoint. volumeS3.* is the source of truth; when MinIO is
enabled and the operator left volumeS3.endpoint empty, fill from chart MinIO
(same as one-click filling CUBE_S3_* after deploying MinIO).
*/}}
{{- define "cube.volumeS3EffectiveEndpoint" -}}
{{- $volumeS3 := default dict .Values.volumeS3 -}}
{{- if ne (($volumeS3.endpoint) | default "") "" -}}
{{- $volumeS3.endpoint -}}
{{- else if eq (include "cube.minioBuiltinEnabled" .) "true" -}}
{{- include "cube.minioEndpoint" . -}}
{{- end -}}
{{- end -}}

{{/* KEY='value' with ' escaped as '"'"' so bash source of the plugin .conf is safe. */}}
{{- define "cube.confAssign" -}}
{{- $sq := "'\"'\"'" -}}
{{ .key }}='{{ .value | toString | replace "'" $sq }}'
{{- end -}}

{{- define "cube.volumeS3ConfAssign" -}}
{{- include "cube.confAssign" . -}}
{{- end -}}

{{- define "cube.volumeS3ConfBody" -}}
{{- include "cube.volumeS3ConfAssign" (dict "key" "ACCESS_KEY_ID" "value" .accessKeyId) }}
{{ include "cube.volumeS3ConfAssign" (dict "key" "SECRET_ACCESS_KEY" "value" .secretAccessKey) }}
{{ include "cube.volumeS3ConfAssign" (dict "key" "BUCKET" "value" .bucket) }}
{{ include "cube.volumeS3ConfAssign" (dict "key" "ENDPOINT" "value" .endpoint) }}
{{- if .contentEndpoint }}
{{ include "cube.volumeS3ConfAssign" (dict "key" "CONTENT_ENDPOINT" "value" .contentEndpoint) }}
{{- end }}
{{ include "cube.volumeS3ConfAssign" (dict "key" "REGION" "value" .region) }}
{{- if .extraOpts }}
{{ include "cube.volumeS3ConfAssign" (dict "key" "S3FS_EXTRA_OPTS" "value" .extraOpts) }}
{{- end }}
{{- end -}}

{{- define "cube.masterEndpoint" -}}
{{- if .Values.externalControlPlane.enabled -}}
{{- .Values.externalControlPlane.masterEndpoint -}}
{{- else -}}
{{- printf "%s.%s.svc.%s:%v" (include "cube.masterName" .) .Release.Namespace (include "cube.clusterDomain" .) .Values.controlPlane.master.service.port -}}
{{- end -}}
{{- end -}}

{{- define "cube.cubemastercliMasterEndpoint" -}}
{{- if .Values.externalControlPlane.enabled -}}
{{- .Values.externalControlPlane.masterEndpoint -}}
{{- else if and .Values.controlPlane.enabled .Values.controlPlane.master.enabled -}}
{{- include "cube.masterEndpoint" . -}}
{{- end -}}
{{- end -}}

{{- /*
Base URL CubeMaster uses for CUBE_TEMPLATE_CENTER_ADDR, and that TC's reporter
uses in reverse for CUBE_MASTER_ADDR. Always the in-cluster ClusterIP
Service: the optional CLB below is for reaching TC from OUTSIDE the cluster, and
routing control-plane-internal traffic through a load balancer would add a hop
and a failure domain for no benefit.
*/ -}}
{{- define "cube.templateCenterEndpoint" -}}
{{- if and .Values.controlPlane.enabled (not .Values.externalControlPlane.enabled) -}}
{{- printf "http://%s.%s.svc.%s:%v" (include "cube.templateCenterName" .) .Release.Namespace (include "cube.clusterDomain" .) .Values.controlPlane.templateCenter.service.port -}}
{{- end -}}
{{- end -}}

{{- /*
CubeMaster no longer has a templatecenter_enabled switch: every template build
is forwarded to CubeTemplateCenter. This helper is kept only so existing chart
values do not break; it always renders "true" because there is no local build
mode left to gate.
*/ -}}
{{- define "cube.templateCenterEnabledConf" -}}
{{- "true" -}}
{{- end -}}

{{- /*
Claim backing TC's artifact store.

Defaults to CubeMaster's claim, because the two processes MUST see the same
directory: TC writes the ext4 and CubeMaster serves it over
/cube/template/artifact/download (design 9.7). ReadWriteOnce means single NODE,
not single Pod, so co-located Pods can both mount it — which is what the
podAffinity in templatecenter.yaml enforces.
*/ -}}
{{- define "cube.templateCenterStorageClaimName" -}}
{{- if .Values.controlPlane.templateCenter.persistence.existingClaim -}}
{{- .Values.controlPlane.templateCenter.persistence.existingClaim -}}
{{- else -}}
{{- include "cube.masterStoragePVCName" . -}}
{{- end -}}
{{- end -}}


{{- define "cube.cubemastercliMasterAddress" -}}
{{- $endpoint := include "cube.cubemastercliMasterEndpoint" . -}}
{{- $withoutHTTP := trimPrefix "http://" (trimPrefix "https://" $endpoint) -}}
{{- $hostPort := first (splitList "/" $withoutHTTP) -}}
{{- regexReplaceAll ":[0-9]+$" $hostPort "" -}}
{{- end -}}

{{- define "cube.cubemastercliMasterPort" -}}
{{- $endpoint := include "cube.cubemastercliMasterEndpoint" . -}}
{{- $withoutHTTP := trimPrefix "http://" (trimPrefix "https://" $endpoint) -}}
{{- $hostPort := first (splitList "/" $withoutHTTP) -}}
{{- $port := regexFind "[0-9]+$" $hostPort -}}
{{- default "8089" $port -}}
{{- end -}}

{{- define "cube.cubeopscliOpsAddress" -}}
{{- $endpoint := include "cube.opsEndpoint" . -}}
{{- $withoutHTTP := trimPrefix "http://" (trimPrefix "https://" $endpoint) -}}
{{- $hostPort := first (splitList "/" $withoutHTTP) -}}
{{- regexReplaceAll ":[0-9]+$" $hostPort "" -}}
{{- end -}}

{{- define "cube.cubeopscliOpsPort" -}}
{{- $endpoint := include "cube.opsEndpoint" . -}}
{{- $withoutHTTP := trimPrefix "http://" (trimPrefix "https://" $endpoint) -}}
{{- $hostPort := first (splitList "/" $withoutHTTP) -}}
{{- $port := regexFind "[0-9]+$" $hostPort -}}
{{- default "3010" $port -}}
{{- end -}}

{{- define "cube.apiEndpoint" -}}
{{- if .Values.externalControlPlane.enabled -}}
{{- .Values.externalControlPlane.apiEndpoint -}}
{{- else -}}
{{- printf "http://%s.%s.svc.%s:%v" (include "cube.apiName" .) .Release.Namespace (include "cube.clusterDomain" .) .Values.controlPlane.api.service.port -}}
{{- end -}}
{{- end -}}

{{- define "cube.opsEndpoint" -}}
{{- if .Values.externalControlPlane.enabled -}}
{{- .Values.externalControlPlane.opsEndpoint -}}
{{- else -}}
{{- printf "%s.%s.svc.%s:%v" (include "cube.opsName" .) .Release.Namespace (include "cube.clusterDomain" .) .Values.cubeOps.service.port -}}
{{- end -}}
{{- end -}}

{{- /*
opsEndpoint guaranteed to carry an http(s):// scheme. The external value may
already include one, the in-cluster FQDN does not.
*/ -}}
{{- define "cube.opsEndpointHTTP" -}}
{{- $e := include "cube.opsEndpoint" . -}}
{{- if or (hasPrefix "http://" $e) (hasPrefix "https://" $e) -}}
{{- $e -}}
{{- else -}}
{{- printf "http://%s" $e -}}
{{- end -}}
{{- end -}}

{{/*
database.driver selects which connection section the control plane reads:
  mysql    -> mysql.*    (built-in StatefulSet when mysql.host is empty)
  postgres -> postgres.* (external only; the chart never deploys PostgreSQL)
Each engine keeps its own host/port/database/user/password, so no key is
shared between engines and no value is inferred across sections.
*/}}
{{- define "cube.dbDriver" -}}
{{- $driver := ((.Values.database).driver) | default "mysql" -}}
{{- if not (has $driver (list "mysql" "postgres")) -}}
{{- fail (printf "database.driver must be mysql or postgres (got %q)" $driver) -}}
{{- end -}}
{{- $driver -}}
{{- end -}}

{{- define "cube.dbHostRaw" -}}
{{- if eq (include "cube.dbDriver" .) "postgres" -}}
{{- ((.Values.postgres).host) | default "" -}}
{{- else -}}
{{- ((.Values.mysql).host) | default "" -}}
{{- end -}}
{{- end -}}

{{- define "cube.dbHost" -}}
{{- $host := include "cube.dbHostRaw" . -}}
{{- if $host -}}{{ $host }}{{- else -}}{{ include "cube.mysqlName" . }}.{{ .Release.Namespace }}.svc.{{ include "cube.clusterDomain" . }}{{- end -}}
{{- end -}}

{{/* Deprecated alias of cube.dbHost (kept so older includes keep working). */}}
{{- define "cube.mysqlHost" -}}
{{- include "cube.dbHost" . -}}
{{- end -}}

{{- define "cube.dbPort" -}}
{{- if eq (include "cube.dbDriver" .) "postgres" -}}
{{- ((.Values.postgres).port) | default 5432 -}}
{{- else -}}
{{- ((.Values.mysql).port) | default 3306 -}}
{{- end -}}
{{- end -}}

{{- define "cube.dbUser" -}}
{{- if eq (include "cube.dbDriver" .) "postgres" -}}
{{- ((.Values.postgres).user) | default "cube" -}}
{{- else -}}
{{- ((.Values.mysql).user) | default "cube" -}}
{{- end -}}
{{- end -}}

{{- define "cube.dbName" -}}
{{- if eq (include "cube.dbDriver" .) "postgres" -}}
{{- ((.Values.postgres).database) | default "cube_mvp" -}}
{{- else -}}
{{- ((.Values.mysql).database) | default "cube_mvp" -}}
{{- end -}}
{{- end -}}

{{- define "cube.dbPassword" -}}
{{- if eq (include "cube.dbDriver" .) "postgres" -}}
{{- ((.Values.postgres).password) | default "" -}}
{{- else -}}
{{- ((.Values.mysql).password) | default "" -}}
{{- end -}}
{{- end -}}

{{/* Root password only exists for the chart-managed MySQL StatefulSet. */}}
{{- define "cube.dbRootPassword" -}}
{{- ((.Values.mysql).rootPassword) | default "" -}}
{{- end -}}

{{/*
CubeOps / CubeAPI DATABASE_URL. postgres must use a URL scheme;
CUBE_SANDBOX_MYSQL_* alone is always assembled as mysql://.
*/}}
{{- define "cube.databaseURL" -}}
{{- $driver := include "cube.dbDriver" . -}}
{{- $user := include "cube.dbUser" . | urlquery -}}
{{- $pass := include "cube.dbPassword" . | urlquery -}}
{{- $host := include "cube.dbHost" . -}}
{{- $port := include "cube.dbPort" . -}}
{{- $name := include "cube.dbName" . | urlquery -}}
{{- if eq $driver "postgres" -}}
{{- printf "postgresql://%s:%s@%s:%v/%s" $user $pass $host $port $name -}}
{{- else -}}
{{- printf "mysql://%s:%s@%s:%v/%s" $user $pass $host $port $name -}}
{{- end -}}
{{- end -}}

{{- define "cube.mysqlBuiltinEnabled" -}}
{{- /* Built-in StatefulSet is MySQL only; postgres is always external. */ -}}
{{- if and .Values.controlPlane.enabled .Values.mysql.enabled (eq (((.Values.mysql).host) | default "") "") (ne (include "cube.dbDriver" .) "postgres") -}}true{{- else -}}false{{- end -}}
{{- end -}}

{{- define "cube.redisHost" -}}
{{- if .Values.redis.host -}}{{ .Values.redis.host }}{{- else -}}{{ include "cube.redisName" . }}.{{ .Release.Namespace }}.svc.{{ include "cube.clusterDomain" . }}{{- end -}}
{{- end -}}

{{- /* Non-empty redis.masterName selects external Redis Sentinel (skips chart redis). */ -}}
{{- define "cube.redisSentinelEnabled" -}}
{{- if ne (((.Values.redis).masterName) | default "") "" -}}true{{- else -}}false{{- end -}}
{{- end -}}

{{- /* Count non-empty comma-separated sentinel endpoints after trim. */ -}}
{{- define "cube.redisSentinelEndpointCount" -}}
{{- $n := 0 -}}
{{- range $p := splitList "," (((.Values.redis).sentinelNodes) | default "") -}}
{{- if ne ($p | trim) "" -}}{{- $n = add $n 1 -}}{{- end -}}
{{- end -}}
{{- $n -}}
{{- end -}}

{{- define "cube.redisBuiltinEnabled" -}}
{{- if and (or .Values.controlPlane.enabled (eq (include "cube.proxyEnabled" .) "true")) .Values.redis.enabled (not .Values.redis.host) (not .Values.redis.clusterNodes) (ne (include "cube.redisSentinelEnabled" .) "true") -}}true{{- else -}}false{{- end -}}
{{- end -}}

{{- /* Master and TemplateCenter nodes: empty under Cluster or Sentinel. */ -}}
{{- define "cube.redisNodes" -}}
{{- if or .Values.redis.clusterNodes (eq (include "cube.redisSentinelEnabled" .) "true") -}}{{- else -}}{{ printf "%s:%v" (include "cube.redisHost" .) .Values.redis.port }}{{- end -}}
{{- end -}}

{{- /* Logical Redis DB for Master / Proxy / Ops (same instance isolation). */ -}}
{{- define "cube.redisDB" -}}
{{- .Values.redis.db | default 0 | int -}}
{{- end -}}

{{- define "cube.egressNetProbeCommand" -}}
set -e
iface="${CUBE_INGRESS_IFACE:-cube-dev}"
table="${CUBE_EGRESS_NET_ROUTE_TABLE:-100}"
chain="${CUBE_EGRESS_NET_CHAIN:-TRANSPROXY}"
ip link show "${iface}" >/dev/null
http_mark=0xce010000
https_mark=0xce020000
mark_mask=0xffff0000
ip rule show | grep -q "fwmark ${http_mark}/${mark_mask} lookup ${table}"
ip rule show | grep -q "fwmark ${https_mark}/${mark_mask} lookup ${table}"
ip route show table "${table}" | grep -Eq "local (default|0\\.0\\.0\\.0/0) dev lo"
iptables -t mangle -S "${chain}" | grep -q "${http_mark}"
iptables -t mangle -S "${chain}" | grep -q "${https_mark}"
{{- end -}}

{{- define "cube.secretEnabled" -}}
{{- if or (and .Values.controlPlane.enabled (or .Values.controlPlane.master.enabled .Values.controlPlane.api.enabled (eq (include "cube.opsEnabled" .) "true"))) (eq (include "cube.proxyEnabled" .) "true") (eq (include "cube.mysqlBuiltinEnabled" .) "true") (eq (include "cube.redisBuiltinEnabled" .) "true") (eq (include "cube.minioBuiltinEnabled" .) "true") -}}true{{- else -}}false{{- end -}}
{{- end -}}

{{/*
Cluster domain used to build cluster-local DNS names (e.g. cluster.local).
Priority: .Values.global.clusterDomain > .Values.cubeNode.dns.clusterDomain > cluster.local.
Set global.clusterDomain when the cluster is configured with kubelet
--cluster-domain=<something-other-than-cluster.local>.
*/}}
{{- define "cube.clusterDomain" -}}
{{- $global := (default (dict) .Values.global).clusterDomain -}}
{{- $cubeNode := (default (dict) (default (dict) .Values.cubeNode).dns).clusterDomain -}}
{{- default (default "cluster.local" $cubeNode) $global -}}
{{- end -}}

{{/*
Port that CubeAPI binds on, extracted from controlPlane.api.bind (default
"0.0.0.0:3000"). Used for both containerPort and probes so operators can
change bind without editing multiple places.
*/}}
{{- define "cube.apiBindPort" -}}
{{- $bind := default "0.0.0.0:3000" .Values.controlPlane.api.bind -}}
{{- $port := regexFind "[0-9]+$" $bind -}}
{{- default "3000" $port -}}
{{- end -}}

{{/*
Render a Deployment strategy block.

Call with the root context to use controlPlane.deploymentStrategy, or with
(dict "root" $ "strategy" .Values.controlPlane.master.deploymentStrategy) for a
component override. type Recreate omits rollingUpdate (required for single-
replica RWO PVC workloads such as cube-master).
*/}}
{{- define "cube.deploymentStrategy" -}}
{{- $strategy := dict -}}
{{- if hasKey . "Values" -}}
{{- $strategy = .Values.controlPlane.deploymentStrategy -}}
{{- else -}}
{{- $strategy = .strategy | default .root.Values.controlPlane.deploymentStrategy -}}
{{- end -}}
strategy:
  type: {{ required "deploymentStrategy.type is required" $strategy.type }}
{{- if ne ($strategy.type | toString) "Recreate" }}
  rollingUpdate:
    maxUnavailable: {{ $strategy.rollingUpdate.maxUnavailable }}
    maxSurge: {{ $strategy.rollingUpdate.maxSurge }}
{{- end }}
{{- end -}}

{{- define "cube.startupGateEnabled" -}}
{{- if and .Values.cubeNode.enabled .Values.bootstrap.pvmHostKernel.enabled .Values.bootstrap.pvmHostKernel.startupGate.enabled -}}true{{- else -}}false{{- end -}}
{{- end -}}

{{- define "cube.pvmPriorityClassName" -}}
{{- $base := include "cube.fullname" . | trunc 42 | trimSuffix "-" -}}
{{- default (printf "cube-pvm-%s-%s" $base (include "cube.releaseIdentityHash" .)) .Values.bootstrap.pvmHostKernel.startupGate.priorityClassName -}}
{{- end -}}

{{- define "cube.computePriorityClassName" -}}
{{- $base := include "cube.fullname" . | trunc 39 | trimSuffix "-" -}}
{{- printf "cube-compute-%s-%s" $base (include "cube.releaseIdentityHash" .) -}}
{{- end -}}

{{/* Shared dataplane paths used by bootstrap and cubelet. */}}
{{- define "cube.sharedMntPaths" -}}
{{- printf "%s:%s:%s:%s:%s" .Values.hostPaths.dataCubelet .Values.hostPaths.dataCubeShared .Values.hostPaths.dataShared .Values.hostPaths.dataCubeShim .Values.hostPaths.tmpCube -}}
{{- end -}}

{{/*
Big Pod: shared volumeMounts for component install/run containers.
Toolbox is mounted whole at the fixed path.
Dataplane paths intentionally omit Bidirectional propagation: cubelet attaches
them from the node-level anchor mount namespace (master:H, shared:C) so mounts
survive Pod rolling upgrades without propagating back into host PID 1 / systemd.
*/}}
{{- define "cube.nodeToolboxVolumeMounts" -}}
- name: toolbox
  mountPath: /usr/local/services/cubetoolbox
- name: data-cubelet
  mountPath: {{ .Values.hostPaths.dataCubelet }}
- name: data-log
  mountPath: {{ .Values.hostPaths.dataLog }}
- name: data-cube-shim
  mountPath: {{ .Values.hostPaths.dataCubeShim }}
- name: data-snapshot-pack
  mountPath: {{ .Values.hostPaths.dataSnapshotPack }}
- name: data-cube-shared
  mountPath: {{ .Values.hostPaths.dataCubeShared }}
- name: data-shared
  mountPath: {{ .Values.hostPaths.dataShared }}
- name: tmp-cube
  mountPath: {{ .Values.hostPaths.tmpCube }}
- name: run-containerd
  mountPath: /run/containerd
- name: run-vc
  mountPath: /run/vc
- name: cube-pid
  mountPath: /run/cube-node
{{- end -}}

{{- define "cube.nodeDataplaneVolumeMounts" -}}
{{- include "cube.nodeToolboxVolumeMounts" . }}
- name: bootstrap-state
  mountPath: {{ .Values.hostPaths.bootstrapState }}
- name: dev
  mountPath: /dev
# Host /dev/shm.
- name: dev-shm
  mountPath: /dev/shm
- name: sys
  mountPath: /sys
- name: lib-modules
  mountPath: /lib/modules
  readOnly: true
{{- end -}}

{{/*
Privileged securityContext shared by cubelet / placeholder slots.
Must stay identical across frozen Big Pod containers (securityContext is not InPlace).
*/}}
{{- define "cube.nodeDataplaneSecurityContext" -}}
privileged: {{ .Values.security.privileged }}
capabilities:
  add:
    - SYS_ADMIN
    - NET_ADMIN
    - SYS_MODULE
    - SYS_RESOURCE
    - IPC_LOCK
    - SYS_PTRACE
{{- end -}}

{{/*
Installer: toolbox only (no dataplane mounts).
*/}}
{{- define "cube.installerVolumeMounts" -}}
- name: toolbox
  mountPath: /usr/local/services/cubetoolbox
- name: bootstrap-state
  mountPath: {{ .Values.hostPaths.bootstrapState }}
- name: data-cubelet
  mountPath: {{ .Values.hostPaths.dataCubelet }}
{{- end -}}

{{- define "cube.installerComponentEnv" -}}
{{- include "cube.timezoneEnv" . }}
- name: TOOLBOX_ROOT
  value: /usr/local/services/cubetoolbox
- name: IMAGE_ROOT
  value: /opt/cube-image
- name: STATE_DIR
  value: {{ .Values.hostPaths.bootstrapState | quote }}
- name: COMPONENT_VERSIONS_ROOT
  value: {{ printf "%s/root/component_versions" .Values.hostPaths.dataCubelet | quote }}
- name: CUBE_PVM_ENABLE
  value: {{ ternary "1" "0" .Values.cubeNode.pvmGuestKernel.enabled | quote }}
{{- end -}}

{{/*
Bootstrap: host mutation mounts for pvm / node-init.
*/}}
{{- define "cube.bootstrapHostVolumeMounts" -}}
- name: host-root
  mountPath: /host
- name: dev
  mountPath: /dev
- name: sys
  mountPath: /sys
- name: lib-modules
  mountPath: /lib/modules
  readOnly: true
- name: bootstrap-state
  mountPath: {{ .Values.hostPaths.bootstrapState }}
{{- end -}}

{{- define "cube.bootstrapDataVolumeMounts" -}}
- name: data-cubelet
  mountPath: {{ .Values.hostPaths.dataCubelet }}
  mountPropagation: Bidirectional
- name: data-log
  mountPath: {{ .Values.hostPaths.dataLog }}
- name: data-cube-shim
  mountPath: {{ .Values.hostPaths.dataCubeShim }}
  mountPropagation: Bidirectional
- name: data-snapshot-pack
  mountPath: {{ .Values.hostPaths.dataSnapshotPack }}
- name: data-cube-shared
  mountPath: {{ .Values.hostPaths.dataCubeShared }}
  mountPropagation: Bidirectional
- name: data-shared
  mountPath: {{ .Values.hostPaths.dataShared }}
  mountPropagation: Bidirectional
- name: tmp-cube
  mountPath: {{ .Values.hostPaths.tmpCube }}
  mountPropagation: Bidirectional
{{- end -}}

{{- define "cube.bootstrapVolumes" -}}
- name: host-root
  hostPath:
    path: {{ .Values.hostPaths.root }}
- name: dev
  hostPath:
    path: {{ .Values.hostPaths.dev }}
- name: sys
  hostPath:
    path: {{ .Values.hostPaths.sys }}
- name: lib-modules
  hostPath:
    path: {{ .Values.hostPaths.libModules }}
- name: bootstrap-state
  hostPath:
    path: {{ .Values.hostPaths.bootstrapState }}
    type: DirectoryOrCreate
- name: data-cubelet
  hostPath:
    path: {{ .Values.hostPaths.dataCubelet }}
    type: DirectoryOrCreate
- name: data-log
  hostPath:
    path: {{ .Values.hostPaths.dataLog }}
    type: DirectoryOrCreate
- name: data-cube-shim
  hostPath:
    path: {{ .Values.hostPaths.dataCubeShim }}
    type: DirectoryOrCreate
- name: data-snapshot-pack
  hostPath:
    path: {{ .Values.hostPaths.dataSnapshotPack }}
    type: DirectoryOrCreate
- name: data-cube-shared
  hostPath:
    path: {{ .Values.hostPaths.dataCubeShared }}
    type: DirectoryOrCreate
- name: data-shared
  hostPath:
    path: {{ .Values.hostPaths.dataShared }}
    type: DirectoryOrCreate
- name: tmp-cube
  hostPath:
    path: {{ .Values.hostPaths.tmpCube }}
    type: DirectoryOrCreate
{{- end -}}

{{- define "cube.followNodeDns" -}}
{{- $dns := .Values.cubeNode.dns.sandbox -}}
{{- and (eq (toString $dns.followNodeDns) "true") (not $dns.nameservers) -}}
{{- end -}}

{{- define "cube.nodeComponentCommonEnv" -}}
{{- include "cube.timezoneEnv" . }}
- name: TOOLBOX_ROOT
  value: /usr/local/services/cubetoolbox
- name: IMAGE_ROOT
  value: /opt/cube-image
- name: CUBE_PID_DIR
  value: /run/cube-node
- name: STATE_DIR
  value: {{ .Values.hostPaths.bootstrapState | quote }}
- name: CUBE_OPS_ENDPOINT
  value: {{ include "cube.opsEndpoint" . | quote }}
- name: CUBE_MASTER_HTTP_ADDR
  value: {{ include "cube.masterEndpoint" . | quote }}
- name: CUBE_SANDBOX_NODE_ID
  valueFrom:
    fieldRef:
      fieldPath: spec.nodeName
- name: CUBE_SANDBOX_ENDPOINT_IP
  valueFrom:
    fieldRef:
      fieldPath: status.podIP
- name: CUBE_PVM_ENABLE
  value: {{ ternary "1" "0" .Values.cubeNode.pvmGuestKernel.enabled | quote }}
- name: CUBE_SANDBOX_AUTO_DETECT_ETH
  value: {{ .Values.cubeNode.network.autoDetectEthName | quote }}
- name: CUBE_SANDBOX_ETH_NAME
  value: {{ .Values.cubeNode.network.ethName | quote }}
- name: CUBE_SANDBOX_NETWORK_CIDR
  value: {{ .Values.cubeNode.network.cidr | quote }}
- name: CUBE_SANDBOX_NETWORK_MTU
  value: {{ if kindIs "invalid" .Values.cubeNode.network.mtu }}"auto"{{ else }}{{ .Values.cubeNode.network.mtu | toString | quote }}{{ end }}
- name: CUBE_EGRESS_ADMIN_PORT
  value: {{ .Values.cubeEgress.adminPort | quote }}
- name: CUBE_SANDBOX_OPERATOR_ALLOW_OUT
  value: {{ join "," .Values.cubeNode.operatorAllowOut | quote }}
- name: CUBE_SANDBOX_DNS_SERVERS
  {{- if .Values.cubeNode.dns.sandbox.nameservers }}
  value: {{ join "," .Values.cubeNode.dns.sandbox.nameservers | quote }}
  {{- else }}
  value: ""
  {{- end }}
{{- $followDNS := include "cube.followNodeDns" . }}
- name: CUBE_SANDBOX_DNS_FOLLOW_NODE
  value: {{ $followDNS | quote }}
{{- end -}}

{{/*
Selective toolbox sync helper kept for reference / one-off jobs.
Current chart uses per-component /opt/cube-image copy instead.
*/}}
{{- define "cube.stageToolboxScript" -}}
set -euo pipefail
echo "cube.stageToolboxScript is superseded by per-component install containers" >&2
exit 1
{{- end -}}

{{- define "cube.juicefsEnabled" -}}
{{- if ((.Values.cubeJuiceFS).enabled) -}}true{{- else -}}false{{- end -}}
{{- end -}}

{{- define "cube.juicefsName" -}}
{{- printf "%s-juicefs" (include "cube.fullname" .) | trunc 42 | trimSuffix "-" -}}
{{- end -}}

{{- define "cube.juicefsRedisName" -}}
{{- printf "%s-redis" (include "cube.juicefsName" .) | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "cube.juicefsRedisPVCName" -}}
{{- $redis := default dict ((.Values.cubeJuiceFS.metadata).redis) -}}
{{- $persistence := default dict $redis.persistence -}}
{{- if (($persistence.existingClaim) | default "") -}}
{{- $persistence.existingClaim -}}
{{- else -}}
{{- printf "%s-data" (include "cube.juicefsRedisName" .) | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}

{{- define "cube.juicefsRedisPersistenceHash" -}}
{{- $redis := default dict ((.Values.cubeJuiceFS.metadata).redis) -}}
{{- $persistence := default dict $redis.persistence -}}
{{- $spec := dict
  "enabled" ($persistence.enabled)
  "existingClaim" (($persistence.existingClaim) | default "")
  "hostPath" (($persistence.hostPath) | default "")
  "size" (($persistence.size) | default "")
  "storageClassName" (include "cube.persistenceStorageClassName" (dict "root" . "component" $persistence))
  "accessModes" ($persistence.accessModes | default list)
}}
{{- toJson $spec | sha256sum -}}
{{- end -}}

{{- define "cube.juicefsMetadataCredentialHash" -}}
{{- $meta := default dict ((.Values.cubeJuiceFS).metadata) -}}
{{- if ne (($meta.password) | default "") "" -}}
{{- $meta.password | sha256sum -}}
{{- else if ne (($meta.existingSecret) | default "") "" -}}
external-secret
{{- else -}}
generated-secret
{{- end -}}
{{- end -}}

{{- define "cube.juicefsMetadataURL" -}}
{{- $meta := default dict ((.Values.cubeJuiceFS).metadata) -}}
{{- if ne (($meta.url) | default "") "" -}}
{{- $meta.url -}}
{{- else -}}
{{- $db := 0 -}}
{{- if hasKey $meta "database" -}}{{- $db = $meta.database | int -}}{{- end -}}
{{- $redis := default dict $meta.redis -}}
{{- printf "redis://%s.%s.svc.%s:%v/%v" (include "cube.juicefsRedisName" .) .Release.Namespace (include "cube.clusterDomain" .) ($redis.port | default 6379) $db -}}
{{- end -}}
{{- end -}}

{{- define "cube.juicefsBucket" -}}
{{- $storage := default dict ((.Values.cubeJuiceFS).storage) -}}
{{- if ne (($storage.bucket) | default "") "" -}}
{{- $storage.bucket -}}
{{- else -}}
{{- printf "%s/cube-jfs" (trimSuffix "/" (include "cube.minioEndpoint" .)) -}}
{{- end -}}
{{- end -}}

{{- define "cube.juicefsMetadataSecretName" -}}
{{- $meta := default dict ((.Values.cubeJuiceFS).metadata) -}}
{{- if ne (($meta.existingSecret) | default "") "" -}}
{{- $meta.existingSecret -}}
{{- else if ne (($meta.secretName) | default "") "" -}}
{{- $meta.secretName -}}
{{- else -}}
{{- printf "%s-meta" (include "cube.juicefsName" .) -}}
{{- end -}}
{{- end -}}

{{- define "cube.juicefsStorageSecretName" -}}
{{- $storage := default dict ((.Values.cubeJuiceFS).storage) -}}
{{- if ne (($storage.existingSecret) | default "") "" -}}
{{- $storage.existingSecret -}}
{{- else if ne (($storage.secretName) | default "") "" -}}
{{- $storage.secretName -}}
{{- else -}}
{{- printf "%s-storage" (include "cube.juicefsName" .) -}}
{{- end -}}
{{- end -}}

{{- define "cube.juicefsConfigHash" -}}
{{- $meta := default dict ((.Values.cubeJuiceFS).metadata) -}}
{{- $storage := default dict ((.Values.cubeJuiceFS).storage) -}}
{{- $spec := dict
  "enabled" ((.Values.cubeJuiceFS).enabled)
  "image" .Values.images.juicefs
  "volumeName" .Values.cubeJuiceFS.volumeName
  "mountPath" .Values.cubeJuiceFS.mountPath
  "root" .Values.cubeJuiceFS.root
  "cacheDir" .Values.cubeJuiceFS.cacheDir
  "cacheSizeMB" .Values.cubeJuiceFS.cacheSizeMB
  "mountOptions" .Values.cubeJuiceFS.mountOptions
  "metadataURL" (include "cube.juicefsMetadataURL" .)
  "metadataSecret" (include "cube.juicefsMetadataSecretName" .)
  "metadataPasswordKey" (($meta.passwordKey) | default "meta-password")
  "metadataCredentialHash" (include "cube.juicefsMetadataCredentialHash" .)
  "metadataSecretRevision" (($meta.secretRevision) | default "")
  "storageType" (($storage.type) | default "s3")
  "bucket" (include "cube.juicefsBucket" .)
  "storageSecret" (include "cube.juicefsStorageSecretName" .)
  "storageAccessKeyKey" (($storage.accessKeyKey) | default "access-key")
  "storageSecretKeyKey" (($storage.secretKeyKey) | default "secret-key")
}}
{{- toJson $spec | sha256sum -}}
{{- end -}}

{{- define "cube.cubestorControlEnabled" -}}
{{- $cs := .Values.cubeCubestor | default dict -}}
{{- $storage := $cs.storage | default dict -}}
{{- $hasStore := or (eq (include "cube.minioBuiltinEnabled" .) "true") (ne ($storage.bucket | default "") "") -}}
{{- if and .Values.controlPlane.enabled $cs.enabled (or .Values.cubeNode.enabled $hasStore) -}}true{{- else -}}false{{- end -}}
{{- end -}}

{{- define "cube.cubestorEnabled" -}}
{{- $cs := .Values.cubeCubestor | default dict -}}
{{- $storage := $cs.storage | default dict -}}
{{- if and .Values.cubeNode.enabled $cs.enabled (or .Values.controlPlane.enabled (ne ($storage.bucket | default "") "")) -}}true{{- else -}}false{{- end -}}
{{- end -}}

{{- define "cube.cubestorLocalDir" -}}
{{- $val := ((.Values.cubeCubestor).localDir) | default "" -}}
{{- if ne $val "" -}}{{- $val -}}{{- else -}}{{- printf "%s/storage/cubestor/local" (trimSuffix "/" .Values.hostPaths.dataCubelet) -}}{{- end -}}
{{- end -}}

{{- define "cube.cubestorShareDir" -}}
{{- $val := ((.Values.cubeCubestor).shareDir) | default "" -}}
{{- if ne $val "" -}}{{- $val -}}{{- else -}}{{- printf "%s/storage/cubestor/share" (trimSuffix "/" .Values.hostPaths.dataCubelet) -}}{{- end -}}
{{- end -}}

{{- define "cube.cubestorCacheDir" -}}
{{- $val := ((.Values.cubeCubestor).cacheDir) | default "" -}}
{{- if ne $val "" -}}{{- $val -}}{{- else -}}{{- printf "%s/cubestor-jfs-cache" (trimSuffix "/" .Values.hostPaths.dataCubelet) -}}{{- end -}}
{{- end -}}

{{- define "cube.cubestorName" -}}
{{- printf "%s-cubestor" (include "cube.fullname" .) | trunc 42 | trimSuffix "-" -}}
{{- end -}}

{{- define "cube.cubestorRedisName" -}}
{{- printf "%s-redis" (include "cube.cubestorName" .) | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "cube.cubestorRedisPVCName" -}}
{{- $redis := default dict (((.Values.cubeCubestor).metadata).redis) -}}
{{- $persistence := default dict $redis.persistence -}}
{{- if (($persistence.existingClaim) | default "") -}}
{{- $persistence.existingClaim -}}
{{- else -}}
{{- printf "%s-data" (include "cube.cubestorRedisName" .) | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}

{{- define "cube.cubestorRedisPersistenceHash" -}}
{{- $redis := default dict (((.Values.cubeCubestor).metadata).redis) -}}
{{- $persistence := default dict $redis.persistence -}}
{{- $spec := dict
  "enabled" ($persistence.enabled)
  "existingClaim" (($persistence.existingClaim) | default "")
  "hostPath" (($persistence.hostPath) | default "")
  "size" (($persistence.size) | default "")
  "storageClassName" (include "cube.persistenceStorageClassName" (dict "root" . "component" $persistence))
  "accessModes" ($persistence.accessModes | default list)
}}
{{- toJson $spec | sha256sum -}}
{{- end -}}

{{- define "cube.cubestorMetadataCredentialHash" -}}
{{- $meta := default dict ((.Values.cubeCubestor).metadata) -}}
{{- if ne (($meta.password) | default "") "" -}}
{{- $meta.password | sha256sum -}}
{{- else if ne (($meta.existingSecret) | default "") "" -}}
external-secret
{{- else -}}
generated-secret
{{- end -}}
{{- end -}}

{{- define "cube.cubestorMetadataURL" -}}
{{- $meta := default dict ((.Values.cubeCubestor).metadata) -}}
{{- if ne (($meta.url) | default "") "" -}}
{{- $meta.url -}}
{{- else -}}
{{- $db := 0 -}}
{{- if hasKey $meta "database" -}}{{- $db = $meta.database | int -}}{{- end -}}
{{- $redis := default dict $meta.redis -}}
{{- printf "redis://%s.%s.svc.%s:%v/%v" (include "cube.cubestorRedisName" .) .Release.Namespace (include "cube.clusterDomain" .) ($redis.port | default 6379) $db -}}
{{- end -}}
{{- end -}}

{{- define "cube.cubestorBucket" -}}
{{- $storage := default dict ((.Values.cubeCubestor).storage) -}}
{{- if ne (($storage.bucket) | default "") "" -}}
{{- $storage.bucket -}}
{{- else -}}
{{- printf "%s/cubestor" (trimSuffix "/" (include "cube.minioEndpoint" .)) -}}
{{- end -}}
{{- end -}}

{{- define "cube.cubestorMetadataSecretName" -}}
{{- $meta := default dict ((.Values.cubeCubestor).metadata) -}}
{{- if ne (($meta.existingSecret) | default "") "" -}}
{{- $meta.existingSecret -}}
{{- else if ne (($meta.secretName) | default "") "" -}}
{{- $meta.secretName -}}
{{- else -}}
{{- printf "%s-meta" (include "cube.cubestorName" .) -}}
{{- end -}}
{{- end -}}

{{- define "cube.cubestorStorageSecretName" -}}
{{- $storage := default dict ((.Values.cubeCubestor).storage) -}}
{{- if ne (($storage.existingSecret) | default "") "" -}}
{{- $storage.existingSecret -}}
{{- else if ne (($storage.secretName) | default "") "" -}}
{{- $storage.secretName -}}
{{- else -}}
{{- printf "%s-storage" (include "cube.cubestorName" .) -}}
{{- end -}}
{{- end -}}

{{- define "cube.cubestorConfigMapName" -}}
{{- /* Hash the rendered config into the name. A stable name would be updated
in place by Helm before cube-node-operator finishes pause-resume, so cubestorcli
would dial the new frontend while cubestord was still listening on the old one. */ -}}
{{- $base := include "cube.cubestorName" . | trunc 52 | trimSuffix "-" -}}
{{- printf "%s-%s" $base (include "cube.cubestorConfBody" . | sha256sum | trunc 8) -}}
{{- end -}}

{{- define "cube.cubestorFrontendPort" -}}
{{- $fe := default dict ((.Values.cubeCubestor).frontend) -}}
{{- $feType := ($fe.type) | default "nvme" -}}
{{- $port := "" -}}
{{- if hasKey $fe "port" -}}
{{- $rawPort := index $fe "port" -}}
{{- if and (not (kindIs "invalid" $rawPort)) (ne (toString $rawPort) "") -}}
{{- if kindIs "float64" $rawPort -}}
{{- $port = ternary (printf "%.0f" $rawPort) (printf "%v" $rawPort) (eq (float64 ($rawPort | int64)) $rawPort) -}}
{{- else -}}
{{- $port = toString $rawPort -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- if ne $port "" -}}
{{- $port -}}
{{- else if eq $feType "nbd" -}}
10809
{{- else if eq $feType "nvme" -}}
4420
{{- else if eq $feType "ublk" -}}
10810
{{- end -}}
{{- end -}}

{{- define "cube.cubestorControlSocket" -}}
/run/cubestor/cubestord.ctl
{{- end -}}

{{- define "cube.cubestorConfBody" -}}
{{- $cs := .Values.cubeCubestor -}}
{{- $fe := default dict $cs.frontend -}}
{{- $dm := default dict $cs.daemon -}}
{{- $logDir := trimSuffix "/" ($cs.logDir | default "") -}}
{{- $feType := ($fe.type) | default "nvme" -}}
{{- $fePort := include "cube.cubestorFrontendPort" . -}}
# Generated by CubeSandbox Helm chart. Shared by cubestord and cubestorcli.
[common]
{{- if and (hasKey $dm "threads") (not (kindIs "invalid" $dm.threads)) (ne (toString $dm.threads) "") }}
threads = {{ $dm.threads | int }}
{{- end }}
pidfile = /run/cubestor/cubestord.pid
log-level = {{ $dm.logLevel | default "info" }}
{{- if ne $logDir "" }}
log-file = {{ $logDir }}/cubestord.log
{{- end }}
stats-file = /run/cubestor/cubestord.stats
control-socket = /run/cubestor/cubestord.ctl
{{- if $dm.verifyCrc }}
verify-policy = {{ $dm.verifyPolicy | default "abort" }}
{{- end }}

[frontend]
type = {{ $feType }}
{{- if ne $fePort "" }}
listen = 127.0.0.1:{{ $fePort }}
{{- end }}
io-queues = {{ $fe.ioQueues | default 4 }}

[backend]
type = overlay
local-dir = {{ include "cube.cubestorLocalDir" . }}
shared-dir = {{ include "cube.cubestorShareDir" . }}
follow = true
{{- if and (hasKey $dm "reclaim") (not (kindIs "invalid" $dm.reclaim)) (ne (toString $dm.reclaim) "") }}
reclaim = {{ $dm.reclaim }}
{{- end }}
{{- if and (hasKey $dm "reclaimLowMB") (not (kindIs "invalid" $dm.reclaimLowMB)) (ne (toString $dm.reclaimLowMB) "") }}
reclaim-low = {{ $dm.reclaimLowMB }}
{{- end }}
{{- if and (hasKey $dm "reclaimHighMB") (not (kindIs "invalid" $dm.reclaimHighMB)) (ne (toString $dm.reclaimHighMB) "") }}
reclaim-high = {{ $dm.reclaimHighMB }}
{{- end }}
{{- if and (hasKey $dm "reclaimInterval") (not (kindIs "invalid" $dm.reclaimInterval)) (ne (toString $dm.reclaimInterval) "") }}
reclaim-interval = {{ $dm.reclaimInterval }}
{{- end }}
{{- if ne (toString ($dm.sharedCache | default "")) "" }}
shared-cache = {{ $dm.sharedCache }}
{{- end }}
{{- if ne (toString ($dm.sharedCacheMaxIo | default "")) "" }}
shared-cache-max-io = {{ $dm.sharedCacheMaxIo }}
{{- end }}
{{- if or (ne (toString ($dm.syncIops | default "")) "") (ne (toString ($dm.syncBandwidth | default "")) "") }}

[cli]
{{- if ne (toString ($dm.syncIops | default "")) "" }}
sync-iops = {{ $dm.syncIops }}
{{- end }}
{{- if ne (toString ($dm.syncBandwidth | default "")) "" }}
sync-bandwidth = {{ $dm.syncBandwidth }}
{{- end }}
{{- end }}
{{- end -}}

{{/* Canonical decimal string for cubeCubestor.daemon.memoryDeviceIdleTTL
(uint32 seconds, 0..4294967295; unset/empty defaults to "60"). Validates in
base-10 string form before any integer conversion so leading zeros (which
Sprig's `int` parses as octal or silently turns into 0 on error/overflow)
cannot smuggle out-of-range values past Helm into Cubelet startup. */}}
{{- define "cube.cubestorMemoryDeviceIdleTTL" -}}
{{- $dm := default dict ((.Values.cubeCubestor).daemon) -}}
{{- if or (not (hasKey $dm "memoryDeviceIdleTTL")) (kindIs "invalid" $dm.memoryDeviceIdleTTL) (eq (toString $dm.memoryDeviceIdleTTL) "") -}}
{{- "60" -}}
{{- else -}}
{{- $rawVal := $dm.memoryDeviceIdleTTL -}}
{{- $valStr := toString $rawVal -}}
{{- if kindIs "float64" $rawVal -}}
{{- $valStr = ternary (printf "%.0f" $rawVal) (printf "%v" $rawVal) (eq (float64 ($rawVal | int64)) $rawVal) -}}
{{- end -}}
{{- if not (regexMatch "^[0-9]+$" $valStr) -}}
{{- fail (printf "cubeCubestor.daemon.memoryDeviceIdleTTL must be a non-negative integer (got %q)" (toString $rawVal)) -}}
{{- end -}}
{{- $norm := regexReplaceAll "^0+" $valStr "" -}}
{{- if eq $norm "" -}}
{{- $norm = "0" -}}
{{- end -}}
{{- if or (gt (len $norm) 10) (and (eq (len $norm) 10) (gt $norm "4294967295")) -}}
{{- fail (printf "cubeCubestor.daemon.memoryDeviceIdleTTL must be <= 4294967295 (got %q)" (toString $rawVal)) -}}
{{- end -}}
{{- $norm -}}
{{- end -}}
{{- end -}}

{{- define "cube.cubestorConfigHash" -}}
{{- $meta := default dict ((.Values.cubeCubestor).metadata) -}}
{{- $storage := default dict ((.Values.cubeCubestor).storage) -}}
{{- $fe := default dict ((.Values.cubeCubestor).frontend) -}}
{{- $feType := ($fe.type) | default "nvme" -}}
{{- $feIoQueues := $fe.ioQueues -}}
{{- if or (kindIs "invalid" $feIoQueues) (eq (toString $feIoQueues) "") -}}
{{- $feIoQueues = 4 -}}
{{- end -}}
{{- $hashFrontend := dict
  "type" $feType
  "port" (($fe.port) | default "")
  "ioQueues" $feIoQueues
  "nbdsMax" (($fe.nbdsMax) | default 1000)
  "nbdMaxPart" (($fe.nbdMaxPart) | default 15)
-}}
{{- if eq $feType "ublk" -}}
{{- $_ := set $hashFrontend "ublksMax" (($fe.ublksMax) | default 10240) -}}
{{- end -}}
{{- $spec := dict
  "enabled" (eq (include "cube.cubestorEnabled" .) "true")
  "cubestordImage" .Values.images.cubestord
  "juicefsImage" .Values.images.juicefs
  "volumeName" .Values.cubeCubestor.volumeName
  "localDir" (include "cube.cubestorLocalDir" .)
  "shareDir" (include "cube.cubestorShareDir" .)
  "cacheDir" (include "cube.cubestorCacheDir" .)
  "cacheSizeMB" .Values.cubeCubestor.cacheSizeMB
  "runDir" .Values.cubeCubestor.runDir
  "logDir" .Values.cubeCubestor.logDir
  "localQuota" .Values.cubeCubestor.localQuota
  "localQuotaProjectID" .Values.cubeCubestor.localQuotaProjectID
  "mountOptions" .Values.cubeCubestor.mountOptions
  "frontend" $hashFrontend
  "cubestorConf" (include "cube.cubestorConfBody" .)
  "metadataURL" (include "cube.cubestorMetadataURL" .)
  "metadataSecret" (include "cube.cubestorMetadataSecretName" .)
  "metadataPasswordKey" (($meta.passwordKey) | default "meta-password")
  "metadataCredentialHash" (include "cube.cubestorMetadataCredentialHash" .)
  "metadataSecretRevision" (($meta.secretRevision) | default "")
  "storageType" (($storage.type) | default "s3")
  "bucket" (include "cube.cubestorBucket" .)
  "storageSecret" (include "cube.cubestorStorageSecretName" .)
  "storageAccessKeyKey" (($storage.accessKeyKey) | default "access-key")
  "storageSecretKeyKey" (($storage.secretKeyKey) | default "secret-key")
}}
{{- toJson $spec | sha256sum -}}
{{- end -}}

{{/* Ports cube-node binds on the host under cubeNode.hostNetwork, for the
node-init conflict check. Only ports whose holder we can name are listed; see
deploy/kubernetes/images/scripts/node-prep-lib.sh. */}}
{{- define "cube.hostPortReserved" -}}
{{- $ports := list "9998" "9999" "9966" -}}
{{- if eq (include "cube.cubestorEnabled" .) "true" -}}
{{- $csPort := include "cube.cubestorFrontendPort" . -}}
{{- if ne $csPort "" -}}
{{- $ports = append $ports $csPort -}}
{{- end -}}
{{- end -}}
{{- join " " $ports -}}
{{- end -}}

{{/* Ports that bind the host network even when cube-node itself uses the Pod
network. cube-cubestor is hostNetwork, so its frontend port must be checked on
every compute node, not only when cubeNode.hostNetwork=true. */}}
{{- define "cube.alwaysHostPortReserved" -}}
{{- if eq (include "cube.cubestorEnabled" .) "true" -}}
{{- include "cube.cubestorFrontendPort" . -}}
{{- end -}}
{{- end -}}

{{- define "cube.alwaysHostPortEnv" -}}
{{- $ports := include "cube.alwaysHostPortReserved" . -}}
{{- if $ports }}
- name: ALWAYS_HOST_PORT_RESERVED_PORTS
  value: {{ $ports | quote }}
{{- end }}
{{- end -}}

{{/* Big Pod grace = cubeNode terminationGracePeriodSeconds + shutdown wait. */}}
{{- define "cube.nodeTerminationGracePeriodSeconds" -}}
{{- $grace := int (.Values.cubeNode.terminationGracePeriodSeconds | default 30) -}}
{{- add (include "cube.shutdownWaitSeconds" .) $grace -}}
{{- end -}}

{{- define "cube.artifactStoreBackend" -}}
{{- $raw := ((.Values.controlPlane.artifactStore).backend) | default "s3" | toString | lower | trim -}}
{{- if eq $raw "fs" -}}fs{{- else -}}s3{{- end -}}
{{- end -}}

{{- define "cube.artifactStoreEnv" -}}
- name: CUBE_ARTIFACT_STORE_BACKEND
  value: {{ include "cube.artifactStoreBackend" . | quote }}
{{- $root := ((.Values.controlPlane.artifactStore).fsRoot) | default "" -}}
{{- if and (eq (include "cube.artifactStoreBackend" .) "fs") $root }}
- name: CUBE_ARTIFACT_STORE_FS_ROOT
  value: {{ $root | quote }}
{{- end }}
{{- end -}}

{{- define "cube.opsStoreBackend" -}}
{{- $raw := (((.Values.cubeOps).store).backend) | default "s3" | toString | lower | trim -}}
{{- if eq $raw "fs" -}}fs{{- else -}}s3{{- end -}}
{{- end -}}

{{- define "cube.opsFSRoot" -}}
{{- $fs := default dict (((.Values.cubeOps).store).fs) -}}
{{- $fs.root | default "/var/lib/cubeops/blobs" -}}
{{- end -}}

{{- define "cube.opsFSPublicURL" -}}
{{- $fs := default dict (((.Values.cubeOps).store).fs) -}}
{{- $url := $fs.publicURL | default "" | trim -}}
{{- if $url -}}
{{- $url -}}
{{- else -}}
{{- printf "http://%s:%v" (include "cube.opsFQDN" .) (.Values.cubeOps.service.port) -}}
{{- end -}}
{{- end -}}

{{- define "cube.opsFSShared" -}}
{{- $fs := default dict (((.Values.cubeOps).store).fs) -}}
{{- $persist := default dict $fs.persistence -}}
{{- $modes := $persist.accessModes | default list -}}
{{- if has "ReadWriteMany" $modes -}}true{{- else -}}false{{- end -}}
{{- end -}}

{{- define "cube.opsFSPersistEnabled" -}}
{{- $fs := default dict (((.Values.cubeOps).store).fs) -}}
{{- $persist := default dict $fs.persistence -}}
{{- if hasKey $persist "enabled" -}}
{{- if $persist.enabled -}}true{{- else -}}false{{- end -}}
{{- else -}}
true
{{- end -}}
{{- end -}}

{{- define "cube.opsFSClaimName" -}}
{{- $fs := default dict (((.Values.cubeOps).store).fs) -}}
{{- $persist := default dict $fs.persistence -}}
{{- $existing := $persist.existingClaim | default "" -}}
{{- if $existing -}}
{{- $existing -}}
{{- else -}}
{{- printf "%s-ops-blobs" (include "cube.fullname" .) -}}
{{- end -}}
{{- end -}}
