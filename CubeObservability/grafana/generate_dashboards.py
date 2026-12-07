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


def variables(level):
    result = [{"name": "datasource", "label": "Prometheus", "type": "datasource",
               "query": "prometheus", "refresh": 1, "current": {}, "options": [],
               "hide": 0, "multi": False, "includeAll": False, "skipUrlSync": False}]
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


def panel_builder():
    panels = []
    y = 0
    next_id = 0
    active_row = None
    row_y = 0

    def add(title, queries=None, unit="short", kind="timeseries", description="", full=False, height=None, collapsed=False):
        nonlocal y, next_id, active_row, row_y
        next_id += 1
        width = 24 if full or kind in ("row", "text", "table") else 12
        h = height if height is not None else (1 if kind == "row" else 5 if kind == "text" else 8)
        if kind == "row":
            active_row = None
            x, py = 0, y
            y += h
            panel = {"id": next_id, "title": title, "type": kind,
                     "gridPos": {"h": h, "w": width, "x": x, "y": py}, "description": description,
                     "collapsed": collapsed, "panels": []}
            panels.append(panel)
            if collapsed:
                active_row = panel
                row_y = y
            return panel
        container = active_row["panels"] if active_row is not None else panels
        last = container[-1] if container else None
        if width == 12 and last and last["gridPos"]["w"] == 12 and last["gridPos"]["x"] == 0:
            x, py = 12, last["gridPos"]["y"]
        elif active_row is not None:
            x, py = 0, row_y
            row_y += h
        else:
            x, py = 0, y
            y += h
        panel = {"id": next_id, "title": title, "type": kind,
                 "gridPos": {"h": h, "w": width, "x": x, "y": py}, "description": description}
        if kind == "text":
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
                             "color": {"mode": "palette-classic"}}, "overrides": []},
                options={"showHeader": True, "cellHeight": "sm"} if table else
                        {"legend": {"displayMode": "table", "placement": "bottom", "calcs": ["lastNotNull"]},
                         "tooltip": {"mode": "multi", "sort": "desc"}})
        container.append(panel)
        return panel

    return panels, add


def dashboard(level):
    panels, base_add = panel_builder()
    node_count = selector("cubesandbox_node_sandbox_count", level, node_only=True)
    node_available = selector("cubesandbox_node_sandbox_available_count", level, node_only=True)
    heartbeat = f"0 * sum(max by (cluster,node) ({node_count}))"

    def anchor_zero(expr, label_text=""):
        fallback = heartbeat
        for label in ("sandbox_id", "container_id"):
            if "{{" + label + "}}" in label_text:
                fallback = f'label_replace({fallback}, "{label}", "none", "", "")'
        return f"({expr}) or on() ({fallback})"

    def add(title, queries=None, unit="short", kind="timeseries", description="", full=False, collapsed=False, zero_fill=True):
        if kind == "timeseries" and zero_fill and queries:
            queries = [(anchor_zero(expr, label_text), label_text) for expr, label_text in queries]
        panel = base_add(title, queries, unit, kind, description, full, collapsed=collapsed)
        if kind == "table":
            target_level = "node" if level == "cluster" else "sandbox"
            url = f'/d/cubesandbox-{target_level}?var-cluster=${{__data.fields.cluster}}&var-node=${{__data.fields.node}}'
            if target_level == "sandbox":
                url += '&var-sandbox_id=${__data.fields.sandbox_id}'
            panel["fieldConfig"]["overrides"] = [{"matcher": {"id": "byName", "options": "node" if level == "cluster" else "sandbox_id"}, "properties": [{"id": "links", "value": [{"title": "Open details", "url": url}]}]}]
        return panel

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
             "When node heartbeat metrics (`cubesandbox_node_sandbox_count`) are arriving, aggregate time-series panels with no matching workload or limit series fall back to 0 so healthy idle clusters stay distinct from lost telemetry (which renders as No data). "
             "A finite-limit value of 0 means no finite cgroup limit was exported; unlimited limits are omitted and are not a zero cap. "
             "Guest Workload and Guest lifecycle rows are collapsed by default because Cubelet defaults to `export_scopes = [\"host_sandbox\"]`; expand them when `guest_workload` or `all` is enabled. "
             "Guest rates exclude observed epoch-change windows; they are not exact rollback accounting. "
             "Dropdowns are scoped by cluster → node → sandbox → guest container, and refresh with the selected time range. "
             "Node inventory counters are node context, not a sandbox running-state count.")
    add("About", kind="text", description=about)
    add("Inventory and sample coverage", kind="row")
    add("Node context: sandbox inventory / available samples", [(f"sum(max by (cluster,node) ({node_count}))", "Inventory"), (anchor_zero(f"sum(max by (cluster,node) ({node_available}))", "Available samples"), "Available samples")], zero_fill=False)
    add("Host / guest sampled workloads", [(f'count({s("cubesandbox_host_sandbox_memory_current_bytes")})', "Host samples"), (f'count({s("cubesandbox_guest_workload_memory_current_bytes", True)})', "Guest samples")])
    for guest in (False, True):
        prefix = "cubesandbox_guest_workload_" if guest else "cubesandbox_host_sandbox_"
        scope_name = "Guest Workload" if guest else "Host Sandbox"
        add(scope_name + " · CPU", kind="row", collapsed=guest)
        usage = prefix + "cpu_usage_seconds_total"
        limit = prefix + "cpu_limit_cores"
        add("CPU usage / exported limit", [(aggregate(rate(usage, guest), guest), legend("Usage", guest)), (aggregate(s(limit, guest), guest), legend("Finite limit", guest))], "cores")
        match = identity if guest else "cluster,node,sandbox_id"
        utilization = f'100 * {aggregate(f"({rate(usage, guest)} and on ({match}) ({s(limit, guest)} > 0))", guest)} / {aggregate(f"(({s(limit, guest)} > 0) and on ({match}) {rate(usage, guest)})", guest)}'
        add("CPU utilization · positive-limit samples only", [(utilization, legend("Utilization", guest))], "percent", description="Usage and denominator include only identities with an exported positive CPU limit. Falls back to 0 while node metrics are reporting.")
        add("CPU user / system usage", [(aggregate(rate(prefix + "cpu_user_seconds_total", guest), guest), legend("User", guest)), (aggregate(rate(prefix + "cpu_system_seconds_total", guest), guest), legend("System", guest))], "cores")
        add("CPU throttled time rate", [(aggregate(rate(prefix + "cpu_throttled_seconds_total", guest), guest), legend("Throttled s/s", guest))], "short")
        periods = aggregate(rate(prefix + "cpu_periods_total", guest), guest)
        throttled = aggregate(rate(prefix + "cpu_throttled_periods_total", guest), guest)
        add("CPU scheduling / throttled periods per second", [(periods, legend("Periods/s", guest)), (throttled, legend("Throttled periods/s", guest))], "ops")
        add("CPU throttled-period ratio", [(f"100 * {throttled} / ({periods} > 0)", legend("Throttled periods", guest))], "percent")
        add(scope_name + " · Memory", kind="row", collapsed=guest)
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
    add("Guest lifecycle · current epoch", kind="row", collapsed=True)
    epoch = s("cubesandbox_guest_workload_metrics_epoch", True)
    started = s("cubesandbox_guest_workload_metrics_epoch_start_time_seconds", True)
    add("Current guest epoch generation", [(epoch, "{{node}} / {{sandbox_id}} / {{container_id}}")], "short", "table", description="Generation is an identity-local gauge, never sum generations across workloads.", full=True)
    add("Guest epoch start time", [(f"1000 * {started}", "{{node}} / {{sandbox_id}} / {{container_id}}")], "dateTimeAsIso", "table", full=True)
    add("Guest epoch age", [(f"time() - {started}", "{{sandbox_id}} / {{container_id}}")], "s")
    add("Observed guest epoch changes in selected range", [(aggregate(f"changes({epoch}[$__range])", True), legend("Observed changes", True))], "short", description="Only changes visible in the sampled series; not a total of newly created sandboxes or exact rollback events.")
    links = [{"title": LEVELS[target] + " metrics", "type": "link", "url": f"/d/cubesandbox-{target}", "includeVars": True, "keepTime": True, "targetBlank": False} for target in LEVELS if target != level]
    log_url = '/d/cubesandbox-logs?var-cluster=${cluster:percentencode}'
    if level != "cluster":
        log_url += '&var-node=${node:percentencode}'
    if level == "sandbox":
        log_url += '&var-sandbox_id=${sandbox_id:percentencode}'
    links.append({"title": "Logs", "type": "link", "url": log_url, "includeVars": False, "keepTime": True, "targetBlank": False})
    return {"id": None, "uid": "cubesandbox-" + level, "title": "CubeSandbox · " + LEVELS[level] + " Metrics",
            "schemaVersion": 39, "version": 1, "editable": True, "style": "dark", "timezone": "browser",
            "tags": ["cubesandbox", "metrics", level], "refresh": "30s", "time": {"from": "now-1h", "to": "now"},
            "timepicker": {}, "annotations": {"list": []}, "links": links, "templating": {"list": variables(level)}, "panels": panels}


COMPONENT_JOB = 'job="cubesandbox-components"'


def components_dashboard():
    scope = f'{COMPONENT_JOB},cluster=~"${{cluster:regex}}",node=~"${{node:regex}}",component=~"${{component:regex}}"'
    templating = [variables("cluster")[0],
                  variable("cluster", "Cluster", f"label_values(up{{{COMPONENT_JOB}}}, cluster)"),
                  variable("node", "Node", f'label_values(up{{{COMPONENT_JOB},cluster=~"${{cluster:regex}}"}}, node)', True),
                  variable("component", "Component", f'label_values(up{{{COMPONENT_JOB},cluster=~"${{cluster:regex}}",node=~"${{node:regex}}"}}, component)', True)]
    legend = "{{component}} {{node}} {{instance}}"
    panels, add = panel_builder()
    add("About", kind="text", height=3,
        description="### Component metrics\nProcess metrics of the CubeSandbox components that serve `/metrics` "
                    "(scrape job `cubesandbox-components`). A component appears here once it exposes the endpoint; "
                    "its logs are in the Logs dashboard under Component logs.")
    status = add("Scrape status (1 = up)", [(f"up{{{scope}}}", legend)], "short", "table", height=6)
    status["transformations"] = [{"id": "organize", "options": {
        "excludeByName": {name: True for name in ("Time", "__name__", "job", "cubesandbox_cluster_id", "host_name", "service_instance_id", "service_name")},
        "renameByName": {"Value": "up"}}}]
    add("Targets up", [(f"sum by (component) (up{{{scope}}})", "{{component}}")])
    add("CPU usage", [(f"rate(process_cpu_seconds_total{{{scope}}}[$__rate_interval])", legend)], "cores")
    add("Resident memory", [(f"process_resident_memory_bytes{{{scope}}}", legend)], "bytes")
    add("Goroutines", [(f"go_goroutines{{{scope}}}", legend)])
    add("Open file descriptors", [(f"process_open_fds{{{scope}}}", legend)])
    add("Uptime", [(f"time() - process_start_time_seconds{{{scope}}}", legend)], "s")
    links = [{"title": "Component logs", "type": "link", "url": "/d/cubesandbox-logs?var-cluster=${cluster:percentencode}&var-node=${node:percentencode}&${component:queryparam}",
              "includeVars": False, "keepTime": True, "targetBlank": False}]
    links += [{"title": label + " metrics", "type": "link", "url": f"/d/cubesandbox-{level}", "includeVars": False, "keepTime": True, "targetBlank": False} for level, label in LEVELS.items()]
    return {"id": None, "uid": "cubesandbox-components", "title": "CubeSandbox · Component Metrics",
            "schemaVersion": 39, "version": 1, "editable": True, "style": "dark", "timezone": "browser",
            "tags": ["cubesandbox", "metrics", "components"], "refresh": "30s", "time": {"from": "now-1h", "to": "now"},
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
