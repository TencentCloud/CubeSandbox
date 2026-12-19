import training_test_paths  # noqa: F401
import json
import os
from contextlib import ExitStack, contextmanager
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from threading import Thread
from types import SimpleNamespace
import unittest
from unittest.mock import patch

import train


@contextmanager
def control_plane(api_status=200, master_code=200):
    requests = []

    class Handler(BaseHTTPRequestHandler):
        def do_GET(self):
            requests.append(self.path)
            if self.path == "/notify/health":
                status, body = 200, {"ret": {"ret_code": master_code}}
            elif self.path == "/health":
                status, body = api_status, {"status": "ok"}
            else:
                status, body = 404, {}
            payload = json.dumps(body).encode()
            self.send_response(status)
            self.send_header("Content-Length", str(len(payload)))
            self.end_headers()
            self.wfile.write(payload)

        def log_message(self, *args):
            pass

    server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
    thread = Thread(target=server.serve_forever, daemon=True)
    thread.start()
    try:
        yield server.server_address[1], requests
    finally:
        server.shutdown()
        server.server_close()
        thread.join()


class DeploymentHealthTests(unittest.TestCase):
    def check(self, port, role, states, env_key="E2B_API_URL"):
        args = SimpleNamespace(master_ip="127.0.0.1", master_port=port, deployment_role=role)
        result = SimpleNamespace(returncode=0, stdout="\n".join(states) + "\n")
        with patch.dict(os.environ, {env_key: f"http://127.0.0.1:{port}"}, clear=True), \
             patch.object(train.subprocess, "run", return_value=result) as command:
            health = train.deployment_health(args)
        return health, command.call_args

    def test_compute_checks_only_local_cubelet_and_both_remote_apis(self):
        with control_plane() as (port, requests):
            health, command = self.check(port, "compute", ["active"])
        self.assertTrue(health["healthy"], health)
        self.assertEqual(command.args[0], ["systemctl", "is-active", "cube-sandbox-cubelet"])
        self.assertEqual(requests, ["/notify/health", "/health"])
        self.assertEqual(health["service_names"], ["cube-sandbox-cubelet"])

    def test_control_still_requires_all_four_local_services(self):
        with control_plane() as (port, _):
            health, command = self.check(port, "control", ["active"] * 4)
        self.assertTrue(health["healthy"], health)
        self.assertEqual(command.args[0], ["systemctl", "is-active", *train.SERVICES])
        with control_plane() as (port, _):
            health, _ = self.check(port, "control", ["active", "inactive", "active", "active"])
        self.assertFalse(health["healthy"])

    def test_remote_api_failure_rejects_compute_despite_active_cubelet(self):
        with control_plane(api_status=503) as (port, _):
            health, _ = self.check(port, "compute", ["active"])
        self.assertFalse(health["healthy"])
        self.assertTrue(health["control_plane"]["master"]["healthy"])
        self.assertFalse(health["control_plane"]["cube_api"]["healthy"])

    def test_master_error_envelope_rejects_compute(self):
        with control_plane(master_code=500) as (port, _):
            health, _ = self.check(port, "compute", ["active"])
        self.assertFalse(health["healthy"])
        self.assertFalse(health["control_plane"]["master"]["healthy"])

    def test_cube_api_url_fallback(self):
        with control_plane() as (port, _):
            health, _ = self.check(port, "compute", ["active"], "CUBE_API_URL")
        self.assertTrue(health["healthy"], health)

    def test_missing_api_endpoint_is_not_silently_healthy(self):
        with control_plane() as (port, _):
            args = SimpleNamespace(master_ip="127.0.0.1", master_port=port, deployment_role="compute")
            with ExitStack() as contexts:
                contexts.enter_context(patch.dict(os.environ, {}, clear=True))
                contexts.enter_context(patch.object(
                    train.subprocess,
                    "run",
                    return_value=SimpleNamespace(returncode=0, stdout="active\n"),
                ))
                health = train.deployment_health(args)
        self.assertFalse(health["healthy"])
        self.assertFalse(health["control_plane"]["cube_api"]["healthy"])


if __name__ == "__main__":
    unittest.main()
