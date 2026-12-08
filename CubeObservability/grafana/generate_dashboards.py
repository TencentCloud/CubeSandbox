#!/usr/bin/env python3
# SPDX-License-Identifier: Apache-2.0
import argparse
import json
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
SOURCE = ROOT / "CubeObservability/grafana/dashboards"
CHART = ROOT / "deploy/kubernetes/chart/files/cube-observability/grafana/dashboards"
DS = {"type": "prometheus", "uid": "$datasource"}
SEEDS = "cubesandbox_node_sandbox_count|cubesandbox_host_sandbox_memory_current_bytes|cubesandbox_guest_workload_memory_current_bytes"
LEVELS = {"cluster": "Cluster", "node": "Node", "sandbox": "Sandbox"}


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
        result.append(variable("node", "Node", f'label_values({{__name__=~"{SEEDS}",job="cubesandbox-resource",cluster=~"${{cluster:regex}}"}}, node)'))
    if level == "sandbox":
        seeds = "cubesandbox_host_sandbox_memory_current_bytes|cubesandbox_guest_workload_memory_current_bytes"
        result.append(variable("sandbox_id", "Sandbox", f'label_values({{__name__=~"{seeds}",job="cubesandbox-resource",cluster=~"${{cluster:regex}}",node=~"${{node:regex}}"}}, sandbox_id)'))
        result.append(variable("container_id", "Guest container", 'label_values(cubesandbox_guest_workload_memory_current_bytes{job="cubesandbox-resource",cluster=~"${cluster:regex}",node=~"${node:regex}",sandbox_id=~"${sandbox_id:regex}"}, container_id)', True))
    return result


def selector(metric, level, guest=False, node_only=False):
    labels = ['job="cubesandbox-resource"', 'cluster=~"${cluster:regex}"']
    if level != "cluster":
        labels.append('node=~"${node:regex}"')
    if level == "sandbox" and not node_only:
        labels.append('sandbox_id=~"${sandbox_id:regex}"')
        if guest:
            labels.append('container_id=~"${container_id:regex}"')
    return metric + "{" + ",".join(labels) + "}"


def panel_builder(table_links=None):
    panels = []
    y = 0
    next_id = 0

    def add(title, queries=None, unit="short", kind="timeseries", description="", full=False, height=None, interval=None):
        nonlocal y, next_id
        next_id += 1
        width = 24 if full or kind in ("row", "text", "table") else 12
        h = height if height is not None else (1 if kind == "row" else 5 if kind == "text" else 8)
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


def dashboard(level):
    target_level = "node" if level == "cluster" else "sandbox"
    url = f'/d/cubesandbox-{target_level}?var-cluster=${{__data.fields.cluster}}&var-node=${{__data.fields.node}}'
    if target_level == "sandbox":
        url += '&var-sandbox_id=${__data.fields.sandbox_id}'
    panels, add = panel_builder([{"matcher": {"id": "byName", "options": "node" if level == "cluster" else "sandbox_id"}, "properties": [{"id": "links", "value": [{"title": "Open details", "url": url}]}]}])

    identity = "cluster,node,sandbox_id,container_id"

    def aggregate(expr, guest=False):
        if level == "sandbox" and guest:
            return f"sum by (container_id) ({expr})"
        return f"sum({expr})"

    def s(metric, guest=False):
        return selector(metric, level, guest)

    def rate(metric, guest=False):
        expr = f"rate({s(metric, guest)}[$__rate_interval])"
        if guest:
            expr = f'({expr} unless on ({identity}) (changes({s("cubesandbox_guest_workload_metrics_epoch", True)}[$__rate_interval]) > 0))'
        return expr

    def legend(text, guest=False):
        return text + (" {{container_id}}" if guest and level == "sandbox" else "")

    about = (f"### {LEVELS[level]} resource metrics\n"
             "Host Sandbox measures the host cgroup (including runtime); Guest Workload measures the workload inside the sandbox. "
             "These are sandbox resource totals, **not physical node/cluster capacity**, and must not be added together. "
             "CPU rates are cores; throttled time is seconds/second. Limits are sums of exported finite limits, not physical capacity. "
             "No sample is not zero. Guest rates exclude observed epoch-change windows; they are not exact rollback accounting. "
             "Dropdowns are scoped by cluster → node → sandbox → guest container, and refresh with the selected time range. "
             "Node inventory counters are node context, not a sandbox running-state count.")
    add("About", kind="text", description=about)
    add("Inventory and sample coverage", kind="row")
    node_count = selector("cubesandbox_node_sandbox_count", level, node_only=True)
    node_available = selector("cubesandbox_node_sandbox_available_count", level, node_only=True)
    add("Node context: sandbox inventory / available samples", [(f"sum(max by (cluster,node) ({node_count}))", "Inventory"), (f"sum(max by (cluster,node) ({node_available}))", "Available samples")])
    add("Host / guest sampled workloads", [(f'count({s("cubesandbox_host_sandbox_memory_current_bytes")})', "Host samples"), (f'count({s("cubesandbox_guest_workload_memory_current_bytes", True)})', "Guest samples")])
    for guest in (False, True):
        prefix = "cubesandbox_guest_workload_" if guest else "cubesandbox_host_sandbox_"
        scope_name = "Guest Workload" if guest else "Host Sandbox"
        add(scope_name + " · CPU", kind="row")
        usage = prefix + "cpu_usage_seconds_total"
        limit = prefix + "cpu_limit_cores"
        add("CPU usage / exported limit", [(aggregate(rate(usage, guest), guest), legend("Usage", guest)), (aggregate(s(limit, guest), guest), legend("Finite limit", guest))], "cores")
        match = identity if guest else "cluster,node,sandbox_id"
        utilization = f'100 * {aggregate(f"({rate(usage, guest)} and on ({match}) ({s(limit, guest)} > 0))", guest)} / {aggregate(f"(({s(limit, guest)} > 0) and on ({match}) {rate(usage, guest)})", guest)}'
        add("CPU utilization · positive-limit samples only", [(utilization, legend("Utilization", guest))], "percent", description="Usage and denominator include only identities with an exported positive CPU limit.")
        add("CPU user / system usage", [(aggregate(rate(prefix + "cpu_user_seconds_total", guest), guest), legend("User", guest)), (aggregate(rate(prefix + "cpu_system_seconds_total", guest), guest), legend("System", guest))], "cores")
        add("CPU throttled time rate", [(aggregate(rate(prefix + "cpu_throttled_seconds_total", guest), guest), legend("Throttled s/s", guest))], "short")
        periods = aggregate(rate(prefix + "cpu_periods_total", guest), guest)
        throttled = aggregate(rate(prefix + "cpu_throttled_periods_total", guest), guest)
        add("CPU scheduling / throttled periods per second", [(periods, legend("Periods/s", guest)), (throttled, legend("Throttled periods/s", guest))], "ops")
        add("CPU throttled-period ratio", [(f"100 * {throttled} / ({periods} > 0)", legend("Throttled periods", guest))], "percent")
        add(scope_name + " · Memory", kind="row")
        current = prefix + "memory_current_bytes"
        memory_limit = prefix + "memory_limit_bytes"
        failures = prefix + "memory_failures_total"
        add("Memory current / exported finite limit", [(aggregate(s(current, guest), guest), legend("Current", guest)), (aggregate(s(memory_limit, guest), guest), legend("Finite limit", guest))], "bytes")
        memory_utilization = f'100 * {aggregate(f"({s(current, guest)} and on ({match}) ({s(memory_limit, guest)} > 0))", guest)} / {aggregate(f"({s(memory_limit, guest)} > 0)", guest)}'
        add("Memory utilization · positive-limit samples only", [(memory_utilization, legend("Utilization", guest))], "percent")
        add("Memory limit failures · observed rate", [(aggregate(rate(failures, guest), guest), legend("Failures/s", guest))], "ops", description="Cgroup memory limit failures are not a count of OOM kills.")
        add("Exported CPU / memory limit coverage", [(f'count({s(limit, guest)})', "CPU limits"), (f'count({s(memory_limit, guest)})', "Memory limits")], "short")
        if level != "sandbox":
            group = "cluster,node" if level == "cluster" else "cluster,node,sandbox_id"
            add("Workload memory · drill down", [(f'sum by ({group}) ({s(current, guest)})', "Memory")], "bytes", "table", full=True)
    add("Guest lifecycle · current epoch", kind="row")
    epoch = s("cubesandbox_guest_workload_metrics_epoch", True)
    started = s("cubesandbox_guest_workload_metrics_epoch_start_time_seconds", True)
    add("Current guest epoch generation", [(epoch, "{{node}} / {{sandbox_id}} / {{container_id}}")], "short", "table", description="Generation is an identity-local gauge, never sum generations across workloads.", full=True)
    add("Guest epoch start time", [(f"1000 * {started}", "{{node}} / {{sandbox_id}} / {{container_id}}")], "dateTimeAsIso", "table", full=True)
    add("Guest epoch age", [(f"time() - {started}", "{{sandbox_id}} / {{container_id}}")], "s")
    add("Observed guest epoch changes in selected range", [(aggregate(f"changes({epoch}[$__range])", True), legend("Observed changes", True))], "short", description="Only changes visible in the sampled series; not a total of newly created sandboxes or exact rollback events.")
    links = [{"title": LEVELS[target] + " metrics", "type": "link", "url": f"/d/cubesandbox-{target}", "includeVars": True, "keepTime": True, "targetBlank": False} for target in LEVELS if target != level]
    links.append({"title": "Component metrics", "type": "link", "url": "/d/cubesandbox-components", "includeVars": False, "keepTime": True, "targetBlank": False})
    links.append({"title": "Network metrics", "type": "link", "url": "/d/cubesandbox-network", "includeVars": True, "keepTime": True, "targetBlank": False})
    log_url = '/d/cubesandbox-logs?var-cluster=${cluster:percentencode}'
    if level != "cluster":
        log_url += '&var-node=${node:percentencode}'
    if level == "sandbox":
        log_url += '&var-sandbox_id=${sandbox_id:percentencode}'
    links.append({"title": "Logs", "type": "link", "url": log_url, "includeVars": False, "keepTime": True, "targetBlank": False})
    return dashboard_document("cubesandbox-" + level, "CubeSandbox · " + LEVELS[level] + " Metrics",
                              ["cubesandbox", "metrics", level], links, variables(level), panels)


def network_dashboard():
    panels, add = panel_builder()

    def nsel(metric, sandbox=False, snat=False):
        labels = ['job="cubesandbox-network"', 'cluster=~"${cluster:regex}"', 'node=~"${node:regex}"']
        if sandbox:
            labels.append('sandbox_ip=~"${sandbox_ip:regex}"')
        if snat:
            labels.append('snat_ip=~"${snat_ip:regex}"')
        return metric + "{" + ",".join(labels) + "}"

    def nrate(metric):
        return f"sum(rate({nsel(metric, sandbox=True)}[$__rate_interval]))"

    add("About", kind="text", description=(
        "### CubeSandbox network metrics\n"
        "Collected from Cubelet `/v1/metrics/network` as `job=\"cubesandbox-network\"`. "
        "Sandbox series are keyed by `sandbox_ip`, not `sandbox_id`. "
        "Forwarded traffic and drops are separate counters; do not add SNAT allocation failures to the drop counters. "
        "SNAT unused/capacity is node-IP-wide physical source-port occupancy, not destination-specific headroom. "
        "`exporter_up` is one series per source (`sandbox`, `session`, `snat`): 0 means that source was unreadable. "
        "No sample is not zero."))
    add("Exporter health", kind="row")
    add("Source readable", [(f"min by (source) ({nsel('cubesandbox_network_exporter_up')})", "{{source}}")],
        description="1 means that source was read on the last scrape. A 0 does not zero the other families.")
    add("Sandbox traffic", kind="row")
    # Network metrics are scraped every 30s while one-click provisions Prometheus
    # with timeInterval=5s ($__rate_interval=20s on default ranges). Floor the
    # panel interval at 2m (4 * 30s) so rate() always spans multiple scrapes.
    add("Forwarded throughput", [
        (f"8 * {nrate('cubesandbox_network_sandbox_ingress_bytes_total')}", "Ingress"),
        (f"8 * {nrate('cubesandbox_network_sandbox_egress_bytes_total')}", "Egress")], "bps", interval="2m")
    add("Forwarded packets", [
        (nrate("cubesandbox_network_sandbox_ingress_packets_total"), "Ingress"),
        (nrate("cubesandbox_network_sandbox_egress_packets_total"), "Egress")], "pps", interval="2m")
    add("Dropped packets", [
        (nrate("cubesandbox_network_sandbox_ingress_drop_packets_total"), "Ingress drops"),
        (nrate("cubesandbox_network_sandbox_egress_drop_packets_total"), "Egress drops")], "pps", interval="2m")
    add("Dropped bytes", [
        (f"8 * {nrate('cubesandbox_network_sandbox_ingress_drop_bytes_total')}", "Ingress"),
        (f"8 * {nrate('cubesandbox_network_sandbox_egress_drop_bytes_total')}", "Egress")], "bps", interval="2m")
    egress_fwd = nrate("cubesandbox_network_sandbox_egress_packets_total")
    egress_drop = nrate("cubesandbox_network_sandbox_egress_drop_packets_total")
    ingress_fwd = nrate("cubesandbox_network_sandbox_ingress_packets_total")
    ingress_drop = nrate("cubesandbox_network_sandbox_ingress_drop_packets_total")
    add("Drop ratio", [
        (f"100 * {ingress_drop} / (({ingress_fwd} + {ingress_drop}) > 0)", "Ingress"),
        (f"100 * {egress_drop} / (({egress_fwd} + {egress_drop}) > 0)", "Egress")], "percent",
        description="Drops divided by forwarded plus dropped packets.", interval="2m")
    add("SNAT allocation failures", [(nrate("cubesandbox_network_sandbox_snat_alloc_failures_total"), "Failures/s")], "ops",
        description="A reason-specific subset of egress drops. Do not add this rate to the drop rate.", interval="2m")
    add("Egress throughput by sandbox", [(
        f"sum by (cluster, node, sandbox_ip) (8 * rate({nsel('cubesandbox_network_sandbox_egress_bytes_total', sandbox=True)}[$__rate_interval]))",
        "Egress")], "bps", "table", full=True, interval="2m")
    add("Sessions", kind="row")
    add("Sessions in use", [(f"sum by (packet_class) ({nsel('cubesandbox_network_sessions_in_use', sandbox=True)})", "{{packet_class}}")],
        description="Surviving sessions. Classes are snat, l7_proxy, port_mapping, and hairpin.")
    add("SNAT ports", kind="row")
    unused = nsel("cubesandbox_network_snat_ports_unused", snat=True)
    capacity = nsel("cubesandbox_network_snat_ports_capacity", snat=True)
    add("Unused ports / capacity", [(unused, "{{node}} {{snat_ip}} unused"), (capacity, "{{node}} {{snat_ip}} capacity")])
    add("Port occupancy", [(f"100 * (1 - {unused} / ({capacity} > 0))", "{{node}} {{snat_ip}}")], "percent",
        description="Node-IP-wide physical source-port occupancy. One port number can be reused for different destinations. Alert on allocation failures.")
    variable_list = [
        datasource_variable(),
        variable("cluster", "Cluster", 'label_values(cubesandbox_network_exporter_up{job="cubesandbox-network"}, cluster)'),
        variable("node", "Node", 'label_values(cubesandbox_network_exporter_up{job="cubesandbox-network",cluster=~"${cluster:regex}"}, node)'),
        variable("sandbox_ip", "Sandbox IP", 'label_values(cubesandbox_network_sandbox_egress_bytes_total{job="cubesandbox-network",cluster=~"${cluster:regex}",node=~"${node:regex}"}, sandbox_ip)', True),
        variable("snat_ip", "SNAT IP", 'label_values(cubesandbox_network_snat_ports_capacity{job="cubesandbox-network",cluster=~"${cluster:regex}",node=~"${node:regex}"}, snat_ip)', True),
    ]
    links = [{"title": LEVELS[level] + " metrics", "type": "link", "url": f"/d/cubesandbox-{level}",
              "includeVars": True, "keepTime": True, "targetBlank": False} for level in LEVELS]
    links.append({"title": "Component metrics", "type": "link", "url": "/d/cubesandbox-components",
                  "includeVars": False, "keepTime": True, "targetBlank": False})
    links.append({"title": "Logs", "type": "link",
                  "url": "/d/cubesandbox-logs?var-cluster=${cluster:percentencode}&var-node=${node:percentencode}",
                  "includeVars": False, "keepTime": True, "targetBlank": False})
    return dashboard_document("cubesandbox-network", "CubeSandbox · Network Metrics",
                              ["cubesandbox", "metrics", "network"], links, variable_list, panels)


COMPONENT_JOB = 'job="cubesandbox-components"'


def components_dashboard():
    scope = f'{COMPONENT_JOB},cluster=~"${{cluster:regex}}",node=~"${{node:regex}}",component=~"${{component:regex}}"'
    templating = [datasource_variable(),
                  variable("cluster", "Cluster", f"label_values(up{{{COMPONENT_JOB}}}, cluster)"),
                  variable("node", "Node", f'label_values(up{{{COMPONENT_JOB},cluster=~"${{cluster:regex}}"}}, node)', True),
                  variable("component", "Component", f'label_values(up{{{COMPONENT_JOB},cluster=~"${{cluster:regex}}",node=~"${{node:regex}}"}}, component)', True)]
    legend = "{{component}} {{node}} {{instance}}"
    panels, add = panel_builder()
    add("About", kind="text", height=4,
        description="### Component metrics\nMetrics of CubeSandbox components that serve `/metrics` "
                    "(scrape job `cubesandbox-components`). Go process panels (`process_*`, `go_*`) apply to "
                    "Go components such as CubeMaster and CubeTemplateCenter; CubeProxy (OpenResty/Lua) "
                    "exposes request, in-flight, and upstream latency series (`cube_proxy_*`) shown in the "
                    "CubeProxy row below when `cubeProxy.metrics` is enabled. Component logs are in the Logs "
                    "dashboard under Component logs.")
    add("Overview & Go process metrics", kind="row")
    status = add("Scrape status (1 = up)", [(f"up{{{scope}}}", legend)], "short", "table", height=6)
    status["transformations"] = [{"id": "organize", "options": {
        "excludeByName": {name: True for name in ("Time", "__name__", "job", "cubesandbox_cluster_id", "host_name", "service_instance_id", "service_name")},
        "renameByName": {"Value": "up"}}}]
    add("Targets up", [(f"sum by (component) (up{{{scope}}})", "{{component}}")])
    add("CPU usage (Go processes)", [(f"rate(process_cpu_seconds_total{{{scope}}}[$__rate_interval])", legend)], "cores")
    add("Resident memory (Go processes)", [(f"process_resident_memory_bytes{{{scope}}}", legend)], "bytes")
    add("Goroutines (Go processes)", [(f"go_goroutines{{{scope}}}", legend)])
    add("Open file descriptors (Go processes)", [(f"process_open_fds{{{scope}}}", legend)])
    add("Uptime (Go processes)", [(f"time() - process_start_time_seconds{{{scope}}}", legend)], "s")
    add("CubeProxy request metrics", kind="row")
    add("CubeProxy request rate",
        [(f"sum by (route, method, result) (rate(cube_proxy_request_total{{{scope}}}[$__rate_interval]))", "{{route}} {{method}} {{result}}")],
        "reqps",
        description="Populated when CubeProxy metrics scraping is enabled (`CUBE_PROXY_METRICS_ENABLE=1` in one-click or `cubeProxy.metrics.enabled=true` with a non-loopback `cubeProxy.metrics.listen` in Helm).")
    add("CubeProxy error rate",
        [(f'sum by (route, method) (rate(cube_proxy_request_total{{{scope},result="fail"}}[$__rate_interval]))', "{{route}} {{method}}")],
        "reqps")
    add("CubeProxy in-flight requests",
        [(f"sum by (route) (cube_proxy_inflight_requests{{{scope}}})", "{{route}}")],
        "short")
    add("CubeProxy upstream response latency",
        [(f"histogram_quantile(0.50, sum by (le, route) (rate(cube_proxy_upstream_response_seconds_bucket{{{scope}}}[$__rate_interval])))", "p50 {{route}}"),
         (f"histogram_quantile(0.95, sum by (le, route) (rate(cube_proxy_upstream_response_seconds_bucket{{{scope}}}[$__rate_interval])))", "p95 {{route}}")],
        "s")
    links = [{"title": "Component logs", "type": "link", "url": "/d/cubesandbox-logs?var-cluster=${cluster:percentencode}&${node:queryparam}&${component:queryparam}",
              "includeVars": False, "keepTime": True, "targetBlank": False}]
    links += [{"title": label + " metrics", "type": "link", "url": f"/d/cubesandbox-{level}", "includeVars": False, "keepTime": True, "targetBlank": False} for level, label in LEVELS.items()]
    links.append({"title": "Network metrics", "type": "link", "url": "/d/cubesandbox-network", "includeVars": False, "keepTime": True, "targetBlank": False})
    return dashboard_document("cubesandbox-components", "CubeSandbox · Component Metrics",
                              ["cubesandbox", "metrics", "components"], links, templating, panels)


TEMPO_DS = {"type": "tempo", "uid": "${tempo}"}
SPAN_CALLS = "traces_span_metrics_calls_total"
SPAN_DURATION = "traces_span_metrics_duration_milliseconds_bucket"


def traces_dashboard():
    scope = 'cluster=~"${cluster:regex}",service_name=~"${service:regex}"'
    heartbeat = '0 * sum(max by (cluster,node) (cubesandbox_node_sandbox_count{job="cubesandbox-resource",cluster=~"${cluster:regex}"}))'

    def zero(expr, label):
        return f'({expr}) or on() (label_replace({heartbeat}, "{label}", "none", "", ""))'

    templating = [variables("cluster")[0],
                  {"name": "tempo", "label": "Tempo", "type": "datasource", "query": "tempo", "refresh": 1,
                   "current": {}, "options": [], "hide": 0, "multi": False, "includeAll": False, "skipUrlSync": False},
                  variable("cluster", "Cluster", 'label_values(cubesandbox_node_sandbox_count{job="cubesandbox-resource"}, cluster)'),
                  variable("service", "Service", f'label_values({SPAN_CALLS}{{cluster=~"${{cluster:regex}}"}}, service_name)', True),
                  {"name": "sandbox_id", "label": "Sandbox ID", "type": "textbox", "query": "", "hide": 0,
                   "current": {"text": "", "value": ""}, "options": [], "skipUrlSync": False}]
    panels, add = panel_builder()
    add("About", kind="text", height=4,
        description="### Traces\nSpan rates and durations come from the Collector's span metrics in Prometheus; "
                    "trace lists query Tempo. While node metrics are reporting, a service with no spans is drawn as 0. "
                    "Enable with CUBE_TRACES_ENABLED=1 (one-click) or observability.traces.enabled=true (Helm). "
                    "Enter a sandbox ID to list its traces.")
    add("Spans per second by service", [(zero(f"sum by (service_name) (rate({SPAN_CALLS}{{{scope}}}[$__rate_interval]))", "service_name"), "{{service_name}}")], "ops")
    add("Error spans per second by service", [(zero(f'sum by (service_name) (rate({SPAN_CALLS}{{{scope},status_code="STATUS_CODE_ERROR"}}[$__rate_interval]))', "service_name"), "{{service_name}}")], "ops")
    # Windows without new spans yield NaN; >= 0 drops them so the 0 fallback applies.
    add("P95 server span duration", [(zero(f'histogram_quantile(0.95, sum by (le, service_name, span_name) (rate({SPAN_DURATION}{{{scope},span_kind="SPAN_KIND_SERVER"}}[$__rate_interval]))) >= 0', "service_name"), "{{service_name}} {{span_name}}")], "ms", full=True)
    cluster_match = 'resource.cubesandbox.cluster.id = "${cluster}"'
    for title, query in (("Recent traces", '{ %s && resource.service.name =~ "${service:pipe}" }' % cluster_match),
                         ("Traces for sandbox ID", '{ %s && span.cube.sandbox_id = "${sandbox_id}" }' % cluster_match)):
        panel = add(title, [("", "")], kind="table", height=10)
        panel["datasource"] = TEMPO_DS
        panel["targets"] = [{"refId": "A", "datasource": TEMPO_DS, "queryType": "traceql", "query": query,
                             "limit": 20, "tableType": "traces"}]
    links = [{"title": "Component metrics", "type": "link", "url": "/d/cubesandbox-components", "includeVars": False, "keepTime": True, "targetBlank": False},
             {"title": "Logs", "type": "link", "url": "/d/cubesandbox-logs", "includeVars": False, "keepTime": True, "targetBlank": False}]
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
    document["links"] = [{"title": label + " metrics", "type": "link", "url": f"/d/cubesandbox-{level}", "includeVars": False, "keepTime": True, "targetBlank": False} for level, label in LEVELS.items()]
    document["links"].append({"title": "Component metrics", "type": "link", "url": "/d/cubesandbox-components", "includeVars": False, "keepTime": True, "targetBlank": False})
    document["links"].append({"title": "Network metrics", "type": "link", "url": "/d/cubesandbox-network", "includeVars": False, "keepTime": True, "targetBlank": False})
    # Cluster and node come from every CubeSandbox stream, so nodes that run
    # only control-plane components are selectable too.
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
            stream = '{service_name=~"cubesandbox-.+"' + ("" if item["name"] == "cluster" else ', cubesandbox_cluster_id=~"${cluster:regex}"') + "}"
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
