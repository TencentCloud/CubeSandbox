{{/*
Milliseconds for a single-unit Prometheus duration such as "500ms", "30s" or
"1m"; fails rendering on anything else so a bad value never reaches the
Collector, which would refuse to start.
*/}}
{{- define "cube.observability.durationMs" -}}
{{- $value := toString .value -}}
{{- if not (regexMatch "^[1-9][0-9]*(ms|s|m|h)$" $value) -}}
{{- fail (printf "%s must be a positive duration such as 30s or 1m, got %q" .name $value) -}}
{{- end -}}
{{- $number := regexFind "^[0-9]+" $value | int64 -}}
{{- $unit := trimPrefix (toString $number) $value -}}
{{- $scale := get (dict "ms" 1 "s" 1000 "m" 60000 "h" 3600000) $unit -}}
{{- mul $number $scale -}}
{{- end -}}

{{/*
Rendered node Collector config. The ConfigMap and the DaemonSet checksum/config
annotation both use this output, so any change to the rendered config rolls the
node-otelcol Pods; the Collector does not hot-reload a mounted config.
*/}}
{{- define "cube.observability.nodeOtelcolConfig" -}}
{{- $obs := .obs -}}
{{- $cubeletMetricsTarget := .cubeletMetricsTarget -}}
{{- $logsEnabled := .logsEnabled -}}
{{- $logsEs := .logsEs -}}
{{- $logsOtlp := .logsOtlp -}}
{{- $metricsRw := .metricsRw -}}
{{- $metricsOtlp := .metricsOtlp -}}
{{- $metricsAuthSecret := .metricsAuthSecret -}}
{{- $metricsAuthorizationKey := .metricsAuthorizationKey -}}
{{- $metricsTenantKey := .metricsTenantKey -}}
{{- $logsAuthSecret := .logsAuthSecret -}}
{{- $logsAuthorizationKey := .logsAuthorizationKey -}}
{{- $logsTenantKey := .logsTenantKey -}}
{{- $dataCubelet := .dataCubelet -}}
{{- $networkScrapeInterval := .networkScrapeInterval -}}
{{- $networkScrapeTimeout := .networkScrapeTimeout -}}
receivers:
  prometheus/cubelet_resource_metrics:
    config:
      scrape_configs:
        - job_name: cubesandbox-resource
          scrape_interval: {{ $obs.otelCollector.scrapeInterval | default "15s" | quote }}
          scrape_timeout: "10s"
          metrics_path: /v1/metrics/resource
          static_configs:
            - targets: [{{ $cubeletMetricsTarget | quote }}]
              labels:
                cluster: {{ $obs.clusterId | default "cubesandbox" | quote }}
                node: "${env:CUBE_NODE_NAME}"
        - job_name: cubesandbox-network
          scrape_interval: {{ $networkScrapeInterval | quote }}
          scrape_timeout: {{ $networkScrapeTimeout | quote }}
          metrics_path: /v1/metrics/network
          static_configs:
            - targets: [{{ $cubeletMetricsTarget | quote }}]
              labels:
                cluster: {{ $obs.clusterId | default "cubesandbox" | quote }}
                node: "${env:CUBE_NODE_NAME}"
{{- if $logsEnabled }}
  filelog/sandbox_stdio:
    include:
      - {{ $dataCubelet }}/log/*/stdout
      - {{ $dataCubelet }}/log/*/stderr
    start_at: beginning
    storage: file_storage
    include_file_path: true
    operators:
      - type: regex_parser
        parse_from: attributes["log.file.path"]
        regex: '^{{ $dataCubelet }}/log/(?P<cubesandbox_sandbox_id>[^/]+)/(?P<log_iostream>stdout|stderr)$'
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
          - set(attributes["log_file_path"], attributes["log.file.path"]) where attributes["log.file.path"] != nil
{{- end }}
  batch:
    send_batch_size: 1024
    timeout: 5s

exporters:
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
{{- if $logsEnabled }}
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
{{- end }}

extensions:
  health_check:
    endpoint: 127.0.0.1:13133
  file_storage:
    directory: /var/lib/otelcol/storage
    create_directory: true

service:
  extensions: [health_check, file_storage]
  pipelines:
    metrics:
      receivers: [prometheus/cubelet_resource_metrics]
      processors: [memory_limiter, resource/common, batch]
      exporters: [{{ if ne $metricsRw "" }}prometheus_remote_write{{ else }}otlp_http/metrics{{ end }}]
{{- if $logsEnabled }}
    logs:
      receivers: [filelog/sandbox_stdio]
      processors: [memory_limiter, resource/common{{ if ne $logsEs "" }}, transform/es_flat{{ end }}, batch]
      exporters: [{{ if ne $logsEs "" }}elasticsearch/logs{{ else }}otlp_http/logs{{ end }}]
{{- end }}
{{- end -}}
