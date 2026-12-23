{{- define "cube.observability.outputs" -}}
{{- $obs := .Values.observability -}}
{{- $fullname := include "cube.fullname" . -}}
{{- $backendEnabled := $obs.backend.enabled -}}
{{- $logsBackend := lower ($obs.logs.backend | default "loki") -}}
{{- $useLoki := eq $logsBackend "loki" -}}
{{- $useElasticsearch := eq $logsBackend "elasticsearch" -}}
{{- $promPort := int ($obs.backend.prometheus.port | default 9092) -}}
{{- $lokiPort := int ($obs.backend.loki.port | default 3100) -}}
{{- $esPort := int ($obs.backend.elasticsearch.port | default 9200) -}}
{{- $promSvcUrl := printf "http://%s-prometheus:%d" $fullname $promPort -}}
{{- $lokiSvcUrl := printf "http://%s-loki:%d" $fullname $lokiPort -}}
{{- $esSvcUrl := printf "http://%s-elasticsearch:%d" $fullname $esPort -}}
{{- $metricsRw := $obs.metrics.remoteWriteUrl | default "" -}}
{{- $metricsOtlp := $obs.metrics.otlpEndpoint | default (ternary (printf "%s/api/v1/otlp" $promSvcUrl) "" (and $backendEnabled (eq $metricsRw ""))) -}}
{{- $metricsAuth := $obs.metrics.auth | default dict -}}
{{- $metricsAuthSecret := $metricsAuth.existingSecret | default "" -}}
{{- $metricsAuthorizationKey := $metricsAuth.authorizationKey | default "" -}}
{{- $metricsTenantKey := $metricsAuth.tenantIdKey | default "" -}}
{{- $deployLogsBackend := and $backendEnabled $obs.logs.enabled -}}
{{- $configuredLogsEs := $obs.logs.esEndpoint | default "" -}}
{{- $configuredLogsOtlp := $obs.logs.otlpEndpoint | default "" -}}
{{- $deployLoki := and $deployLogsBackend $useLoki (eq $configuredLogsOtlp "") -}}
{{- $deployElasticsearch := and $deployLogsBackend $useElasticsearch (eq $configuredLogsEs "") -}}
{{- $logsEs := $configuredLogsEs | default (ternary $esSvcUrl "" $deployElasticsearch) -}}
{{- $logsOtlp := $configuredLogsOtlp | default (ternary (printf "%s/otlp" $lokiSvcUrl) "" $deployLoki) -}}
{{- $logsAuth := $obs.logs.auth | default dict -}}
{{- $logsAuthSecret := $logsAuth.existingSecret | default "" -}}
{{- $logsAuthorizationKey := $logsAuth.authorizationKey | default "" -}}
{{- $logsTenantKey := $logsAuth.tenantIdKey | default "" -}}
{{- $tracesEnabled := $obs.traces.enabled | default false -}}
{{- $configuredTracesOtlp := $obs.traces.otlpEndpoint | default "" -}}
{{- $tempoPort := int ($obs.backend.tempo.port | default 3200) -}}
{{- $deployTempo := and $backendEnabled $tracesEnabled (eq $configuredTracesOtlp "") -}}
{{- $tracesOtlp := $configuredTracesOtlp | default (ternary (printf "http://%s-tempo:4317" $fullname) "" $deployTempo) -}}
{{- $tracesAuth := $obs.traces.auth | default dict -}}
{{- $tracesAuthSecret := $tracesAuth.existingSecret | default "" -}}
{{- $tracesAuthorizationKey := $tracesAuth.authorizationKey | default "" -}}
{{- $tracesTenantKey := $tracesAuth.tenantIdKey | default "" -}}
{{- dict
  "backendEnabled" $backendEnabled "logsBackend" $logsBackend "useLoki" $useLoki "useElasticsearch" $useElasticsearch
  "promPort" $promPort "lokiPort" $lokiPort "esPort" $esPort "promSvcUrl" $promSvcUrl
  "metricsRw" $metricsRw "metricsOtlp" $metricsOtlp "logsEs" $logsEs "logsOtlp" $logsOtlp
  "deployLoki" $deployLoki "deployElasticsearch" $deployElasticsearch
  "metricsAuthSecret" $metricsAuthSecret "metricsAuthorizationKey" $metricsAuthorizationKey "metricsTenantKey" $metricsTenantKey
  "logsAuthSecret" $logsAuthSecret "logsAuthorizationKey" $logsAuthorizationKey "logsTenantKey" $logsTenantKey
  "tracesEnabled" $tracesEnabled "tracesOtlp" $tracesOtlp "deployTempo" $deployTempo "tempoPort" $tempoPort
  "tracesAuthSecret" $tracesAuthSecret "tracesAuthorizationKey" $tracesAuthorizationKey "tracesTenantKey" $tracesTenantKey
  "tempoSvcUrl" (printf "http://%s-tempo:%d" $fullname $tempoPort)
  | toJson -}}
{{- end -}}

{{/* Traces exporter shared by the node and component Collectors. */}}
{{- define "cube.observability.tracesExporter" -}}
{{- $outputs := include "cube.observability.outputs" . | fromJson }}
{{- $tracesAuthSecret := $outputs.tracesAuthSecret -}}
{{- $tracesAuthorizationKey := $outputs.tracesAuthorizationKey -}}
{{- $tracesTenantKey := $outputs.tracesTenantKey }}
      otlp/traces:
        endpoint: {{ $outputs.tracesOtlp | quote }}
{{- if hasPrefix "http://" $outputs.tracesOtlp }}
        # The gRPC exporter negotiates TLS unless told otherwise, even for http://.
        tls:
          insecure: true
{{- end }}
{{- if and (ne $tracesAuthSecret "") (or (ne $tracesAuthorizationKey "") (ne $tracesTenantKey "")) }}
        headers:
{{- if ne $tracesAuthorizationKey "" }}
          Authorization: "${env:CUBE_TRACES_AUTHORIZATION}"
{{- end }}
{{- if ne $tracesTenantKey "" }}
          X-Scope-OrgID: "${env:CUBE_TRACES_TENANT_ID}"
{{- end }}
{{- end }}
        sending_queue:
          enabled: true
          storage: file_storage
          queue_size: 1000
        retry_on_failure:
          enabled: true
          max_elapsed_time: 0
{{- end -}}

{{/* Span metrics feed the traces dashboard through the metrics exporter. */}}
{{- define "cube.observability.spanmetricsConnector" }}
    connectors:
      spanmetrics:
        histogram:
          explicit:
            buckets: [5ms, 10ms, 25ms, 50ms, 100ms, 250ms, 500ms, 1s, 2500ms, 5s, 10s, 30s, 60s, 300s]
        metrics_flush_interval: 15s
{{- end -}}

{{/* Trace export env for a component container. .collector is "node" for
the cube-node Pod and "component" for control-plane Pods. An OTLP endpoint
already in .env is left to export directly. */}}
{{- define "cube.observability.tracesEnv" -}}
{{- $obs := .root.Values.observability -}}
{{- $names := list -}}
{{- range $entry := .env | default list -}}
{{- $names = append $names $entry.name -}}
{{- end -}}
{{- if and $obs.enabled $obs.traces.enabled -}}
{{- if not (or (has "OTEL_EXPORTER_OTLP_ENDPOINT" $names) (has "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT" $names)) -}}
{{- if eq .collector "node" }}
- name: CUBE_TRACES_HOST_IP
  valueFrom:
    fieldRef:
      fieldPath: status.hostIP
- name: OTEL_EXPORTER_OTLP_TRACES_ENDPOINT
  value: "http://$(CUBE_TRACES_HOST_IP):4317"
{{- else }}
- name: OTEL_EXPORTER_OTLP_TRACES_ENDPOINT
  value: {{ printf "http://%s:4317" (printf "%s-component-otelcol" (include "cube.fullname" .root) | trunc 63 | trimSuffix "-") | quote }}
{{- end }}
{{- end }}
{{- if and (eq .collector "node") $obs.traces.guest.enabled (not (has "CUBE_GUEST_TRACE" $names)) }}
- name: CUBE_GUEST_TRACE
  value: "1"
{{- end }}
{{- $rawSampleRatio := $obs.traces.sampleRatio -}}
{{- $sampleRatio := "" -}}
{{- if not (or (kindIs "invalid" $rawSampleRatio) (eq (printf "%v" $rawSampleRatio) "")) -}}
{{- $sampleRatio = printf "%v" $rawSampleRatio -}}
{{- end -}}
{{- if and (ne $sampleRatio "") (not (or (has "OTEL_TRACES_SAMPLER" $names) (has "OTEL_TRACES_SAMPLER_ARG" $names))) }}
- name: OTEL_TRACES_SAMPLER
  value: "parentbased_traceidratio"
- name: OTEL_TRACES_SAMPLER_ARG
  value: {{ $sampleRatio | quote }}
{{- end }}
{{- end -}}
{{- end -}}

{{/* Metrics exporter shared by the node and component Collectors. */}}
{{- define "cube.observability.metricsExporter" -}}
{{- $outputs := include "cube.observability.outputs" . | fromJson -}}
{{- $metricsRw := $outputs.metricsRw -}}
{{- $metricsOtlp := $outputs.metricsOtlp -}}
{{- $metricsAuthSecret := $outputs.metricsAuthSecret -}}
{{- $metricsAuthorizationKey := $outputs.metricsAuthorizationKey -}}
{{- $metricsTenantKey := $outputs.metricsTenantKey }}
{{- if ne $metricsRw "" }}
      prometheus_remote_write:
        http:
          endpoint: {{ $metricsRw | quote }}
{{- if and (ne $metricsAuthSecret "") (or (ne $metricsAuthorizationKey "") (ne $metricsTenantKey "")) }}
          headers:
{{- if ne $metricsAuthorizationKey "" }}
            Authorization: "${env:CUBE_METRICS_AUTHORIZATION}"
{{- end }}
{{- if ne $metricsTenantKey "" }}
            X-Scope-OrgID: "${env:CUBE_METRICS_TENANT_ID}"
{{- end }}
{{- end }}
        wal:
          directory: /var/lib/otelcol/prom_rw
        resource_to_telemetry_conversion:
          enabled: true
{{- else }}
      otlp_http/metrics:
        endpoint: {{ $metricsOtlp | quote }}
        compression: gzip
{{- if and (ne $metricsAuthSecret "") (or (ne $metricsAuthorizationKey "") (ne $metricsTenantKey "")) }}
        headers:
{{- if ne $metricsAuthorizationKey "" }}
          Authorization: "${env:CUBE_METRICS_AUTHORIZATION}"
{{- end }}
{{- if ne $metricsTenantKey "" }}
          X-Scope-OrgID: "${env:CUBE_METRICS_TENANT_ID}"
{{- end }}
{{- end }}
        sending_queue:
          enabled: true
          storage: file_storage
          queue_size: 1000
          block_on_overflow: true
        retry_on_failure:
          enabled: true
          max_elapsed_time: 0
{{- end }}
{{- end -}}

{{/* Logs exporter shared by the node and component Collectors. */}}
{{- define "cube.observability.logsExporter" -}}
{{- $outputs := include "cube.observability.outputs" . | fromJson -}}
{{- $obs := .Values.observability -}}
{{- $logsEs := $outputs.logsEs -}}
{{- $logsOtlp := $outputs.logsOtlp -}}
{{- $logsAuthSecret := $outputs.logsAuthSecret -}}
{{- $logsAuthorizationKey := $outputs.logsAuthorizationKey -}}
{{- $logsTenantKey := $outputs.logsTenantKey }}
{{- if ne $logsEs "" }}
      elasticsearch/logs:
        endpoints: [{{ $logsEs | quote }}]
        logs_index: {{ $obs.logs.esIndex | default "cubesandbox-logs" | quote }}
        mapping:
          allowed_modes: [raw]
{{- if and (ne $logsAuthSecret "") (or (ne $logsAuthorizationKey "") (ne $logsTenantKey "")) }}
        headers:
{{- if ne $logsAuthorizationKey "" }}
          Authorization: "${env:CUBE_LOGS_AUTHORIZATION}"
{{- end }}
{{- if ne $logsTenantKey "" }}
          X-Scope-OrgID: "${env:CUBE_LOGS_TENANT_ID}"
{{- end }}
{{- end }}
        sending_queue:
          enabled: true
          num_consumers: 10
          queue_size: 1000
          block_on_overflow: true
          batch:
            flush_timeout: 2s
            min_size: 0
            max_size: 5000000
            sizer: bytes
        retry:
          enabled: true
          max_retries: 5
          initial_interval: 100ms
          max_interval: 1m
{{- else if ne $logsOtlp "" }}
      otlp_http/logs:
        endpoint: {{ $logsOtlp | quote }}
        compression: gzip
{{- if and (ne $logsAuthSecret "") (or (ne $logsAuthorizationKey "") (ne $logsTenantKey "")) }}
        headers:
{{- if ne $logsAuthorizationKey "" }}
          Authorization: "${env:CUBE_LOGS_AUTHORIZATION}"
{{- end }}
{{- if ne $logsTenantKey "" }}
          X-Scope-OrgID: "${env:CUBE_LOGS_TENANT_ID}"
{{- end }}
{{- end }}
        sending_queue:
          enabled: true
          storage: file_storage
          queue_size: 1000
          block_on_overflow: true
        retry_on_failure:
          enabled: true
          max_elapsed_time: 0
{{- end }}
{{- end -}}

{{/* External metrics/logs auth env vars shared by Collectors and Grafana. */}}
{{- define "cube.observability.authEnv" -}}
{{- $outputs := include "cube.observability.outputs" .root | fromJson -}}
{{- if and .metrics (ne $outputs.metricsAuthSecret "") (ne $outputs.metricsAuthorizationKey "") }}
- name: CUBE_METRICS_AUTHORIZATION
  valueFrom:
    secretKeyRef:
      name: {{ $outputs.metricsAuthSecret | quote }}
      key: {{ $outputs.metricsAuthorizationKey | quote }}
{{- end }}
{{- if and .metrics (ne $outputs.metricsAuthSecret "") (ne $outputs.metricsTenantKey "") }}
- name: CUBE_METRICS_TENANT_ID
  valueFrom:
    secretKeyRef:
      name: {{ $outputs.metricsAuthSecret | quote }}
      key: {{ $outputs.metricsTenantKey | quote }}
{{- end }}
{{- if and .logs (ne $outputs.logsAuthSecret "") (ne $outputs.logsAuthorizationKey "") }}
- name: CUBE_LOGS_AUTHORIZATION
  valueFrom:
    secretKeyRef:
      name: {{ $outputs.logsAuthSecret | quote }}
      key: {{ $outputs.logsAuthorizationKey | quote }}
{{- end }}
{{- if and .logs (ne $outputs.logsAuthSecret "") (ne $outputs.logsTenantKey "") }}
- name: CUBE_LOGS_TENANT_ID
  valueFrom:
    secretKeyRef:
      name: {{ $outputs.logsAuthSecret | quote }}
      key: {{ $outputs.logsTenantKey | quote }}
{{- end }}
{{- if and .traces (ne $outputs.tracesAuthSecret "") (ne $outputs.tracesAuthorizationKey "") }}
- name: CUBE_TRACES_AUTHORIZATION
  valueFrom:
    secretKeyRef:
      name: {{ $outputs.tracesAuthSecret | quote }}
      key: {{ $outputs.tracesAuthorizationKey | quote }}
{{- end }}
{{- if and .traces (ne $outputs.tracesAuthSecret "") (ne $outputs.tracesTenantKey "") }}
- name: CUBE_TRACES_TENANT_ID
  valueFrom:
    secretKeyRef:
      name: {{ $outputs.tracesAuthSecret | quote }}
      key: {{ $outputs.tracesTenantKey | quote }}
{{- end }}
{{- end -}}

{{- define "cube.nodeOtelcol.config" -}}
{{- $outputs := include "cube.observability.outputs" . | fromJson -}}
{{- $obs := .Values.observability -}}
{{- $cubeletMetricsTarget := $obs.otelCollector.cubeletMetricsTarget | default "" -}}
{{- $discoverCubelet := or (eq $cubeletMetricsTarget "") (eq $cubeletMetricsTarget "127.0.0.1:9998") -}}
{{- $metricsRw := $outputs.metricsRw -}}
{{- $logsEs := $outputs.logsEs -}}
{{- $logsOtlp := $outputs.logsOtlp -}}
{{- $logsEnabled := and $obs.logs.enabled (or (ne $logsEs "") (ne $logsOtlp "")) -}}
{{- $componentLogs := $obs.logs.components | default dict -}}
{{- $componentLogPath := clean ($componentLogs.hostPath | default "/var/log/pods") -}}
{{- $componentLogContainers := $componentLogs.containers | default (list "cube-master" "cube-api" "cube-ops" "cube-templatecenter" "cubelet" "cube-proxy" "cube-egress" "cubestord") -}}
{{- $nodeContainers := list -}}
{{- range $c := list "cubelet" "cube-egress" "cubestord" -}}
{{- if has $c $componentLogContainers -}}
{{- $nodeContainers = append $nodeContainers $c -}}
{{- end -}}
{{- end -}}
{{- $nodeComponentLogsEnabled := and $logsEnabled ($componentLogs.enabled | default false) (gt (len $nodeContainers) 0) -}}
{{- $dataLogDir := trimSuffix "/" .Values.hostPaths.dataLog -}}
{{- $nodeFileLogs := list
  (dict "id" "cubelet" "component" "cubelet" "paths" (list (printf "%s/Cubelet/*.log" $dataLogDir)))
  (dict "id" "cube_shim" "component" "cube-shim" "paths" (list (printf "%s/CubeShim/*.log" $dataLogDir)))
  (dict "id" "cube_vmm" "component" "cube-vmm" "paths" (list (printf "%s/CubeVmm/*.log" $dataLogDir)))
  (dict "id" "cube_egress" "component" "cube-egress" "paths" (list (printf "%s/cube-egress/access.jsonl" $dataLogDir)))
  (dict "id" "cubestor" "component" "cubestor" "paths" (list (printf "%s/cubestor/*.log" $dataLogDir)))
  (dict "id" "cubecow" "component" "cubecow" "paths" (list (printf "%s/cubecow/*.log" $dataLogDir)))
  (dict "id" "rcow" "component" "rcow" "paths" (list (printf "%s/rcow/*.log" $dataLogDir)))
  (dict "id" "template" "component" "template" "paths" (list (printf "%s/template/*/stdout" $dataLogDir) (printf "%s/template/*/stderr" $dataLogDir)))
}}
{{- $tracesEnabled := $outputs.tracesEnabled }}
    receivers:
{{- if $tracesEnabled }}
      # hostNetwork: Cubelet and CubeShim on this node export to the node IP.
      otlp:
        protocols:
          grpc:
            endpoint: "${env:CUBE_HOST_IP}:4317"
{{- end }}
      hostmetrics:
        collection_interval: 30s
        root_path: "${env:CUBE_HOSTFS_ROOT}"
        scrapers:
          cpu: {}
          memory: {}
          load: {}
          filesystem:
            exclude_fs_types:
              fs_types: [autofs, binfmt_misc, bpf, cgroup, cgroup2, configfs, debugfs, devpts, devtmpfs, fusectl, hugetlbfs, iso9660, mqueue, nsfs, overlay, proc, procfs, pstore, rpc_pipefs, securityfs, selinuxfs, squashfs, sysfs, tracefs, tmpfs]
              match_type: strict
          disk: {}
          network: {}
      prometheus/cubelet_resource_metrics:
        config:
          scrape_configs:
{{- range $job := list (dict "name" "cubesandbox-resource" "path" "/v1/metrics/resource" "interval" ($obs.otelCollector.scrapeInterval | default "15s") "component" "") (dict "name" "cubesandbox-network" "path" "/v1/metrics/network" "interval" "30s" "component" "") (dict "name" "cubesandbox-cubelet" "path" "/v1/metrics" "interval" ($obs.otelCollector.scrapeInterval | default "15s") "component" "cubelet") }}
            - job_name: {{ $job.name }}
              scrape_interval: {{ $job.interval | quote }}
              scrape_timeout: "10s"
              metrics_path: {{ $job.path }}
{{- if $discoverCubelet }}
              kubernetes_sd_configs:
                - role: pod
                  namespaces:
                    names: [{{ $.Release.Namespace | quote }}]
                  selectors:
                    - role: pod
                      label: {{ printf "app.kubernetes.io/instance=%s,app.kubernetes.io/component=cube-node" $.Release.Name | quote }}
                      field: "spec.nodeName=${env:CUBE_NODE_NAME}"
              relabel_configs:
                - source_labels: [__meta_kubernetes_pod_container_name, __meta_kubernetes_pod_container_port_name, __meta_kubernetes_pod_ready]
                  action: keep
                  regex: "cubelet;cubelet-http;true"
                - target_label: cluster
                  replacement: {{ $obs.clusterId | default "cubesandbox" | quote }}
                - source_labels: [__meta_kubernetes_pod_node_name]
                  target_label: node
{{- if ne $job.component "" }}
                - target_label: component
                  replacement: {{ $job.component | quote }}
{{- end }}
{{- else }}
              static_configs:
                - targets: [{{ $cubeletMetricsTarget | quote }}]
                  labels:
                    cluster: {{ $obs.clusterId | default "cubesandbox" | quote }}
                    node: "${env:CUBE_NODE_NAME}"
{{- if ne $job.component "" }}
                    component: {{ $job.component | quote }}
{{- end }}
{{- end }}
{{- end }}
            - job_name: cubesandbox-otelcol
              scrape_interval: "30s"
              scrape_timeout: "5s"
              static_configs:
                - targets: ["127.0.0.1:8888"]
                  labels:
                    cluster: {{ $obs.clusterId | default "cubesandbox" | quote }}
                    node: "${env:CUBE_NODE_NAME}"
                    component: "otelcol"
{{- $nodeCompMetrics := ($obs.metrics.components | default dict).enabled }}
{{- $nodeCompMetricsEnabled := or (eq $nodeCompMetrics nil) $nodeCompMetrics }}
{{- if and $nodeCompMetricsEnabled (or .Values.cubeNode.hostNetwork .Values.cubeCubestor.enabled) }}
            - job_name: cubesandbox-components
              scrape_interval: {{ $obs.otelCollector.scrapeInterval | default "15s" | quote }}
              scrape_timeout: "5s"
              static_configs:
{{- if .Values.cubeNode.hostNetwork }}
                - targets: [{{ printf "127.0.0.1:%d" (int (.Values.cubeEgress.adminPort | default 9091)) | quote }}]
                  labels:
                    cluster: {{ $obs.clusterId | default "cubesandbox" | quote }}
                    node: "${env:CUBE_NODE_NAME}"
                    component: "cube-egress"
{{- end }}
{{- if .Values.cubeCubestor.enabled }}
                - targets: ["127.0.0.1:19092"]
                  labels:
                    cluster: {{ $obs.clusterId | default "cubesandbox" | quote }}
                    node: "${env:CUBE_NODE_NAME}"
                    component: "cubestor"
{{- end }}
{{- end }}
{{- if and $nodeCompMetricsEnabled (not .Values.cubeNode.hostNetwork) }}
            - job_name: cubesandbox-cube-egress
              scrape_interval: {{ $obs.otelCollector.scrapeInterval | default "15s" | quote }}
              scrape_timeout: "5s"
              metrics_path: /metrics
              kubernetes_sd_configs:
                - role: pod
                  namespaces:
                    names: [{{ $.Release.Namespace | quote }}]
                  selectors:
                    - role: pod
                      label: {{ printf "app.kubernetes.io/instance=%s,app.kubernetes.io/component=cube-node" $.Release.Name | quote }}
                      field: "spec.nodeName=${env:CUBE_NODE_NAME}"
              relabel_configs:
                - source_labels: [__meta_kubernetes_pod_container_name, __meta_kubernetes_pod_container_port_name, __meta_kubernetes_pod_ready]
                  action: keep
                  regex: "cube-egress;egress-metrics;true"
                - target_label: job
                  replacement: "cubesandbox-components"
                - target_label: cluster
                  replacement: {{ $obs.clusterId | default "cubesandbox" | quote }}
                - source_labels: [__meta_kubernetes_pod_node_name]
                  target_label: node
                - target_label: component
                  replacement: "cube-egress"
{{- end }}
{{- if $logsEnabled }}
      filelog/sandbox_stdio:
        include:
          - {{ .Values.hostPaths.dataCubelet }}/log/*/stdout
          - {{ .Values.hostPaths.dataCubelet }}/log/*/stderr
        start_at: beginning
        storage: file_storage
        include_file_path: true
        operators:
          - type: regex_parser
            parse_from: attributes["log.file.path"]
            regex: '^{{ .Values.hostPaths.dataCubelet }}/log/(?P<cubesandbox_sandbox_id>[^/]+)/(?P<log_iostream>stdout|stderr)$'
          - type: add
            field: attributes["cubesandbox.log.source"]
            value: "sandbox-init"
          - type: add
            field: resource["service.name"]
            value: "cubesandbox-sandbox"
          - type: add
            field: resource["host.name"]
            value: "${env:CUBE_NODE_NAME}"
          - type: add
            field: resource["cubesandbox.cluster.id"]
            value: {{ $obs.clusterId | default "cubesandbox" | quote }}
          - type: copy
            from: attributes.cubesandbox_sandbox_id
            to: resource["cubesandbox.sandbox.id"]
          - type: copy
            from: attributes.log_iostream
            to: attributes["log.iostream"]
{{- end }}
{{- if $nodeComponentLogsEnabled }}
{{- range $container := $nodeContainers }}
{{- $compName := ternary "cubestor" $container (eq $container "cubestord") }}
      filelog/component_{{ replace "-" "_" $container }}:
        include:
          - {{ printf "%s/%s_*_*/%s/*.log" (trimSuffix "/" $componentLogPath) $.Release.Namespace $container | quote }}
        start_at: end
        storage: file_storage
        include_file_path: true
        operators:
          - type: container
            format: containerd
          - type: add
            field: resource["service.name"]
            value: {{ printf "cubesandbox-%s" $compName | quote }}
          - type: add
            field: resource["cubesandbox.cluster.id"]
            value: {{ $obs.clusterId | default "cubesandbox" | quote }}
          - type: add
            field: resource["cubesandbox.log.source"]
            value: "component"
          - type: add
            field: resource["cubesandbox.component.name"]
            value: {{ $compName | quote }}
{{- end }}
{{- range $fl := $nodeFileLogs }}
      filelog/component_file_{{ $fl.id }}:
        include:
{{- range $p := $fl.paths }}
          - {{ $p | quote }}
{{- end }}
        start_at: end
        storage: file_storage
        include_file_path: true
        resource:
          service.name: {{ printf "cubesandbox-%s" $fl.component | quote }}
          cubesandbox.cluster.id: {{ $obs.clusterId | default "cubesandbox" | quote }}
          cubesandbox.log.source: "component"
          cubesandbox.component.name: {{ $fl.component | quote }}
{{- end }}
{{- end }}

    processors:
      memory_limiter:
        check_interval: 1s
        limit_mib: 256
        spike_limit_mib: 64
      resource/common:
        attributes:
          - key: cluster
            value: {{ $obs.clusterId | default "cubesandbox" | quote }}
            action: upsert
          - key: node
            value: "${env:CUBE_NODE_NAME}"
            action: upsert
          - key: host.name
            value: "${env:CUBE_NODE_NAME}"
            action: upsert
{{- if $tracesEnabled }}
      resource/traces:
        attributes:
          - key: cubesandbox.cluster.id
            value: {{ $obs.clusterId | default "cubesandbox" | quote }}
            action: upsert
{{- end }}
{{- if and $logsEnabled (ne $logsEs "") }}
      transform/es_flat:
        error_mode: ignore
        log_statements:
          - context: log
            statements:
              - set(attributes["service_name"], resource.attributes["service.name"]) where resource.attributes["service.name"] != nil
              - set(attributes["host_name"], resource.attributes["host.name"]) where resource.attributes["host.name"] != nil
              - set(attributes["cubesandbox_cluster_id"], resource.attributes["cubesandbox.cluster.id"]) where resource.attributes["cubesandbox.cluster.id"] != nil
              - set(attributes["cubesandbox_log_source"], attributes["cubesandbox.log.source"]) where attributes["cubesandbox.log.source"] != nil
{{- if $nodeComponentLogsEnabled }}
              - set(attributes["cubesandbox_log_source"], resource.attributes["cubesandbox.log.source"]) where resource.attributes["cubesandbox.log.source"] != nil
              - set(attributes["cubesandbox_component_name"], resource.attributes["cubesandbox.component.name"]) where resource.attributes["cubesandbox.component.name"] != nil
{{- end }}
              - set(attributes["log_file_path"], attributes["log.file.path"]) where attributes["log.file.path"] != nil
{{- end }}
      batch:
        send_batch_size: 1024
        timeout: 5s
{{- if $tracesEnabled }}
{{ include "cube.observability.spanmetricsConnector" . }}
{{- end }}

    exporters:
{{- include "cube.observability.metricsExporter" . }}
{{- if $logsEnabled }}
{{- include "cube.observability.logsExporter" . }}
{{- end }}
{{- if $tracesEnabled }}
{{- include "cube.observability.tracesExporter" . }}
{{- end }}

    extensions:
      health_check:
        endpoint: 127.0.0.1:13133
      file_storage:
        directory: /var/lib/otelcol/storage
        create_directory: true

    service:
      extensions: [health_check, file_storage]
      telemetry:
        metrics:
          readers:
            - pull:
                exporter:
                  prometheus:
                    host: 127.0.0.1
                    port: 8888
      pipelines:
        metrics:
          receivers: [hostmetrics, prometheus/cubelet_resource_metrics]
          processors: [memory_limiter, resource/common, batch]
          exporters: [{{ if ne $metricsRw "" }}prometheus_remote_write{{ else }}otlp_http/metrics{{ end }}]
{{- if $logsEnabled }}
        logs:
          receivers: [filelog/sandbox_stdio]
          processors: [memory_limiter, resource/common{{ if ne $logsEs "" }}, transform/es_flat{{ end }}, batch]
          exporters: [{{ if ne $logsEs "" }}elasticsearch/logs{{ else }}otlp_http/logs{{ end }}]
{{- end }}
{{- if $nodeComponentLogsEnabled }}
{{- $nodeLogReceivers := list }}
{{- range $container := $nodeContainers }}
{{- $nodeLogReceivers = append $nodeLogReceivers (printf "filelog/component_%s" (replace "-" "_" $container)) }}
{{- end }}
{{- range $fl := $nodeFileLogs }}
{{- $nodeLogReceivers = append $nodeLogReceivers (printf "filelog/component_file_%s" $fl.id) }}
{{- end }}
        logs/component_node:
          receivers: [{{ join ", " $nodeLogReceivers }}]
          processors: [memory_limiter, resource/common{{ if ne $logsEs "" }}, transform/es_flat{{ end }}, batch]
          exporters: [{{ if ne $logsEs "" }}elasticsearch/logs{{ else }}otlp_http/logs{{ end }}]
{{- end }}
{{- if $tracesEnabled }}
        traces:
          receivers: [otlp]
          processors: [memory_limiter, resource/common, resource/traces, batch]
          exporters: [otlp/traces, spanmetrics]
        metrics/spanmetrics:
          receivers: [spanmetrics]
          processors: [memory_limiter, resource/common, batch]
          exporters: [{{ if ne $metricsRw "" }}prometheus_remote_write{{ else }}otlp_http/metrics{{ end }}]
{{- end }}
{{- end -}}
{{- define "cube.nodeOtelcol.pod" -}}
{{- $outputs := include "cube.observability.outputs" . | fromJson -}}
{{- $fullname := include "cube.fullname" . -}}
{{- $obs := .Values.observability -}}
{{- $otelStateHostPath := $obs.otelCollector.stateHostPath | default "/var/lib/cube-sandbox/otelcol-k8s" -}}
{{- $metricsAuthSecret := $outputs.metricsAuthSecret -}}
{{- $logsEs := $outputs.logsEs -}}
{{- $logsOtlp := $outputs.logsOtlp -}}
{{- $logsEnabled := and $obs.logs.enabled (or (ne $logsEs "") (ne $logsOtlp "")) -}}
{{- $componentLogs := $obs.logs.components | default dict -}}
{{- $componentLogPath := clean ($componentLogs.hostPath | default "/var/log/pods") -}}
{{- $componentLogContainers := $componentLogs.containers | default (list "cube-master" "cube-api" "cube-ops" "cube-templatecenter" "cubelet" "cube-proxy" "cube-egress" "cubestord") -}}
{{- $nodeComponentLogsEnabled := and $logsEnabled ($componentLogs.enabled | default false) (or (has "cubelet" $componentLogContainers) (has "cube-egress" $componentLogContainers) (has "cubestord" $componentLogContainers)) -}}
{{- $dataLogDir := trimSuffix "/" .Values.hostPaths.dataLog -}}
{{- $logsAuthSecret := $outputs.logsAuthSecret -}}
{{- $tracesAuthSecret := $outputs.tracesAuthSecret -}}
{{- $metricsAuthSecretData := dict -}}
{{- $logsAuthSecretData := dict -}}
{{- $tracesAuthSecretData := dict -}}
{{- if ne $metricsAuthSecret "" -}}
  {{- $secret := lookup "v1" "Secret" .Release.Namespace $metricsAuthSecret -}}
  {{- if $secret -}}{{- $metricsAuthSecretData = ($secret.data | default dict) -}}{{- end -}}
{{- end -}}
{{- if ne $logsAuthSecret "" -}}
  {{- $secret := lookup "v1" "Secret" .Release.Namespace $logsAuthSecret -}}
  {{- if $secret -}}{{- $logsAuthSecretData = ($secret.data | default dict) -}}{{- end -}}
{{- end -}}
{{- if and $outputs.tracesEnabled (ne $tracesAuthSecret "") -}}
  {{- $secret := lookup "v1" "Secret" .Release.Namespace $tracesAuthSecret -}}
  {{- if $secret -}}{{- $tracesAuthSecretData = ($secret.data | default dict) -}}{{- end -}}
{{- end }}
    metadata:
      labels:
        {{- include "cube.selectorLabels" . | nindent 8 }}
        app.kubernetes.io/component: node-otelcol
      annotations:
{{- if ne $metricsAuthSecret "" }}
        checksum/metrics-auth-secret: {{ $metricsAuthSecretData | toJson | sha256sum | quote }}
{{- end }}
{{- if ne $logsAuthSecret "" }}
        checksum/logs-auth-secret: {{ $logsAuthSecretData | toJson | sha256sum | quote }}
{{- end }}
{{- if and $outputs.tracesEnabled (ne $tracesAuthSecret "") }}
        checksum/traces-auth-secret: {{ $tracesAuthSecretData | toJson | sha256sum | quote }}
{{- end }}
    spec:
      serviceAccountName: {{ include "cube.nodeServiceAccountName" . }}
      hostNetwork: true
      dnsPolicy: ClusterFirstWithHostNet
      {{- with .Values.imagePullSecrets }}
      imagePullSecrets:
        {{- toYaml . | nindent 8 }}
      {{- end }}
      {{- include "cube.computePlacement" . | nindent 6 }}
      containers:
        - name: otelcol
          image: {{ $obs.otelCollector.image | quote }}
          imagePullPolicy: {{ $obs.otelCollector.pullPolicy | default "IfNotPresent" }}
          args: ["--config=/etc/otelcol/otelcol.yaml"]
          securityContext:
            runAsUser: 0
          # hostNetwork: probe the loopback-only health_check via 127.0.0.1.
          readinessProbe:
            httpGet:
              host: 127.0.0.1
              path: /
              port: 13133
            initialDelaySeconds: 5
            periodSeconds: 10
            timeoutSeconds: 3
          livenessProbe:
            httpGet:
              host: 127.0.0.1
              path: /
              port: 13133
            initialDelaySeconds: 30
            periodSeconds: 20
            timeoutSeconds: 3
          env:
            - name: CUBE_NODE_NAME
              valueFrom:
                fieldRef:
                  fieldPath: spec.nodeName
            - name: CUBE_HOSTFS_ROOT
              value: "/hostfs"
{{- if $outputs.tracesEnabled }}
            - name: CUBE_HOST_IP
              valueFrom:
                fieldRef:
                  fieldPath: status.hostIP
{{- end }}
{{- with (include "cube.observability.authEnv" (dict "root" . "metrics" true "logs" $logsEnabled "traces" $outputs.tracesEnabled)) }}
{{- . | nindent 12 }}
{{- end }}
          {{- with $obs.otelCollector.resources }}
          resources:
            {{- toYaml . | nindent 12 }}
          {{- end }}
          volumeMounts:
            - name: config
              mountPath: /etc/otelcol
              readOnly: true
            - name: state
              mountPath: /var/lib/otelcol
            - name: hostfs-proc
              mountPath: /hostfs/proc
              readOnly: true
            - name: hostfs-sys
              mountPath: /hostfs/sys
              readOnly: true
            - name: hostfs-data
              mountPath: /hostfs/data
              readOnly: true
            {{- if $logsEnabled }}
            - name: cubelet-logs
              mountPath: {{ .Values.hostPaths.dataCubelet }}/log
              readOnly: true
            {{- end }}
            {{- if $nodeComponentLogsEnabled }}
            - name: component-logs
              mountPath: {{ $componentLogPath | quote }}
              readOnly: true
            - name: node-log-files
              mountPath: {{ $dataLogDir | quote }}
              readOnly: true
            {{- end }}
      volumes:
        - name: config
          configMap:
            name: {{ $fullname }}-node-otelcol-config
        - name: state
          hostPath:
            path: {{ $otelStateHostPath | quote }}
            type: DirectoryOrCreate
        - name: hostfs-proc
          hostPath:
            path: /proc
            type: Directory
        - name: hostfs-sys
          hostPath:
            path: /sys
            type: Directory
        - name: hostfs-data
          hostPath:
            path: /data
            type: DirectoryOrCreate
        {{- if $logsEnabled }}
        - name: cubelet-logs
          hostPath:
            path: {{ .Values.hostPaths.dataCubelet }}/log
            type: DirectoryOrCreate
        {{- end }}
        {{- if $nodeComponentLogsEnabled }}
        - name: component-logs
          hostPath:
            path: {{ $componentLogPath | quote }}
            type: Directory
        - name: node-log-files
          hostPath:
            path: {{ $dataLogDir | quote }}
            type: DirectoryOrCreate
        {{- end }}
{{- end -}}
