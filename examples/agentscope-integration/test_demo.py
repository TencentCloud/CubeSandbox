"""Offline checks. No model or cluster credentials are needed."""

import asyncio
import io
import json
import os
import unittest
from unittest.mock import patch

import demo
from sales import summarize


class SalesTest(unittest.TestCase):
    def test_guest_calculation(self):
        with (demo.HERE / "sales.csv").open(encoding="utf-8", newline="") as rows:
            self.assertEqual(
                summarize(rows, "east"), {"region": "east", "units": 5, "revenue_cents": 2650}
            )

    def test_invalid_csv(self):
        with self.assertRaises(ValueError):
            summarize(io.StringIO("region,units,unit_cents\neast,bad,100\n"), "east")


@patch.dict(os.environ, CUBE_TEMPLATE_ID="test-template")
@patch.object(demo.Sandbox, "create")
class ToolTest(unittest.TestCase):
    def test_agent_forwards_guest_result(self, create):
        sandbox = create.return_value.__enter__.return_value
        # Deliberately different from the sample so a canned response cannot pass.
        expected = {"region": "west", "units": 7, "revenue_cents": 777}
        result = sandbox.commands.run.return_value
        result.exit_code, result.stdout = 0, json.dumps(expected)
        self.assertEqual(json.loads(asyncio.run(demo.report("west"))), expected)
        create.assert_called_once_with(timeout=120, allow_internet_access=False)
        for name in ("sales.csv", "sales.py"):
            sandbox.files.write.assert_any_call(f"/tmp/{name}", (demo.HERE / name).read_bytes())
        sandbox.commands.run.assert_called_once_with(
            "python3 /tmp/sales.py", envs={"REGION": "west"}, timeout=15
        )
        create.return_value.__exit__.assert_called_once()

    def test_no_template(self, create):
        os.environ.pop("CUBE_TEMPLATE_ID")
        with self.assertRaisesRegex(ValueError, "CUBE_TEMPLATE_ID"):
            asyncio.run(demo.report("east"))
        create.assert_not_called()

    def test_deepseek_requires_key(self, create):
        os.environ.pop("DEEPSEEK_API_KEY", None)
        with self.assertRaisesRegex(ValueError, "DEEPSEEK_API_KEY"):
            asyncio.run(demo.report("east", deepseek=True))
        create.assert_not_called()

    def test_model_returns_tool_result(self, create):
        sandbox = create.return_value.__enter__.return_value
        expected = {"region": "east", "units": 9, "revenue_cents": 4321}
        result = sandbox.commands.run.return_value
        result.exit_code, result.stdout = 0, json.dumps(expected)
        with patch.object(demo, "deepseek_flash", return_value=demo.FixedCallModel("east")):
            reply = asyncio.run(demo.report("east", deepseek=True))
        self.assertEqual(json.loads(reply), expected)
        create.return_value.__exit__.assert_called_once()

    def test_model_selects_wrong_region(self, create):
        sandbox = create.return_value.__enter__.return_value
        result = sandbox.commands.run.return_value
        result.exit_code = 0
        result.stdout = '{"region":"west","units":4,"revenue_cents":1400}'
        with patch.object(demo, "deepseek_flash", return_value=demo.FixedCallModel("west")):
            with self.assertRaisesRegex(RuntimeError, "different region"):
                asyncio.run(demo.report("east", deepseek=True))
        create.return_value.__exit__.assert_called_once()

    def test_model_must_use_the_tool(self, create):
        class NoToolModel(demo.FixedCallModel):
            async def _call_api(self, model_name, messages, **kwargs):
                return demo.ChatResponse(content=[demo.TextBlock(text="5 units")], is_last=True)

        with patch.object(demo, "deepseek_flash", return_value=NoToolModel("east")):
            with self.assertRaisesRegex(RuntimeError, "one successful"):
                asyncio.run(demo.report("east", deepseek=True))
        create.assert_not_called()

    def test_invalid_region(self, create):
        with self.assertRaises(ValueError):
            demo.run_in_cube("unknown")
        create.assert_not_called()

    def test_timeout_does_not_expose_details(self, create):
        sandbox = create.return_value.__enter__.return_value
        sandbox.commands.run.side_effect = TimeoutError("private connection details")
        chunk = asyncio.run(demo.summarize_sales("east"))
        self.assertEqual(chunk.state, demo.ToolResultState.ERROR)
        self.assertNotIn("private", chunk.content[0].text)
        create.return_value.__exit__.assert_called_once()

    def test_non_object_response(self, create):
        result = create.return_value.__enter__.return_value.commands.run.return_value
        result.exit_code = 0
        payloads = ("null", "[]", "42", '"east"')
        for payload in payloads:
            with self.subTest(payload=payload):
                result.stdout = payload
                with self.assertRaisesRegex(ValueError, "Unexpected sales fields"):
                    demo.run_in_cube("east")
        self.assertEqual(create.return_value.__exit__.call_count, len(payloads))

    def test_wrong_region_in_response(self, create):
        sandbox = create.return_value.__enter__.return_value
        result = sandbox.commands.run.return_value
        result.exit_code = 0
        result.stdout = '{"region":"west","units":4,"revenue_cents":1400}'
        with self.assertRaisesRegex(ValueError, "Unexpected sales summary"):
            demo.run_in_cube("east")
        create.return_value.__exit__.assert_called_once()

    def test_failed_guest_command(self, create):
        sandbox = create.return_value.__enter__.return_value
        sandbox.commands.run.return_value.exit_code = 1
        with self.assertRaisesRegex(RuntimeError, "exited with code 1"):
            demo.run_in_cube("east")
        create.return_value.__exit__.assert_called_once()


if __name__ == "__main__":
    unittest.main()
