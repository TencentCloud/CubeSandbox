#!/usr/bin/env python3
# SPDX-License-Identifier: Apache-2.0
import argparse
import json
from pathlib import Path
from urllib.parse import quote

ROOT = Path(__file__).resolve().parents[2]
SOURCE = ROOT / "CubeObservability/grafana/dashboards"
CHART = ROOT / "deploy/kubernetes/chart/files/cube-observability/grafana/dashboards"
DS = {"type": "prometheus", "uid": "$datasource"}
SEEDS = "cubesandbox_node_sandbox_count|cubesandbox_host_sandbox_memory_current_bytes|cubesandbox_guest_workload_memory_current_bytes"
LEVELS = {"cluster": "Cluster", "node": "Node", "sandbox": "Sandbox"}
# Prometheus OTLP ingestion names the Collector's own series job="otelcol-contrib"
# (service.name) even when the scrape job is cubesandbox-otelcol. Keep both.
COMPONENT_JOBS = 'job=~"cubesandbox-(components|cubelet|otelcol)|otelcol-contrib"'


def variable(name, label, query, multi=False):
    result = {"name": name, "label": label, "type": "query", "datasource": DS,
              "query": {"query": query, "refId": "StandardVariableQuery"},
              "definition": query, "refresh": 2, "sort": 1, "hide": 0,
              "multi": multi, "includeAll": multi, "options": [], "skipUrlSync": False,
              "current": {}}
    if multi:
        result.update(allValue=".*", current={"text": "All", "value": "$__all"})
    return result


def datasource_variable():
    return {"name": "datasource", "label": "Prometheus", "type": "datasource",
            "query": "prometheus", "refresh": 1, "current": {}, "options": [],
            "hide": 0, "multi": False, "includeAll": False, "skipUrlSync": False}


def variables(level):
    result = [datasource_variable()]
    result.append(variable("cluster", "Cluster", f'label_values({{__name__=~"{SEEDS}",job="cubesandbox-resource"}}, cluster)'))
    if level != "cluster":
        result.append(variable("node", "Node", f'label_values({{__name__=~"{SEEDS}",job="cubesandbox-resource",cluster=~"${{cluster}}"}}, node)'))
    if level == "sandbox":
        seeds = "cubesandbox_host_sandbox_memory_current_bytes|cubesandbox_guest_workload_memory_current_bytes"
        result.append(variable("sandbox_id", "Sandbox", f'label_values({{__name__=~"{seeds}",job="cubesandbox-resource",cluster=~"${{cluster}}",node=~"${{node}}"}}, sandbox_id)'))
        result.append(variable("container_id", "Guest container", 'label_values(cubesandbox_guest_workload_memory_current_bytes{job="cubesandbox-resource",cluster=~"${cluster}",node=~"${node}",sandbox_id=~"${sandbox_id}"}, container_id)', True))
    return result


def selector(metric, level, guest=False, node_only=False):
    labels = ['job="cubesandbox-resource"', 'cluster=~"${cluster}"']
    if level != "cluster":
        labels.append('node=~"${node}"')
    if level == "sandbox" and not node_only:
        labels.append('sandbox_id=~"${sandbox_id}"')
        if guest:
            labels.append('container_id=~"${container_id}"')
    return metric + "{" + ",".join(labels) + "}"


def panel_builder(table_links=None):
    panels = []
    y = 0
    next_id = 0

    def add(title, queries=None, unit="short", kind="timeseries", description="", full=False, height=None, interval=None):
        nonlocal y, next_id
        next_id += 1
        width = 24 if full or kind in ("row", "text", "table") else 12
        h = height if height is not None else (1 if kind == "row" else 4 if kind == "text" else 8)
        last = panels[-1] if panels else None
        if width == 12 and last and last["gridPos"]["w"] == 12 and last["gridPos"]["x"] == 0:
            x, py = 12, last["gridPos"]["y"]
        else:
            x, py = 0, y
            y += h
        panel = {"id": next_id, "title": title, "type": kind,
                 "gridPos": {"h": h, "w": width, "x": x, "y": py}, "description": description}
        if interval is not None:
            panel["interval"] = interval
        if kind == "row":
            panel.update(collapsed=False, panels=[])
        elif kind == "text":
            panel["options"] = {"mode": "markdown", "content": description}
        else:
            table = kind == "table"
            panel.update(
                datasource=DS,
                targets=[{"refId": chr(65 + i), "expr": expr, "legendFormat": legend,
                          "range": not table, "instant": table,
                          "format": "table" if table else "time_series"}
                         for i, (expr, legend) in enumerate(queries or [])],
                fieldConfig={"defaults": {"unit": unit, "noValue": "No sample / not exported",
                             "color": {"mode": "palette-classic"}},
                             "overrides": table_links if (table and table_links) else []},
                options={"showHeader": True, "cellHeight": "sm"} if table else
                        {"legend": {"displayMode": "table", "placement": "bottom", "calcs": ["lastNotNull"]},
                         "tooltip": {"mode": "multi", "sort": "desc"}})
        panels.append(panel)
        return panel

    return panels, add


def dashboard_document(uid, title, tags, links, variable_list, panels):
    return {"id": None, "uid": uid, "title": title,
            "schemaVersion": 39, "version": 1, "editable": True, "style": "dark", "timezone": "browser",
            "tags": tags, "refresh": "30s", "time": {"from": "now-1h", "to": "now"},
            "timepicker": {}, "annotations": {"list": []}, "links": links, "templating": {"list": variable_list}, "panels": panels}


def standard_links(exclude):
    links = [{"title": LEVELS[target] + " metrics", "type": "link", "url": f"/d/cubesandbox-{target}",
              "includeVars": target in LEVELS and exclude in LEVELS, "keepTime": True, "targetBlank": False}
             for target in LEVELS if target != exclude]
    if exclude != "components":
        links.append({"title": "Component metrics", "type": "link", "url": "/d/cubesandbox-components",
                      "includeVars": False, "keepTime": True, "targetBlank": False})
    if exclude != "network":
        links.append({"title": "Network metrics", "type": "link", "url": "/d/cubesandbox-network",
                      "includeVars": exclude in LEVELS, "keepTime": True, "targetBlank": False})
    if exclude != "logs":
        log_url = "/d/cubesandbox-logs?var-cluster=${cluster:percentencode}"
        if exclude in ("node", "sandbox", "network"):
            log_url += "&var-node=${node:percentencode}"
        elif exclude == "components":
            log_url += "&${node:queryparam}&${component:queryparam}"
        if exclude == "sandbox":
            log_url += "&var-sandbox_id=${sandbox_id:percentencode}"
        links.append({"title": "Logs", "type": "link", "url": log_url,
                      "includeVars": False, "keepTime": True, "targetBlank": False})
    return links


def guest_rate(metric, level):
    identity = "cluster,node,sandbox_id,container_id"
    sel = selector(metric, level, guest=True)
    epoch = selector("cubesandbox_guest_workload_metrics_epoch", level, guest=True)
    return f'(rate({sel}[$__rate_interval]) unless on ({identity}) (changes({epoch}[$__rate_interval]) > 0))'


def cluster_dashboard():
    url = "/d/cubesandbox-node?var-cluster=${__data.fields.cluster}&var-node=${__data.fields.node}"
    panels, add = panel_builder([{"matcher": {"id": "byName", "options": "node"},
                                  "properties": [{"id": "links", "value": [{"title": "Open node", "url": url}]}]}])
    c_scope = 'cluster=~"${cluster}"'
    m_scope = f'job="cubesandbox-components",component="cube-master",{c_scope}'
    k_scope = f'job="cubesandbox-cubelet",{c_scope}'

    add("Cluster overview", kind="row")
    add("Nodes (active / empty)", [
        (f"max(scheduler_active_nodes{{{m_scope}}})", "Active nodes"),
        (f"max(scheduler_empty_nodes{{{m_scope}}})", "Empty nodes")])
    add("Sandboxes (inventory / sampled)", [
        (f"sum(max by (cluster,node) ({selector('cubesandbox_node_sandbox_count', 'cluster', node_only=True)}))", "Inventory"),
        (f"sum(max by (cluster,node) ({selector('cubesandbox_node_sandbox_available_count', 'cluster', node_only=True)}))", "Available samples")])
    add("Cluster quota (allocated vs capacity)", [
        (f'max by (resource, type) (scheduler_cluster_quota{{{m_scope}}})', "{{resource}} {{type}}")],
        description="Scheduler quota in CPU millicores and memory MiB.")
    add("Sandbox create rate (success / fail)", [
        (f"sum by (result) (rate(sandbox_create_attempts_total{{{m_scope}}}[$__rate_interval]))", "{{result}}")], "ops")
    add("Sandbox create latency (p50 / p95)", [
        (f"histogram_quantile(0.50, sum by (le) (rate(sandbox_create_duration_seconds_bucket{{{m_scope}}}[$__rate_interval])))", "p50"),
        (f"histogram_quantile(0.95, sum by (le) (rate(sandbox_create_duration_seconds_bucket{{{m_scope}}}[$__rate_interval])))", "p95")], "s")
    add("GC quarantined sandboxes", [
        (f"sum(cubebox_gc_quarantined_sandboxes_total{{{k_scope}}})", "Quarantined")],
        description="Sandboxes whose host resources could not be cleaned up by Cubelet GC.")
    add("Node drill-down", kind="row")
    add("Sandbox memory by node", [
        (f"sum by (cluster, node) ({selector('cubesandbox_host_sandbox_memory_current_bytes', 'cluster')})", "Host memory"),
        (f"sum by (cluster, node) ({selector('cubesandbox_host_sandbox_memory_anon_bytes', 'cluster')})", "Host anon"),
        (f"sum by (cluster, node) ({selector('cubesandbox_host_sandbox_memory_file_bytes', 'cluster')})", "Host file (page cache)")],
        "bytes", "table", full=True)
    return dashboard_document("cubesandbox-cluster", "CubeSandbox · Cluster Metrics",
                              ["cubesandbox", "metrics", "cluster"], standard_links("cluster"), variables("cluster"), panels)


def node_dashboard():
    url = "/d/cubesandbox-sandbox?var-cluster=${__data.fields.cluster}&var-node=${__data.fields.node}&var-sandbox_id=${__data.fields.sandbox_id}"
    panels, add = panel_builder([{"matcher": {"id": "byName", "options": "sandbox_id"},
                                  "properties": [{"id": "links", "value": [{"title": "Open sandbox", "url": url}]}]}])
    n_scope = 'cluster=~"${cluster}",node=~"${node}"'
    k_scope = f'job="cubesandbox-cubelet",{n_scope}'

    add("Host capacity", kind="row")
    add("Host CPU usage", [
        (f'100 * (1 - sum by (node) (rate(system_cpu_time_seconds_total{{{n_scope},state="idle"}}[$__rate_interval])) / sum by (node) (rate(system_cpu_time_seconds_total{{{n_scope}}}[$__rate_interval])))', "{{node}} CPU %")],
        "percent", description="Idle time over all CPU states, so the percentage stays in range whether the collector reports per-CPU or aggregated series.", interval="2m")
    add("Host load average", [
        (f"avg by (node) (system_cpu_load_average_1m{{{n_scope}}})", "{{node}} 1m"),
        (f"avg by (node) (system_cpu_load_average_5m{{{n_scope}}})", "{{node}} 5m"),
        (f"avg by (node) (system_cpu_load_average_15m{{{n_scope}}})", "{{node}} 15m")])
    add("Host memory utilization", [
        (f'100 * sum by (node) (system_memory_usage_bytes{{{n_scope},state="used"}}) / sum by (node) (system_memory_usage_bytes{{{n_scope}}})', "{{node}}")],
        "percent")
    add("Host filesystem usage", [
        (f'100 * sum by (node, mountpoint) (system_filesystem_usage_bytes{{{n_scope},state="used"}}) / (sum by (node, mountpoint) (system_filesystem_usage_bytes{{{n_scope},state=~"used|free"}}) > 0)', "{{node}} {{mountpoint}}")],
        "percent", description="Mounted host filesystems (e.g. /data in Helm; / and /data in one-click).")

    add("Node sandboxes & health", kind="row")
    add("MVMs & realtime create/destroy concurrency", [
        (f"sum by (node) (cube_cubebox_scheduler_mvm_num{{{k_scope}}})", "{{node}} MVMs"),
        (f"sum by (node) (cube_cubebox_scheduler_mvm_running_num{{{k_scope}}})", "{{node}} running"),
        (f"sum by (node) (cube_cubebox_scheduler_realtime_create_num{{{k_scope}}})", "{{node}} creating"),
        (f"sum by (node) (cube_cubebox_scheduler_realtime_destroy_num{{{k_scope}}})", "{{node}} destroying")])
    add("GC quarantined & memory failures", [
        (f"sum by (node) (cubebox_gc_quarantined_sandboxes_total{{{k_scope}}})", "{{node}} GC quarantined"),
        (f"sum(rate({selector('cubesandbox_host_sandbox_memory_failures_total', 'node')}[$__rate_interval]))", "Host mem failures/s"),
        (f"sum({guest_rate('cubesandbox_guest_workload_memory_failures_total', 'node')})", "Guest mem failures/s")])
    add("Sandbox CPU usage vs finite limit", [
        (f"sum(rate({selector('cubesandbox_host_sandbox_cpu_usage_seconds_total', 'node')}[$__rate_interval]))", "Host CPU"),
        (f"sum({guest_rate('cubesandbox_guest_workload_cpu_usage_seconds_total', 'node')})", "Guest CPU"),
        (f"sum({selector('cubesandbox_host_sandbox_cpu_limit_cores', 'node')})", "Host finite limit")], "cores")
    add("Sandbox memory usage vs finite limit", [
        (f"sum({selector('cubesandbox_host_sandbox_memory_current_bytes', 'node')})", "Host current"),
        (f"sum({selector('cubesandbox_host_sandbox_memory_anon_bytes', 'node')})", "Host anon"),
        (f"sum({selector('cubesandbox_host_sandbox_memory_file_bytes', 'node')})", "Host file (page cache)"),
        (f"sum({selector('cubesandbox_guest_workload_memory_current_bytes', 'node', guest=True)})", "Guest memory"),
        (f"sum({selector('cubesandbox_host_sandbox_memory_limit_bytes', 'node')})", "Host finite limit")], "bytes",
        description="Host current includes reclaimable page cache; use Host anon for non-reclaimable memory.")
    add("Sandboxes on node (drill-down)", [
        (f"sum by (cluster, node, sandbox_id) ({selector('cubesandbox_host_sandbox_memory_current_bytes', 'node')})", "Host memory")],
        "bytes", "table", full=True)
    return dashboard_document("cubesandbox-node", "CubeSandbox · Node Metrics",
                              ["cubesandbox", "metrics", "node"], standard_links("node"), variables("node"), panels)


def sandbox_dashboard():
    panels, add = panel_builder()
    add("Sandbox resources", kind="row")
    add("CPU usage vs limit", [
        (f"sum(rate({selector('cubesandbox_host_sandbox_cpu_usage_seconds_total', 'sandbox')}[$__rate_interval]))", "Host usage"),
        (f"sum({selector('cubesandbox_host_sandbox_cpu_limit_cores', 'sandbox')})", "Host limit"),
        (f"sum by (container_id) ({guest_rate('cubesandbox_guest_workload_cpu_usage_seconds_total', 'sandbox')})", "Guest {{container_id}}"),
        (f"sum by (container_id) ({selector('cubesandbox_guest_workload_cpu_limit_cores', 'sandbox', guest=True)})", "Guest limit {{container_id}}")], "cores")
    host_periods = f"sum(rate({selector('cubesandbox_host_sandbox_cpu_periods_total', 'sandbox')}[$__rate_interval]))"
    host_throttled = f"sum(rate({selector('cubesandbox_host_sandbox_cpu_throttled_periods_total', 'sandbox')}[$__rate_interval]))"
    guest_periods = f"sum by (container_id) ({guest_rate('cubesandbox_guest_workload_cpu_periods_total', 'sandbox')})"
    guest_throttled = f"sum by (container_id) ({guest_rate('cubesandbox_guest_workload_cpu_throttled_periods_total', 'sandbox')})"
    add("CPU throttled-period ratio", [
        (f"100 * {host_throttled} / ({host_periods} > 0)", "Host throttled %"),
        (f"100 * {guest_throttled} / ({guest_periods} > 0)", "Guest {{container_id}} %")], "percent")
    add("Memory usage vs limit", [
        (f"sum({selector('cubesandbox_host_sandbox_memory_current_bytes', 'sandbox')})", "Host current"),
        (f"sum({selector('cubesandbox_host_sandbox_memory_anon_bytes', 'sandbox')})", "Host anon"),
        (f"sum({selector('cubesandbox_host_sandbox_memory_file_bytes', 'sandbox')})", "Host file (page cache)"),
        (f"sum({selector('cubesandbox_host_sandbox_memory_limit_bytes', 'sandbox')})", "Host limit"),
        (f"sum by (container_id) ({selector('cubesandbox_guest_workload_memory_current_bytes', 'sandbox', guest=True)})", "Guest {{container_id}}"),
        (f"sum by (container_id) ({selector('cubesandbox_guest_workload_memory_limit_bytes', 'sandbox', guest=True)})", "Guest limit {{container_id}}")], "bytes",
        description="Host current includes reclaimable page cache; use Host anon for non-reclaimable memory.")
    add("Memory limit failures", [
        (f"sum(rate({selector('cubesandbox_host_sandbox_memory_failures_total', 'sandbox')}[$__rate_interval]))", "Host failures/s"),
        (f"sum by (container_id) ({guest_rate('cubesandbox_guest_workload_memory_failures_total', 'sandbox')})", "Guest {{container_id}} failures/s")], "ops")
    epoch = selector("cubesandbox_guest_workload_metrics_epoch", "sandbox", guest=True)
    add("Observed guest epoch changes", [
        (f"sum by (container_id) (changes({epoch}[$__range]))", "{{container_id}}")],
        description="Guest metrics epoch changes visible in the selected range. A change means that container's guest counters reset.")
    return dashboard_document("cubesandbox-sandbox", "CubeSandbox · Sandbox Metrics",
                              ["cubesandbox", "metrics", "sandbox"], standard_links("sandbox"), variables("sandbox"), panels)


def dashboard(level):
    return {"cluster": cluster_dashboard, "node": node_dashboard, "sandbox": sandbox_dashboard}[level]()


def network_dashboard():
    panels, add = panel_builder()

    def nsel(metric, sandbox=False, snat=False):
        labels = ['job="cubesandbox-network"', 'cluster=~"${cluster}"', 'node=~"${node}"']
        if sandbox:
            labels.append('sandbox_ip=~"${sandbox_ip}"')
        if snat:
            labels.append('snat_ip=~"${snat_ip}"')
        return metric + "{" + ",".join(labels) + "}"

    def nrate(metric):
        return f"sum(rate({nsel(metric, sandbox=True)}[$__rate_interval]))"

    add("Network health & traffic", kind="row")
    add("Exporter health", [(f"min by (source) ({nsel('cubesandbox_network_exporter_up')})", "{{source}}")],
        description="1 means that network metric source was readable on the last scrape.")
    add("Forwarded throughput", [
        (f"8 * {nrate('cubesandbox_network_sandbox_ingress_bytes_total')}", "Ingress"),
        (f"8 * {nrate('cubesandbox_network_sandbox_egress_bytes_total')}", "Egress")], "bps", interval="2m")
    add("Dropped packets", [
        (nrate("cubesandbox_network_sandbox_ingress_drop_packets_total"), "Ingress drops"),
        (nrate("cubesandbox_network_sandbox_egress_drop_packets_total"), "Egress drops")], "pps", interval="2m")
    egress_fwd = nrate("cubesandbox_network_sandbox_egress_packets_total")
    egress_drop = nrate("cubesandbox_network_sandbox_egress_drop_packets_total")
    ingress_fwd = nrate("cubesandbox_network_sandbox_ingress_packets_total")
    ingress_drop = nrate("cubesandbox_network_sandbox_ingress_drop_packets_total")
    add("Drop ratio", [
        (f"100 * {ingress_drop} / (({ingress_fwd} + {ingress_drop}) > 0)", "Ingress"),
        (f"100 * {egress_drop} / (({egress_fwd} + {egress_drop}) > 0)", "Egress")], "percent", interval="2m")
    add("Sessions in use", [(f"sum by (packet_class) ({nsel('cubesandbox_network_sessions_in_use', sandbox=True)})", "{{packet_class}}")])
    unused = nsel("cubesandbox_network_snat_ports_unused", snat=True)
    capacity = nsel("cubesandbox_network_snat_ports_capacity", snat=True)
    add("SNAT port occupancy", [(f"100 * (1 - {unused} / ({capacity} > 0))", "{{node}} {{snat_ip}}")], "percent")
    add("SNAT allocation failures", [(nrate("cubesandbox_network_sandbox_snat_alloc_failures_total"), "Failures/s")], "ops", interval="2m")
    add("Egress throughput by sandbox", [(
        f"sum by (cluster, node, sandbox_ip) (8 * rate({nsel('cubesandbox_network_sandbox_egress_bytes_total', sandbox=True)}[$__rate_interval]))",
        "Egress")], "bps", "table", full=True, interval="2m")
    variable_list = [
        datasource_variable(),
        variable("cluster", "Cluster", 'label_values(cubesandbox_network_exporter_up{job="cubesandbox-network"}, cluster)'),
        variable("node", "Node", 'label_values(cubesandbox_network_exporter_up{job="cubesandbox-network",cluster=~"${cluster}"}, node)'),
        variable("sandbox_ip", "Sandbox IP", 'label_values(cubesandbox_network_sandbox_egress_bytes_total{job="cubesandbox-network",cluster=~"${cluster}",node=~"${node}"}, sandbox_ip)', True),
        variable("snat_ip", "SNAT IP", 'label_values(cubesandbox_network_snat_ports_capacity{job="cubesandbox-network",cluster=~"${cluster}",node=~"${node}"}, snat_ip)', True),
    ]
    return dashboard_document("cubesandbox-network", "CubeSandbox · Network Metrics",
                              ["cubesandbox", "metrics", "network"], standard_links("network"), variable_list, panels)


def components_dashboard():
    scope = f'{COMPONENT_JOBS},cluster=~"${{cluster}}",node=~"${{node}}",component=~"${{component}}"'
    templating = [datasource_variable(),
                  variable("cluster", "Cluster", f"label_values(up{{{COMPONENT_JOBS}}}, cluster)"),
                  variable("node", "Node", f'label_values(up{{{COMPONENT_JOBS},cluster=~"${{cluster}}"}}, node)', True),
                  variable("component", "Component", f'label_values(up{{{COMPONENT_JOBS},cluster=~"${{cluster}}",node=~"${{node}}"}}, component)', True)]
    legend = "{{component}} {{node}} {{instance}}"
    panels, add = panel_builder()

    add("Component health & process resources", kind="row")
    status = add("Scrape status (1 = up)", [(f"up{{{scope}}}", legend)], "short", "table", height=6)
    status["transformations"] = [{"id": "organize", "options": {
        "excludeByName": {name: True for name in ("Time", "__name__", "job", "cubesandbox_cluster_id", "host_name", "service_instance_id", "service_name")},
        "renameByName": {"Value": "up"}}}]
    add("Process CPU usage", [(f"rate(process_cpu_seconds_total{{{scope}}}[$__rate_interval])", legend)], "cores")
    add("Process resident memory", [(f"process_resident_memory_bytes{{{scope}}}", legend)], "bytes")
    add("Goroutines", [(f"go_goroutines{{{scope}}}", legend)])
    add("Open file descriptors", [(f"process_open_fds{{{scope}}}", legend)])
    add("Uptime", [(f"time() - process_start_time_seconds{{{scope}}}", legend)], "s")

    add("CubeMaster", kind="row")
    add("Scheduler attempts", [
        (f"sum by (result, reason) (rate(scheduler_attempts_total{{{scope}}}[$__rate_interval]))", "{{result}} {{reason}}")], "ops")
    add("Sandbox create attempts", [
        (f"sum by (result) (rate(sandbox_create_attempts_total{{{scope}}}[$__rate_interval]))", "{{result}}")], "ops")
    add("Sandbox create latency (p50 / p95)", [
        (f"histogram_quantile(0.50, sum by (le) (rate(sandbox_create_duration_seconds_bucket{{{scope}}}[$__rate_interval])))", "p50"),
        (f"histogram_quantile(0.95, sum by (le) (rate(sandbox_create_duration_seconds_bucket{{{scope}}}[$__rate_interval])))", "p95")], "s")
    add("Cluster quota (allocated vs capacity)", [
        (f"max by (resource, type) (scheduler_cluster_quota{{{scope}}})", "{{resource}} {{type}}")])

    add("Cubelet", kind="row")
    add("MVMs & realtime create/destroy", [
        (f"sum by (node) (cube_cubebox_scheduler_mvm_num{{{scope}}})", "{{node}} MVMs"),
        (f"sum by (node) (cube_cubebox_scheduler_mvm_running_num{{{scope}}})", "{{node}} running"),
        (f"sum by (node) (cube_cubebox_scheduler_realtime_create_num{{{scope}}})", "{{node}} creating"),
        (f"sum by (node) (cube_cubebox_scheduler_realtime_destroy_num{{{scope}}})", "{{node}} destroying")])
    add("GC quarantined sandboxes", [
        (f"sum by (node) (cubebox_gc_quarantined_sandboxes_total{{{scope}}})", "{{node}}")])
    add("GC cleanup attempts", [
        (f"sum by (outcome) (rate(cubebox_gc_cleanup_attempts_total{{{scope}}}[$__rate_interval]))", "{{outcome}}")], "ops")
    add("Image pulls (rate & in-progress)", [
        (f"sum by (status) (rate(cube_cubebox_image_host_pull_total{{{scope}}}[$__rate_interval]))", "pull {{status}}/s"),
        (f"sum(cube_cubebox_image_host_in_progress_pulls_total{{{scope}}})", "in-progress")])

    add("CubeAPI & CubeOps", kind="row")
    add("CubeAPI request rate & errors", [
        (f"sum by (route, status) (rate(cube_api_http_requests_total{{{scope}}}[$__rate_interval]))", "{{route}} {{status}}"),
        (f"sum by (reason) (rate(cube_api_auth_failures_total{{{scope}}}[$__rate_interval]))", "auth {{reason}}"),
        (f"sum by (kind) (rate(cube_api_upstream_errors_total{{{scope}}}[$__rate_interval]))", "upstream {{kind}}")],
        "reqps")
    add("CubeAPI request latency (p50 / p95)", [
        (f"histogram_quantile(0.50, sum by (le) (rate(cube_api_http_request_duration_seconds_bucket{{{scope}}}[$__rate_interval])))", "p50"),
        (f"histogram_quantile(0.95, sum by (le) (rate(cube_api_http_request_duration_seconds_bucket{{{scope}}}[$__rate_interval])))", "p95")],
        "s")
    add("CubeOps managed nodes",
        [(f"max by (status) (cube_ops_nodes_total{{{scope}}})", "{{status}}")])
    add("CubeOps heartbeat errors & warehouse jobs", [
        (f"sum(rate(cube_ops_heartbeat_errors_total{{{scope}}}[$__rate_interval]))", "heartbeat errors/s"),
        (f"sum by (result) (rate(cube_ops_warehouse_jobs_total{{{scope}}}[$__rate_interval]))", "warehouse {{result}}/s")], "ops")

    add("CubeTemplateCenter & CubeProxy", kind="row")
    add("TemplateCenter builds in-flight", [
        (f"sum(cube_tc_builds_inflight{{{scope}}})", "in-flight")])
    add("TemplateCenter build rate", [
        (f"sum by (result) (rate(cube_tc_build_total{{{scope}}}[$__rate_interval]))", "{{result}}/s")], "ops")
    add("TemplateCenter build duration (p50 / p95)", [
        (f"histogram_quantile(0.50, sum by (le) (rate(cube_tc_build_duration_seconds_bucket{{{scope}}}[$__rate_interval])))", "p50"),
        (f"histogram_quantile(0.95, sum by (le) (rate(cube_tc_build_duration_seconds_bucket{{{scope}}}[$__rate_interval])))", "p95")],
        "s")
    add("CubeProxy request rate",
        [(f"sum by (route, method, result) (rate(cube_proxy_request_total{{{scope}}}[$__rate_interval]))", "{{route}} {{method}} {{result}}")],
        "reqps")
    add("CubeProxy upstream response latency",
        [(f"histogram_quantile(0.50, sum by (le, route) (rate(cube_proxy_upstream_response_seconds_bucket{{{scope}}}[$__rate_interval])))", "p50 {{route}}"),
         (f"histogram_quantile(0.95, sum by (le, route) (rate(cube_proxy_upstream_response_seconds_bucket{{{scope}}}[$__rate_interval])))", "p95 {{route}}")],
        "s")
    add("CubeProxy in-flight requests",
        [(f"sum by (route) (cube_proxy_inflight_requests{{{scope}}})", "{{route}}")])
    add("CubeProxy route cache & Redis errors", [
        (f"sum by (result) (rate(cube_proxy_route_cache_total{{{scope}}}[$__rate_interval]))", "cache {{result}}/s"),
        (f"sum(rate(cube_proxy_redis_errors_total{{{scope}}}[$__rate_interval]))", "redis errors/s")], "ops")

    add("CubeEgress, Cubestor & OTel Collector", kind="row")
    add("CubeEgress requests & errors", [
        (f"sum by (scheme, status_class) (rate(cube_egress_requests_total{{{scope}}}[$__rate_interval]))", "{{scheme}} {{status_class}}"),
        (f"sum by (reason) (rate(cube_egress_policy_denied_total{{{scope}}}[$__rate_interval]))", "denied {{reason}}"),
        (f"sum(rate(cube_egress_tls_sign_errors_total{{{scope}}}[$__rate_interval]))", "tls sign errors"),
        (f"sum(rate(cube_egress_upstream_errors_total{{{scope}}}[$__rate_interval]))", "upstream 5xx")], "reqps")
    add("Cubestor NBD & backend ops / errors", [
        (f"sum by (op) (rate(cubestor_nbd_requests_total{{{scope}}}[$__rate_interval]))", "nbd {{op}}/s"),
        (f"sum(rate(cubestor_nbd_request_errors_total{{{scope}}}[$__rate_interval]))", "nbd errors/s"),
        (f"sum(rate(cubestor_backend_errors_total{{{scope}}}[$__rate_interval]))", "backend errors/s")], "ops")
    add("Exported & failed metric points", [
        (f'sum by (exporter) (rate({{__name__=~"otelcol_exporter_sent_metric_points(_total)?",{scope}}}[$__rate_interval]))', "sent {{exporter}}"),
        (f'sum by (exporter) (rate({{__name__=~"otelcol_exporter_send_failed_metric_points(_total)?",{scope}}}[$__rate_interval]))', "failed {{exporter}}")], "ops")
    add("Collector RSS memory", [
        (f'{{__name__=~"otelcol_process_memory_rss(_bytes)?",{scope}}}', "{{node}} {{instance}}")], "bytes")

    return dashboard_document("cubesandbox-components", "CubeSandbox · Component Metrics",
                              ["cubesandbox", "metrics", "components"], standard_links("components"), templating, panels)


TEMPO_DS = {"type": "tempo", "uid": "${tempo}"}
SPAN_CALLS = "traces_span_metrics_calls_total"
SPAN_DURATION = "traces_span_metrics_duration_milliseconds_bucket"


def tempo_explore_url(query, with_range=True):
    pane = {
        "datasource": "__TEMPO__",
        "queries": [{"refId": "A", "datasource": {"type": "tempo", "uid": "__TEMPO__"},
                     "queryType": "traceql", "query": query}],
    }
    if with_range:
        pane["range"] = {"from": "__FROM__", "to": "__TO__"}
    panes = quote(json.dumps({"a": pane}, separators=(",", ":")), safe="")
    return ("/explore?schemaVersion=1&panes=" + panes
            .replace("__TEMPO__", "${tempo:percentencode}")
            .replace("__TRACE_ID__", "${__value.raw:percentencode}")
            .replace("__FROM__", "${__from}")
            .replace("__TO__", "${__to}"))


def traces_dashboard():
    scope = 'cluster=~"${cluster}",service_name=~"${service}"'

    templating = [variables("cluster")[0],
                  {"name": "tempo", "label": "Tempo", "type": "datasource", "query": "tempo", "refresh": 1,
                   "current": {}, "options": [], "hide": 0, "multi": False, "includeAll": False, "skipUrlSync": False},
                  variable("cluster", "Cluster", f'label_values({SPAN_CALLS}, cluster)'),
                  variable("service", "Service", f'label_values({SPAN_CALLS}{{cluster=~"${{cluster}}"}}, service_name)', True),
                  {"name": "sandbox_id", "label": "Sandbox ID", "type": "textbox", "query": "", "hide": 0,
                   "current": {"text": "", "value": ""}, "options": [], "skipUrlSync": False}]
    trace_links = [{"matcher": {"id": "byRegexp", "options": "^[Tt]race[ _]?[Ii][Dd]$"},
                    "properties": [{"id": "links", "value": [
                        {"title": "Open trace in Explore", "url": tempo_explore_url("__TRACE_ID__"), "targetBlank": True}]}]}]
    panels, add = panel_builder(trace_links)
    add("About", kind="text", height=4,
        description="### Traces\nSpan rates and durations come from the Collector's span metrics in Prometheus; "
                    "trace lists query Tempo. Panels show data once traced traffic arrives. "
                    "Enable with ONE_CLICK_ENABLE_OBSERVABILITY=1 and CUBE_TRACES_ENABLED=1 (one-click) "
                    "or observability.enabled=true and observability.traces.enabled=true (Helm). "
                    "Enter a sandbox ID to list its traces, and select any Trace ID to open its waterfall in Explore.")
    add("Spans per second by service", [(f"sum by (service_name) (rate({SPAN_CALLS}{{{scope}}}[$__rate_interval]))", "{{service_name}}")], "ops")
    add("Error spans per second by service", [(f'sum by (service_name) (rate({SPAN_CALLS}{{{scope},status_code="STATUS_CODE_ERROR"}}[$__rate_interval]))', "{{service_name}}")], "ops")
    add("P95 server span duration", [(f'histogram_quantile(0.95, sum by (le, service_name, span_name) (rate({SPAN_DURATION}{{{scope},span_kind="SPAN_KIND_SERVER"}}[$__rate_interval]))) >= 0', "{{service_name}} {{span_name}}")], "ms", full=True)
    cluster_match = 'resource.cubesandbox.cluster.id = "${cluster}"'
    for title, query, desc in (
        ("Recent traces", '{ %s && resource.service.name =~ "${service:pipe}" }' % cluster_match,
         "Recent traces in the selected cluster matching the Service filter."),
        ("Traces for sandbox ID", '{ %s && span.cube.sandbox_id = ${sandbox_id:doublequote} }' % cluster_match,
         "Lists traces matching the selected cluster and Sandbox ID across all services (not restricted by the Service filter) so the full sandbox lifecycle remains visible.")):
        panel = add(title, [("", "")], kind="table", height=10, description=desc)
        panel["datasource"] = TEMPO_DS
        panel["targets"] = [{"refId": "A", "datasource": TEMPO_DS, "queryType": "traceql", "query": query,
                             "limit": 20, "tableType": "traces"}]
    links = [{"title": "Component metrics", "type": "link", "url": "/d/cubesandbox-components", "includeVars": False, "keepTime": True, "targetBlank": False},
             {"title": "Logs", "type": "dashboards", "tags": ["cubesandbox", "logs"], "asDropdown": False, "includeVars": False, "keepTime": True, "targetBlank": False},
             {"title": "Explore traces", "type": "link", "url": tempo_explore_url("", with_range=False), "includeVars": False, "keepTime": True, "targetBlank": True}]
    return {"id": None, "uid": "cubesandbox-traces", "title": "CubeSandbox · Traces",
            "schemaVersion": 39, "version": 1, "editable": True, "style": "dark", "timezone": "browser",
            "tags": ["cubesandbox", "traces"], "refresh": "30s", "time": {"from": "now-1h", "to": "now"},
            "timepicker": {}, "annotations": {"list": []}, "links": links, "templating": {"list": templating}, "panels": panels}


COMPONENT_LOG_ROW = "Component logs"
COMPONENT_LOG_PANELS = ("Component log volume", "Component error-like log volume", "Component log query")


def collapse_component_logs(document):
    children = {}
    top = []
    row = None
    for panel in document["panels"]:
        if panel["type"] == "row" and panel["title"].startswith(COMPONENT_LOG_ROW):
            for child in panel.pop("panels", []):
                children[child["title"]] = child
            panel["title"] = COMPONENT_LOG_ROW
            panel["collapsed"] = True
            row = panel
            top.append(panel)
        elif panel["title"] in COMPONENT_LOG_PANELS:
            children[panel["title"]] = panel
        else:
            top.append(panel)
    if row is not None:
        nested = []
        for title in COMPONENT_LOG_PANELS:
            child = children.get(title)
            if child is None:
                continue
            child["description"] = child["description"].replace("Component container log", "Component log").replace(" (Helm component logs)", "")
            nested.append(child)
        row["panels"] = nested
    document["panels"] = top


def simplify_logs(document, elasticsearch):
    collapse_component_logs(document)
    keep = {"About", "Sandbox logs", "Sandbox log volume by stream", "Sandbox stdout/stderr log query", COMPONENT_LOG_ROW}
    document["panels"] = [panel for panel in document["panels"] if panel["title"] in keep]
    y = 0
    for panel in document["panels"]:
        panel["gridPos"].update(x=0, y=y, w=24)
        if panel["type"] == "text":
            panel["options"]["content"] = (
                "## CubeSandbox logs\nSelect cluster and node, then filter sandbox stdout/stderr. "
                + ("Sandbox dropdowns follow cluster → node. The text filter uses Lucene syntax. " if elasticsearch else "Sandbox ID is a regex text filter so historical IDs remain searchable without high-cardinality index labels. The text filter uses RE2. ")
                + "Component logs are the CubeSandbox services' own logs; enable them with CUBE_LOGS_COMPONENTS_ENABLED=1 (one-click) or observability.logs.components.enabled=true (Helm).")
        y += panel["gridPos"]["h"]
        if panel["type"] == "row" and panel.get("collapsed"):
            cy = y
            for i, child in enumerate(panel.get("panels", [])):
                if child["type"] == "logs":
                    child["gridPos"].update(x=0, y=cy, w=24)
                    cy += child["gridPos"]["h"]
                else:
                    child["gridPos"].update(x=12 * (i % 2), y=cy, w=12)
                    if i % 2 == 1:
                        cy += child["gridPos"]["h"]
    document["links"] = standard_links("logs")
    for item in document["templating"]["list"]:
        if item["name"] not in ("cluster", "node", "sandbox_id"):
            continue
        service = "cubesandbox-sandbox" if item["name"] == "sandbox_id" else "cubesandbox-*"
        if elasticsearch:
            query = json.loads(item["query"])
            query["query"] = "service_name.keyword:" + service
            if item["name"] != "cluster":
                query["query"] += " AND cubesandbox_cluster_id.keyword:${cluster:lucene}"
            if item["name"] == "sandbox_id":
                query["query"] += " AND host_name.keyword:${node:lucene}"
            item["query"] = item["definition"] = json.dumps(query)
        elif item["name"] != "sandbox_id":
            stream = '{service_name=~"cubesandbox-.+"' + ("" if item["name"] == "cluster" else ', cubesandbox_cluster_id=~"${cluster}"') + "}"
            item["query"]["stream"] = stream
            item["definition"] = f"label_values({stream}, {item['query']['label']})"
    return document


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--check", action="store_true")
    args = parser.parse_args()
    documents = {f"cubesandbox-{level}.json": dashboard(level) for level in LEVELS}
    documents["cubesandbox-components.json"] = components_dashboard()
    documents["cubesandbox-network.json"] = network_dashboard()
    documents["cubesandbox-traces.json"] = traces_dashboard()
    for filename, document in documents.items():
        content = json.dumps(document, ensure_ascii=False, indent=2) + "\n"
        for directory in (SOURCE, CHART):
            path = directory / filename
            if args.check:
                if not path.exists() or path.read_text() != content:
                    raise SystemExit(f"dashboard drift: {path}")
            else:
                path.write_text(content)
    for filename in ("cubesandbox-logs.json", "cubesandbox-logs-elasticsearch.json"):
        document = simplify_logs(json.loads((SOURCE / filename).read_text()), "elasticsearch" in filename)
        content = json.dumps(document, ensure_ascii=False, indent=2) + "\n"
        for directory in (SOURCE, CHART):
            path = directory / filename
            if args.check:
                if path.read_text() != content:
                    raise SystemExit(f"dashboard drift: {path}")
            else:
                path.write_text(content)


if __name__ == "__main__":
    main()
