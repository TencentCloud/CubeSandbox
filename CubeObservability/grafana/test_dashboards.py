#!/usr/bin/env python3
# SPDX-License-Identifier: Apache-2.0
import json
import re
import unittest
from pathlib import Path

from generate_dashboards import CHART, LEVELS, ROOT, SOURCE, components_dashboard, dashboard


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
    def test_all_exported_metrics_in_each_level(self):
        source = (ROOT / "Cubelet/plugins/cube/internals/resourcemetrics/prometheus.go").read_text()
        metrics = set(re.findall(r'NewDesc\("(cubesandbox_[^"]+)"', source))
        self.assertEqual(len(metrics), 24)
        for level in LEVELS:
            with self.subTest(level=level):
                doc = json.loads((SOURCE / f"cubesandbox-{level}.json").read_text())
                all_panels = list(iter_panels(doc["panels"]))
                expressions = "\n".join(target["expr"] for panel in all_panels for target in panel.get("targets", []))
                self.assertTrue(metrics.issubset(set(re.findall(r"cubesandbox_[a-z_]+", expressions))))
                self.assertNotIn("clamp_min", expressions)
                self.assertNotIn("or vector(0)", expressions)
                self.assertNotIn("or on() vector(0)", expressions)
                self.assertIn("unless on (cluster,node,sandbox_id,container_id)", expressions)
                self.assertNotIn("sum(cubesandbox_guest_workload_metrics_epoch{", expressions)
                rows = {p["title"]: p for p in doc["panels"] if p["type"] == "row"}
                for title in ("Inventory and sample coverage", "Host Sandbox · CPU", "Host Sandbox · Memory"):
                    self.assertFalse(rows[title]["collapsed"], title)
                for title in ("Guest Workload · CPU", "Guest Workload · Memory", "Guest lifecycle · current epoch"):
                    self.assertTrue(rows[title]["collapsed"], title)
                    self.assertTrue(rows[title]["panels"], title)
                for panel in all_panels:
                    for target in panel.get("targets", []):
                        self.assertIn('job="cubesandbox-resource"', target["expr"])
                        if panel["type"] == "table":
                            self.assertNotIn("or on()", target["expr"])
                        elif panel["type"] == "timeseries" and target["legendFormat"] != "Inventory":
                            self.assertIn("or on() (", target["expr"])
                            self.assertIn("0 * sum(max by (cluster,node) (cubesandbox_node_sandbox_count{", target["expr"])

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
                    self.assertIn("${" + parent + ":regex}", item["definition"])
            self.assertIn("guest_workload_memory_current_bytes", variables[1]["definition"])
            expressions = "\n".join(t["expr"] for p in iter_panels(doc["panels"]) for t in p.get("targets", []))
            if level == "cluster":
                self.assertNotIn("${node:", expressions)
                self.assertNotIn("${sandbox_id:", expressions)
            if level == "node":
                self.assertNotIn("${sandbox_id:", expressions)

    def test_unique_ids_layout_and_mirrors(self):
        uids = set()
        for level in LEVELS:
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
            self.assertFalse(any("stderr share" in p["title"] or "Top sandboxes" in p["title"] for p in doc["panels"]))
            self.assertTrue(any(p["type"] == "logs" for p in doc["panels"]))
            rows = [p for p in doc["panels"] if p["title"] == "Component logs"]
            self.assertEqual(len(rows), 1)
            self.assertTrue(rows[0]["collapsed"])
            self.assertFalse(any(p["title"] == "Component log query" for p in doc["panels"]))
            self.assertTrue(any(p["title"] == "Component log query" and p["type"] == "logs" for p in rows[0]["panels"]))
            for item in doc["templating"]["list"]:
                if item["name"] in ("cluster", "node"):
                    self.assertNotIn("cubesandbox-sandbox", json.dumps(item["query"]), "control-plane nodes must be selectable")
        variables = {v["name"]: v for v in doc["templating"]["list"]}
        self.assertIn("${cluster:lucene}", variables["node"]["query"])
        self.assertIn("${cluster:lucene}", variables["sandbox_id"]["query"])
        self.assertIn("${node:lucene}", variables["sandbox_id"]["query"])

    def test_components_dashboard(self):
        doc = json.loads((SOURCE / "cubesandbox-components.json").read_text())
        self.assertEqual(doc, components_dashboard())
        self.assertEqual((SOURCE / "cubesandbox-components.json").read_bytes(), (CHART / "cubesandbox-components.json").read_bytes())
        self.assertEqual([v["name"] for v in doc["templating"]["list"]], ["datasource", "cluster", "node", "component"])
        self.assertIn("${node:queryparam}&${component:queryparam}", doc["links"][0]["url"])
        for panel in doc["panels"]:
            for target in panel.get("targets", []):
                self.assertIn('job="cubesandbox-components"', target["expr"])
                self.assertIn('component=~"${component:regex}"', target["expr"])

    def test_deployment_assets_are_wired(self):
        for filename in ("CubeObservability/Dockerfile", "deploy/one-click/build-release-bundle.sh",
                         "deploy/one-click/observability/grafana/install.sh", "deploy/kubernetes/chart/templates/observability.yaml"):
            content = (ROOT / filename).read_text()
            for level in list(LEVELS) + ["components"]:
                self.assertIn("cubesandbox-" + level, content, filename)
        self.assertFalse((SOURCE / "cubesandbox-host-sandbox.json").exists())


if __name__ == "__main__":
    unittest.main()
