#!/usr/bin/env python3
# Copyright (c) 2027 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0
"""Offline unit tests for Cubestor performance-quiescence gating."""

import importlib.util
import io
import unittest
from decimal import Decimal
from pathlib import Path
from unittest.mock import patch

MODULE_PATH = Path(__file__).with_name("cubebench_quiesce.py")
SPEC = importlib.util.spec_from_file_location("cubebench_quiesce", MODULE_PATH)
quiesce = importlib.util.module_from_spec(SPEC)
assert SPEC.loader is not None
SPEC.loader.exec_module(quiesce)


class FakeResponse:
    def __init__(self, payload: bytes | str):
        self._payload = payload.encode() if isinstance(payload, str) else payload

    def __enter__(self):
        return self

    def __exit__(self, *args):
        return False

    def read(self, size: int = -1) -> bytes:
        if size < 0:
            return self._payload
        return self._payload[:size]


class QuiesceTests(unittest.TestCase):
    def test_metric_values_parses_labels_timestamps_and_trailing_spaces(self):
        body = (
            "# HELP cubestor_backend_read_bytes_total bytes\n"
            'cubestor_backend_read_bytes_total{worker="0",note="a} b"} 100 1700000000  \n'
            'cubestor_backend_read_bytes_total{worker="1"} 25.5\n'
            "cubestor_backend_written_bytes_total 300 1700000000.5\n"
            "cubestor_backend_read_bytes_total_extra 9999\n"
        )
        with patch.object(
            quiesce.urllib.request, "urlopen", return_value=FakeResponse(body)
        ):
            values = quiesce.metric_values(
                "http://10.0.0.2:19092/metrics", quiesce.DEFAULT_METRICS
            )
        self.assertEqual(values, (Decimal("125.5"), Decimal(300)))

    def test_metric_values_rejects_bad_url_missing_nan_and_oversized(self):
        with self.assertRaises(ValueError):
            quiesce.metric_values("file:///etc/passwd", quiesce.DEFAULT_METRICS)
        with self.assertRaises(ValueError):
            quiesce.metric_values("http://:19092/metrics", quiesce.DEFAULT_METRICS)

        with (
            patch.object(
                quiesce.urllib.request,
                "urlopen",
                return_value=FakeResponse("cubestor_backend_read_bytes_total 10\n"),
            ),
            self.assertRaisesRegex(RuntimeError, "cubestor_backend_written_bytes_total"),
        ):
            quiesce.metric_values("http://node/metrics", quiesce.DEFAULT_METRICS)

        with (
            patch.object(
                quiesce.urllib.request,
                "urlopen",
                return_value=FakeResponse(
                    "cubestor_backend_read_bytes_total NaN\n"
                    "cubestor_backend_written_bytes_total 0\n"
                ),
            ),
            self.assertRaisesRegex(ValueError, "non-finite"),
        ):
            quiesce.metric_values("http://node/metrics", quiesce.DEFAULT_METRICS)

        oversized = b"a" * (quiesce.MAX_METRICS_BYTES + 1)
        with (
            patch.object(
                quiesce.urllib.request,
                "urlopen",
                return_value=FakeResponse(oversized),
            ),
            self.assertRaisesRegex(RuntimeError, "exceeds 8 MiB"),
        ):
            quiesce.metric_values(
                "https://user:secret@node/metrics?token=topsecret",
                quiesce.DEFAULT_METRICS,
            )

    def test_metric_values_redacts_credentials_on_scrape_error(self):
        url = "https://user:secret@node.example:19092/metrics?token=topsecret#frag"
        with (
            patch.object(
                quiesce.urllib.request,
                "urlopen",
                side_effect=OSError("https://user:secret@node.example?token=topsecret"),
            ),
            self.assertRaises(RuntimeError) as ctx,
        ):
            quiesce.metric_values(url, quiesce.DEFAULT_METRICS)
        message = str(ctx.exception)
        self.assertIn("https://node.example:19092/metrics", message)
        for secret in ("user", "secret", "token", "topsecret", "frag"):
            self.assertNotIn(secret, message)

    def test_counter_change_and_reset_restart_quiet_window(self):
        clock = [0.0]
        # Increase (1 -> 2), then counter reset (2 -> 0), then stable for 2s.
        samples = iter([(1, 1), (2, 1), (0, 1), (0, 1), (0, 1)])

        def sleep(seconds):
            self.assertGreaterEqual(seconds, 0.0)
            clock[0] += seconds

        with (
            patch.object(quiesce, "metric_values", side_effect=lambda *_: next(samples)),
            patch.object(quiesce.time, "monotonic", side_effect=lambda: clock[0]),
            patch.object(quiesce.time, "sleep", side_effect=sleep),
        ):
            quiesce.wait_quiet("http://node/metrics", 2.0, 10.0, 1.0)
        self.assertEqual(clock[0], 4.0)

    def test_slow_scrape_does_not_satisfy_quiet_window_early(self):
        clock = [0.0]
        calls = [0]

        def fake_metrics(*_):
            calls[0] += 1
            if calls[0] == 2:
                # Slow scrape: started at t=1.0, finished at t=4.0.
                # Quiet interval must be checked against scrape start (1.0 < 2.0).
                clock[0] += 3.0
            return (Decimal(10), Decimal(20))

        def sleep(seconds):
            self.assertGreaterEqual(seconds, 0.0)
            clock[0] += seconds

        with (
            patch.object(quiesce, "metric_values", side_effect=fake_metrics),
            patch.object(quiesce.time, "monotonic", side_effect=lambda: clock[0]),
            patch.object(quiesce.time, "sleep", side_effect=sleep),
        ):
            quiesce.wait_quiet("http://node/metrics", 2.0, 10.0, 1.0)
        self.assertEqual(calls[0], 3)

    def test_wait_quiet_times_out_when_counters_keep_moving(self):
        clock = [0.0]
        counter = [0]

        def next_sample(*_):
            counter[0] += 1
            return (Decimal(counter[0]), Decimal(0))

        def sleep(seconds):
            self.assertGreaterEqual(seconds, 0.0)
            clock[0] += seconds

        with (
            patch.object(quiesce, "metric_values", side_effect=next_sample),
            patch.object(quiesce.time, "monotonic", side_effect=lambda: clock[0]),
            patch.object(quiesce.time, "sleep", side_effect=sleep),
            self.assertRaises(TimeoutError),
        ):
            quiesce.wait_quiet("http://node/metrics", 2.0, 3.0, 1.0)

    def test_without_metrics_uses_fixed_wait(self):
        with patch.object(quiesce.time, "sleep") as sleep:
            quiesce.wait_quiet(None, 5.0, 60.0, 1.0)
        sleep.assert_called_once_with(5.0)

    def test_main_validates_cli_args_and_reports_failures(self):
        for bad_argv in (
            ["--quiet-seconds", "0"],
            ["--quiet-seconds", "nan"],
            ["--timeout", "2", "--quiet-seconds", "5"],
            ["--poll-interval", "-1"],
            ["--metric", ""],
            ["--metric", "bad name"],
        ):
            with (
                patch("sys.stderr", io.StringIO()),
                self.assertRaises(SystemExit) as ctx,
            ):
                quiesce.main(bad_argv)
            self.assertEqual(ctx.exception.code, 2)

        stderr = io.StringIO()
        with (
            patch.object(quiesce, "wait_quiet", side_effect=TimeoutError("still busy")),
            patch("sys.stderr", stderr),
        ):
            rc = quiesce.main(["--metrics-url", "http://node/metrics"])
        self.assertEqual(rc, 1)
        self.assertIn("still busy", stderr.getvalue())


if __name__ == "__main__":
    unittest.main()
