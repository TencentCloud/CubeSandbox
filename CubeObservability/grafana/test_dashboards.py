#!/usr/bin/env python3
# SPDX-License-Identifier: Apache-2.0
import json
import re
import unittest

from generate_dashboards import CHART, COMPONENT_JOBS, LEVELS, ROOT, SOURCE, components_dashboard, dashboard, network_dashboard, traces_dashboard


def iter_panels(panels):
    for panel in panels:
        yield panel
        yield from panel.get("panels", [])


def assert_non_overlapping(test_case, panels):
    rectangles = []
    for p in panels:
        g = p["gridPos"]
        rect = (g["x"], g["y"], g["x"] + g["w"], g["y"] + g["h"])
        for other in rectangles:
            test_case.assertFalse(rect[0] < other[2] and other[0] < rect[2] and rect[1] < other[3] and other[1] < rect[3])
        rectangles.append(rect)


class DashboardTests(unittest.TestCase):
    def test_key_metrics_and_safety_guards(self):
        expected_metrics = {
            "cluster": (
                "scheduler_active_nodes", "scheduler_empty_nodes", "scheduler_cluster_quota",
                "sandbox_create_attempts_total", "sandbox_create_duration_seconds_bucket",
                "cubebox_gc_quarantined_sandboxes_total", "cubesandbox_node_sandbox_count",
                "cubesandbox_host_sandbox_memory_anon_bytes", "cubesandbox_host_sandbox_memory_file_bytes",
            ),
            "node": (
                "system_cpu_time_seconds_total", "system_cpu_load_average_1m",
                "system_memory_usage_bytes", "system_filesystem_usage_bytes",
                "cube_cubebox_scheduler_mvm_num", "cubebox_gc_quarantined_sandboxes_total",
                "cubesandbox_host_sandbox_cpu_usage_seconds_total", "cubesandbox_host_sandbox_memory_current_bytes",
                "cubesandbox_host_sandbox_memory_anon_bytes", "cubesandbox_host_sandbox_memory_file_bytes",
            ),
            "sandbox": (
                "cubesandbox_host_sandbox_cpu_usage_seconds_total", "cubesandbox_guest_workload_cpu_usage_seconds_total",
                "cubesandbox_host_sandbox_cpu_throttled_periods_total", "cubesandbox_guest_workload_cpu_throttled_periods_total",
                "cubesandbox_host_sandbox_memory_current_bytes", "cubesandbox_host_sandbox_memory_anon_bytes",
                "cubesandbox_host_sandbox_memory_file_bytes", "cubesandbox_guest_workload_memory_current_bytes",
                "cubesandbox_host_sandbox_memory_failures_total", "cubesandbox_guest_workload_memory_failures_total",
                "cubesandbox_guest_workload_metrics_epoch",
            ),
        }
        source = (ROOT / "Cubelet/plugins/cube/internals/resourcemetrics/prometheus.go").read_text()
        exported_resource_metrics = set(re.findall(r'NewDesc\("(cubesandbox_[^"]+)"', source))
        self.assertEqual(len(exported_resource_metrics), 26)
        for level, metrics in expected_metrics.items():
            with self.subTest(level=level):
                doc = json.loads((SOURCE / f"cubesandbox-{level}.json").read_text())
                expressions = "\n".join(t["expr"] for p in iter_panels(doc["panels"]) for t in p.get("targets", []))
                referenced = set(re.findall(r"cubesandbox_[a-z_]+", expressions))
                self.assertTrue(referenced.issubset(exported_resource_metrics), referenced - exported_resource_metrics)
                for metric in metrics:
                    self.assertIn(metric, expressions)
                self.assertNotIn("clamp_min", expressions)
                self.assertNotIn("or vector(0)", expressions)
                self.assertNotIn("or on() vector(0)", expressions)
                if level != "cluster":
                    self.assertIn("unless on (cluster,node,sandbox_id,container_id)", expressions)

    def test_dependent_dropdowns_and_scope(self):
        for level, expected in (("cluster", ["datasource", "cluster"]),
                                ("node", ["datasource", "cluster", "node"]),
                                ("sandbox", ["datasource", "cluster", "node", "sandbox_id", "container_id"])):
            doc = dashboard(level)
            variables = doc["templating"]["list"]
            self.assertEqual([item["name"] for item in variables], expected)
            for item in variables[1:]:
                self.assertEqual(item["refresh"], 2)
                self.assertEqual(item["definition"], item["query"]["query"])
                self.assertEqual(item["multi"], item["name"] == "container_id")
                for parent in expected[1:expected.index(item["name"])]:
                    self.assertIn("${" + parent + "}", item["definition"])
            expressions = "\n".join(t["expr"] for p in iter_panels(doc["panels"]) for t in p.get("targets", []))
            if level == "cluster":
                self.assertNotIn("${node}", expressions)
                self.assertNotIn("${sandbox_id}", expressions)
            if level == "node":
                self.assertNotIn("${sandbox_id}", expressions)

    def test_unique_ids_layout_and_mirrors(self):
        uids = set()
        for level in (*LEVELS, "components", "network"):
            filename = f"cubesandbox-{level}.json"
            self.assertEqual((SOURCE / filename).read_bytes(), (CHART / filename).read_bytes())
            doc = json.loads((SOURCE / filename).read_text())
            self.assertNotIn(doc["uid"], uids)
            uids.add(doc["uid"])
            all_panels = list(iter_panels(doc["panels"]))
            self.assertEqual(len(all_panels), len({p["id"] for p in all_panels}))
            assert_non_overlapping(self, doc["panels"])
            for p in doc["panels"]:
                if p.get("collapsed"):
                    assert_non_overlapping(self, p.get("panels", []))

    def test_simple_logs_and_es_dropdowns(self):
        for filename in ("cubesandbox-logs.json", "cubesandbox-logs-elasticsearch.json"):
            doc = json.loads((SOURCE / filename).read_text())
            self.assertEqual((SOURCE / filename).read_bytes(), (CHART / filename).read_bytes())
            self.assertTrue(any(p["type"] == "logs" for p in doc["panels"]))
            rows = [p for p in doc["panels"] if p["title"] == "Component logs"]
            self.assertEqual(len(rows), 1)
            self.assertTrue(rows[0]["collapsed"])
            self.assertTrue(any(p["title"] == "Component log query" and p["type"] == "logs" for p in rows[0]["panels"]))
            for item in doc["templating"]["list"]:
                if item["name"] in ("cluster", "node"):
                    self.assertNotIn("cubesandbox-sandbox", json.dumps(item["query"]))

    def test_components_dashboard(self):
        doc = json.loads((SOURCE / "cubesandbox-components.json").read_text())
        self.assertEqual(doc, components_dashboard())
        self.assertEqual((SOURCE / "cubesandbox-components.json").read_bytes(), (CHART / "cubesandbox-components.json").read_bytes())
        self.assertEqual([v["name"] for v in doc["templating"]["list"]], ["datasource", "cluster", "node", "component"])
        expressions = [t["expr"] for p in iter_panels(doc["panels"]) for t in p.get("targets", [])]
        for expr in expressions:
            self.assertIn(COMPONENT_JOBS, expr)
            self.assertIn('component=~"${component}"', expr)
        joined = "\n".join(expressions)
        for metric in (
            "scheduler_attempts_total", "sandbox_create_attempts_total", "sandbox_create_duration_seconds_bucket",
            "scheduler_cluster_quota",
            "cube_cubebox_scheduler_mvm_num", "cubebox_gc_quarantined_sandboxes_total",
            "cubebox_gc_cleanup_attempts_total", "cube_cubebox_image_host_pull_total",
            "cube_proxy_request_total", "cube_proxy_inflight_requests", "cube_proxy_upstream_response_seconds_bucket",
            "cube_proxy_route_cache_total", "cube_proxy_redis_errors_total",
            "cube_api_http_requests_total", "cube_api_auth_failures_total", "cube_api_upstream_errors_total",
            "cube_ops_nodes_total", "cube_ops_heartbeat_errors_total", "cube_ops_warehouse_jobs_total",
            "cube_tc_builds_inflight", "cube_tc_build_total", "cube_tc_build_duration_seconds_bucket",
            "cube_egress_requests_total", "cube_egress_policy_denied_total", "cube_egress_tls_sign_errors_total",
            "cubestor_nbd_requests_total", "cubestor_backend_errors_total",
            "otelcol_exporter_sent_metric_points", "otelcol_process_memory_rss",
            "go_goroutines", "process_start_time_seconds",
        ):
            self.assertIn(metric, joined)

    def test_network_dashboard(self):
        source = (ROOT / "Cubelet/network/plugin_metrics.go").read_text()
        exported_network_metrics = set(re.findall(r'NewDesc\(\s*"(cubesandbox_network_[^"]+)"', source))
        self.assertEqual(len(exported_network_metrics), 13)
        doc = json.loads((SOURCE / "cubesandbox-network.json").read_text())
        self.assertEqual(doc, network_dashboard())
        expressions = "\n".join(t["expr"] for p in doc["panels"] for t in p.get("targets", []))
        referenced = set(re.findall(r"cubesandbox_network_[a-z_]+", expressions))
        self.assertTrue(referenced.issubset(exported_network_metrics), referenced - exported_network_metrics)
        for metric in (
            "cubesandbox_network_exporter_up",
            "cubesandbox_network_sandbox_ingress_bytes_total", "cubesandbox_network_sandbox_egress_bytes_total",
            "cubesandbox_network_sandbox_ingress_drop_packets_total", "cubesandbox_network_sandbox_egress_drop_packets_total",
            "cubesandbox_network_sessions_in_use",
            "cubesandbox_network_snat_ports_unused", "cubesandbox_network_snat_ports_capacity",
            "cubesandbox_network_sandbox_snat_alloc_failures_total",
        ):
            self.assertIn(metric, expressions)
        self.assertIn("Egress throughput by sandbox", [p["title"] for p in doc["panels"]])
        for panel in doc["panels"]:
            panel_exprs = [t["expr"] for t in panel.get("targets", [])]
            for expr in panel_exprs:
                self.assertIn('job="cubesandbox-network"', expr)
            if any("rate(" in expr for expr in panel_exprs):
                self.assertEqual(panel.get("interval"), "2m", panel["title"])
            if panel["title"] == "SNAT port occupancy":
                self.assertIn(" > 0)", panel_exprs[0])

    def test_dashboard_cross_links(self):
        all_dashboards = {
            "cubesandbox-cluster": "cubesandbox-cluster.json",
            "cubesandbox-node": "cubesandbox-node.json",
            "cubesandbox-sandbox": "cubesandbox-sandbox.json",
            "cubesandbox-components": "cubesandbox-components.json",
            "cubesandbox-network": "cubesandbox-network.json",
            "cubesandbox-logs": "cubesandbox-logs.json",
            "cubesandbox-logs-es": "cubesandbox-logs-elasticsearch.json",
        }
        for name, filename in all_dashboards.items():
            doc = json.loads((SOURCE / filename).read_text())
            urls = [link["url"] for link in doc["links"]]
            if name != "cubesandbox-network":
                self.assertTrue(any(u.startswith("/d/cubesandbox-network") for u in urls), name)
            if name != "cubesandbox-components":
                self.assertTrue(any(u.startswith("/d/cubesandbox-components") for u in urls), name)
            if not name.startswith("cubesandbox-logs"):
                self.assertTrue(any(u.startswith("/d/cubesandbox-logs") for u in urls), name)

    def test_traces_dashboard(self):
        from urllib.parse import parse_qs, urlparse

        doc = json.loads((SOURCE / "cubesandbox-traces.json").read_text())
        self.assertEqual(doc, traces_dashboard())
        self.assertEqual((SOURCE / "cubesandbox-traces.json").read_bytes(), (CHART / "cubesandbox-traces.json").read_bytes())
        self.assertEqual([v["name"] for v in doc["templating"]["list"]], ["datasource", "tempo", "cluster", "service", "sandbox_id"])
        tempo_tables = 0
        for panel in doc["panels"]:
            for target in panel.get("targets", []):
                if panel["datasource"]["type"] == "tempo":
                    self.assertEqual(target["queryType"], "traceql")
                    if "sandbox_id" in target["query"]:
                        self.assertIn("${sandbox_id:doublequote}", target["query"])
                        self.assertNotIn('"${sandbox_id:doublequote}"', target["query"])
                else:
                    self.assertIn("traces_span_metrics_", target["expr"])
                    self.assertNotIn('label_replace(', target["expr"])
                    self.assertNotIn(':regex', target["expr"])
            if panel.get("datasource", {}).get("type") == "tempo" and panel["type"] == "table":
                tempo_tables += 1
                overrides = panel["fieldConfig"]["overrides"]
                self.assertEqual(len(overrides), 1)
                self.assertEqual(overrides[0]["matcher"], {"id": "byRegexp", "options": "^[Tt]race[ _]?[Ii][Dd]$"})
                link_url = overrides[0]["properties"][0]["value"][0]["url"]
                parsed = urlparse(link_url)
                self.assertEqual(parsed.path, "/explore")
                panes = json.loads(parse_qs(parsed.query)["panes"][0])
                self.assertEqual(panes["a"]["datasource"], "${tempo:percentencode}")
                self.assertEqual(panes["a"]["queries"][0]["query"], "${__value.raw:percentencode}")
                self.assertEqual(panes["a"]["range"], {"from": "${__from}", "to": "${__to}"})
        self.assertEqual(tempo_tables, 2)
        self.assertTrue(any(link.get("url", "").startswith("/explore?schemaVersion=1&panes=") for link in doc["links"]))
        self.assertTrue(any(link.get("type") == "dashboards" and "logs" in link.get("tags", []) for link in doc["links"]))

    def test_deployment_assets_are_wired(self):
        for filename in ("CubeObservability/Dockerfile", "deploy/one-click/build-release-bundle.sh",
                         "deploy/one-click/observability/grafana/install.sh", "deploy/kubernetes/chart/templates/observability.yaml"):
            content = (ROOT / filename).read_text()
            for level in (*LEVELS, "components", "network", "traces"):
                self.assertIn("cubesandbox-" + level, content, filename)
        self.assertFalse((SOURCE / "cubesandbox-host-sandbox.json").exists())


if __name__ == "__main__":
    unittest.main()
