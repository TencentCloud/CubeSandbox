#!/usr/bin/env python3
# SPDX-License-Identifier: Apache-2.0
import re
import shutil
import subprocess
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
SOURCE_ALERTS = ROOT / "CubeObservability/prometheus/alerts.yml"
CHART_ALERTS = ROOT / "deploy/kubernetes/chart/files/cube-observability/prometheus/alerts.yml"
DASHBOARD_GENERATOR = ROOT / "CubeObservability/grafana/generate_dashboards.py"

EXPECTED_ALERTS = {
    "CubeComponentDown",
    "CubeTelemetryMissing",
    "CubeNoHealthyComputeNodes",
    "CubeNetworkExporterDown",
    "CubeAPIServerErrorRateHigh",
    "CubeAPIHighLatencyP95",
    "CubeSchedulerFailureRateHigh",
    "CubeProxyFailureRateHigh",
    "CubeTemplateBuildFailureRateHigh",
    "CubeSNATPortUsageHigh",
    "CubeSNATAllocFailures",
    "CubeHostMemoryFailures",
    "CubeOtelCollectorExportFailed",
}


class AlertRuleTests(unittest.TestCase):
    def test_mirror_matches_source(self):
        self.assertTrue(SOURCE_ALERTS.is_file(), f"missing {SOURCE_ALERTS}")
        self.assertTrue(CHART_ALERTS.is_file(), f"missing {CHART_ALERTS}")
        self.assertEqual(SOURCE_ALERTS.read_bytes(), CHART_ALERTS.read_bytes())

    def test_rule_structure_and_metrics(self):
        text = SOURCE_ALERTS.read_text()
        alerts = re.findall(r"^\s*-\s+alert:\s+(\S+)\s*$", text, flags=re.MULTILINE)
        self.assertEqual(len(alerts), len(set(alerts)), "duplicate alert names")
        self.assertEqual(set(alerts), EXPECTED_ALERTS)

        severities = re.findall(r"^\s*severity:\s+(\S+)\s*$", text, flags=re.MULTILINE)
        self.assertEqual(len(severities), len(alerts))
        self.assertTrue(set(severities).issubset({"critical", "warning"}))

        fors = re.findall(r"^\s*for:\s+(\S+)\s*$", text, flags=re.MULTILINE)
        self.assertEqual(len(fors), len(alerts))
        for duration in fors:
            self.assertRegex(duration, r"^[0-9]+(s|m|h)$")

        summaries = re.findall(r"^\s*summary:\s+", text, flags=re.MULTILINE)
        descriptions = re.findall(r"^\s*description:\s+", text, flags=re.MULTILINE)
        self.assertEqual(len(summaries), len(alerts))
        self.assertEqual(len(descriptions), len(alerts))

        # Every referenced CubeSandbox metric name should already be scraped and
        # used by the dashboard generator (with _count paired with _bucket).
        generator_text = DASHBOARD_GENERATOR.read_text()
        metrics = set(re.findall(r"\b((?:cubesandbox|cube|scheduler|otelcol)_[a-z0-9_]+)\b", text))
        self.assertGreaterEqual(len(metrics), 10)
        for metric in metrics:
            paired = metric[:-6] + "_bucket" if metric.endswith("_count") else metric
            self.assertIn(paired, generator_text, f"metric {metric} not found in generate_dashboards.py")

    def test_promtool_check_rules(self):
        promtool = shutil.which("promtool")
        if not promtool:
            self.skipTest("promtool not installed in PATH")
        result = subprocess.run(
            [promtool, "check", "rules", str(SOURCE_ALERTS)],
            capture_output=True,
            text=True,
            check=False,
        )
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)

    def test_deployment_assets_are_wired(self):
        for relpath in (
            "deploy/one-click/build-release-bundle.sh",
            "deploy/one-click/observability/prometheus/install.sh",
            "deploy/kubernetes/chart/templates/observability.yaml",
        ):
            content = (ROOT / relpath).read_text()
            self.assertIn("alerts.yml", content, relpath)


if __name__ == "__main__":
    unittest.main()
