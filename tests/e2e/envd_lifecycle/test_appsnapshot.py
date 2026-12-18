# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0
"""Opt-in AppSnapshot integration tests on an isolated, single-node cluster.

Run on the Cubelet host with access to cubemastercli and cubecli. Set:
  CUBE_ENVD_E2E=1
  CUBE_ENVD_BASE_IMAGE=<image without envd>
  CUBE_ENVD_IDLE_IMAGE=<same image with envd in PATH, CMD sleep infinity>
  CUBE_ENVD_BINARY=<path to the matching envd binary>
  CUBE_ENVD_CATALOG_ROOT=<Cubelet cubestor share/snapshots directory>
Optional: CUBE_ENVD_MASTER (default 127.0.0.1).
For the direct /init failure case, build reject-envd/main.go with CGO_ENABLED=0
for the guest architecture and set CUBE_ENVD_REJECT_BINARY to its absolute path.
The cluster needs CA baking and cubestor enabled. Use a disposable cluster:
these tests build uniquely named templates and delete their own templates.
"""
import hashlib
import json
import os
from pathlib import Path
import subprocess
import unittest
import uuid


@unittest.skipUnless(os.environ.get("CUBE_ENVD_E2E") == "1", "requires isolated CubeSandbox cluster")
class AppSnapshotEnvdTest(unittest.TestCase):
    def setUp(self):
        self.base = os.environ["CUBE_ENVD_BASE_IMAGE"]
        self.idle = os.environ["CUBE_ENVD_IDLE_IMAGE"]
        self.binary = os.environ["CUBE_ENVD_BINARY"]
        self.catalog_root = Path(os.environ["CUBE_ENVD_CATALOG_ROOT"])
        self.cli = ["cubemastercli", "-a", os.environ.get("CUBE_ENVD_MASTER", "127.0.0.1"), "--timeout", "15m"]
        self.assertTrue(self.catalog_root.is_dir())

    def cli_json(self, *args, success=True):
        p = subprocess.run(self.cli + list(args) + ["--json"], text=True, capture_output=True, timeout=960)
        if success:
            self.assertEqual(p.returncode, 0, p.stderr)
        return json.loads(p.stdout), p.returncode

    def build(self, image, *flags):
        created, _ = self.cli_json("template", "create-from-image", "--image", image,
                                  "--alias", "envd-capture-e2e-" + uuid.uuid4().hex,
                                  "--writable-layer-size", "12Gi", "--backend", "cubestor", "--cpu", "2000", "--memory", "2048", *flags)
        self.assertEqual(created["ret"]["ret_code"], 200)
        job = created["job"]
        tid = job["template_id"]
        self.addCleanup(self.delete_template, tid)
        result, code = self.cli_json("template", "watch", "--job-id", job["job_id"], success=False)
        return tid, result["job"], code

    def delete_template(self, tid):
        p = subprocess.run(self.cli + ["template", "delete", "--template-id", tid, "--force"],
                           text=True, capture_output=True, timeout=960)
        self.assertEqual(p.returncode, 0, "template cleanup failed: " + p.stderr)

    def assert_temporary_sandbox_removed(self, tid):
        p = subprocess.run(["sudo", "-n", "cubecli", "containerd-ctr", "containers", "list", "-q"],
                           text=True, capture_output=True, check=True, timeout=30)
        self.assertFalse(any(line.startswith(tid) for line in p.stdout.splitlines()),
                         "AppSnapshot leaked its temporary sandbox")

    def test_init_before_capture_persists_catalog(self):
        tid, job, code = self.build(self.base, "--enable-inject-envd", "--envd-path", self.binary)
        self.assertEqual(code, 0)
        self.assertEqual(job["status"], "READY")
        info, _ = self.cli_json("template", "info", "--template-id", tid, "--include-request")
        defaults = []
        def walk(value):
            if isinstance(value, dict):
                raw = value.get("annotations", {}).get("cube.master.runtime.ca_env")
                if raw:
                    defaults.append(json.loads(raw))
                for child in value.values():
                    walk(child)
            elif isinstance(value, list):
                for child in value:
                    walk(child)
        walk(info)
        self.assertTrue(defaults, "template did not carry trusted CA defaults")
        # Go encoding/json uses sorted keys and compact separators for this
        # string map; these test paths contain only ASCII, with no HTML chars.
        expected = hashlib.sha256(json.dumps(defaults[-1], sort_keys=True, separators=(",", ":")).encode()).hexdigest()
        catalogs = list(self.catalog_root.glob(tid + "*/metadata/catalog.json"))
        self.assertTrue(catalogs, "AppSnapshot did not persist its catalog")
        for path in catalogs:
            self.assertEqual(json.loads(path.read_text()).get("envd_init_hash"), expected)
        self.assert_temporary_sandbox_removed(tid)

    @unittest.skipUnless(os.environ.get("CUBE_ENVD_REJECT_BINARY"), "requires rejecting envd fixture")
    def test_init_rejection_fails_and_cleans_temporary_sandbox(self):
        tid, job, code = self.build(self.base, "--enable-inject-envd", "--envd-path", os.environ["CUBE_ENVD_REJECT_BINARY"])
        self.assertNotEqual(code, 0)
        self.assertEqual(job["status"], "FAILED")
        self.assertIn("initialize template envd:", job["error_message"])
        self.assertIn("HTTP 400", job["error_message"])
        self.assertFalse(list(self.catalog_root.glob(tid + "*/metadata/catalog.json")))
        self.assert_temporary_sandbox_removed(tid)

    def test_missing_daemon_builds_without_initialization_digest(self):
        tid, job, code = self.build(self.idle)
        self.assertEqual(code, 0)
        self.assertEqual(job["status"], "READY")
        catalogs = list(self.catalog_root.glob(tid + "*/metadata/catalog.json"))
        self.assertTrue(catalogs, "AppSnapshot did not persist its catalog")
        for path in catalogs:
            self.assertFalse(json.loads(path.read_text()).get("envd_init_hash"),
                             "a stopped daemon cannot certify initialized memory")
        self.assert_temporary_sandbox_removed(tid)


if __name__ == "__main__":
    unittest.main(verbosity=2)
