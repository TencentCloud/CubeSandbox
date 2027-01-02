# SPDX-License-Identifier: Apache-2.0
"""Exercise the real Strands tool and mock only the CubeSandbox boundary."""

import os
import unittest
from unittest.mock import MagicMock, call, patch

from cubesandbox import ApiError, CommandResult, SandboxNotFoundError

import demo


class TestStrandsIntegration(unittest.TestCase):
    def setUp(self):
        self.enterContext(
            patch.dict(
                os.environ,
                CUBE_API_URL="http://127.0.0.1:1",
                CUBE_TEMPLATE_ID="offline",
                AWS_EC2_METADATA_DISABLED="true",
            )
        )
        self.create = self.enterContext(
            patch.object(demo.Sandbox, "create", autospec=True)
        )

    def test_registered_tool_reports_all_three_outcomes(self):
        # Use distinct instances so reuse across calls cannot go unnoticed.
        sandboxes = [MagicMock() for _ in demo.CASES]
        self.create.side_effect = sandboxes
        for sb, code in zip(sandboxes, [1, 0, 124]):
            sb.commands.run.return_value = CommandResult("test log", "", code)
        with patch("builtins.print") as show:
            demo.run_demo()
        self.assertEqual(
            [args[0][0] for args in show.call_args_list[::2]],
            ["failed (exit 1)", "passed (exit 0)", "timed_out (exit 124)"],
        )
        self.assertEqual(
            self.create.call_args_list,
            [call(timeout=120, allow_internet_access=False) for _ in demo.CASES],
        )
        for sb, (_, source) in zip(sandboxes, demo.CASES):
            sb.files.write_files.assert_called_once_with(
                [
                    ("/tmp/solution.py", source),
                    ("/tmp/test_solution.py", demo.TESTS),
                ]
            )
            sb.commands.run.assert_called_once_with(
                demo.TEST_COMMAND, cwd="/tmp", timeout=15
            )
            sb.kill.assert_called_once_with()
            sb.close.assert_called_once_with()

    def test_missing_configuration_does_not_connect(self):
        for key in ("CUBE_API_URL", "CUBE_TEMPLATE_ID"):
            with (
                self.subTest(key=key),
                patch.dict(os.environ, {key: ""}),
                self.assertRaisesRegex(ValueError, key),
            ):
                demo.run_python_tests("pass", "pass")
        self.create.assert_not_called()

    def test_failed_upload_skips_execution_and_cleans_up(self):
        sb = self.create.return_value
        sb.files.write_files.side_effect = OSError("upload failed")
        with self.assertRaisesRegex(OSError, "upload failed"):
            demo.run_python_tests("pass", "pass")
        sb.commands.run.assert_not_called()
        sb.kill.assert_called_once_with()
        sb.close.assert_called_once_with()

    def test_transport_error_is_not_a_failing_unit_test(self):
        sb = self.create.return_value
        sb.commands.run.side_effect = TimeoutError("proxy timeout")
        sb.kill.side_effect = SandboxNotFoundError("already gone")
        with self.assertRaisesRegex(TimeoutError, "proxy timeout"):
            demo.run_python_tests("pass", "pass")
        sb.close.assert_called_once_with()

    def test_cleanup_error_is_visible(self):
        sb = self.create.return_value
        sb.commands.run.return_value = CommandResult("OK", "", 0)
        sb.kill.side_effect = ApiError("delete failed")
        with self.assertRaisesRegex(ApiError, "delete failed"):
            demo.run_python_tests("pass", "pass")
        sb.close.assert_called_once_with()

    def test_empty_suite_and_broken_runner_do_not_pass(self):
        for code, expected in [(0, "no_tests"), (5, "no_tests"), (127, "runner_error")]:
            with self.subTest(code=code):
                self.create.return_value.commands.run.return_value = CommandResult(
                    "Ran 0 tests in 0.00s", "", code
                )
                self.assertEqual(
                    demo.run_python_tests("pass", "pass")["verdict"], expected
                )


if __name__ == "__main__":
    unittest.main()
