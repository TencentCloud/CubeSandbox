"""CubeSandbox-backed Python execution tool for Haystack agents.

The Haystack agent runs on the host; every ``run_python`` tool call executes
inside a CubeSandbox MicroVM through the official ``cubesandbox`` SDK
(E2B-compatible API shape: ``Sandbox.create`` / ``files.write`` /
``commands.run`` / ``kill``).
"""

from __future__ import annotations

import itertools
from typing import TYPE_CHECKING

if TYPE_CHECKING:  # pragma: no cover - typing only
    from cubesandbox import Sandbox
    from haystack.tools import Tool


def make_run_python(sandbox: "Sandbox"):
    """Return a ``run_python`` callable bound to an already-created sandbox."""
    counter = itertools.count()

    def run_python(code: str) -> str:
        """Execute Python inside the CubeSandbox MicroVM and return its output.

        Each call writes the snippet to a unique ``/workspace/_agent_<n>.py``
        and runs it, so concurrent tool calls do not overwrite each other.
        Stdout is returned as-is; stderr is delimited below it when present,
        and a non-zero exit code is appended explicitly.
        """
        script = f"/workspace/_agent_{next(counter)}.py"
        sandbox.files.write(script, code)
        result = sandbox.commands.run(
            f"python3 {script}", timeout=120, cwd="/workspace"
        )
        out = result.stdout or ""
        if result.stderr:
            out += "\n--- stderr ---\n" + result.stderr
        if result.exit_code != 0:
            out += f"\n[non-zero exit code: {result.exit_code}]"
        return out

    return run_python


def make_cube_python_tool(sandbox: "Sandbox") -> "Tool":
    """Wrap :func:`make_run_python` as a Haystack ``Tool``."""
    from haystack.tools import Tool

    return Tool(
        name="run_python",
        description=(
            "Execute Python code inside an isolated CubeSandbox MicroVM and "
            "return stdout (with stderr delimited when present). Use this for "
            "any computation, data analysis, or file processing instead of "
            "guessing numeric results. Save artifacts under /workspace."
        ),
        parameters={
            "type": "object",
            "properties": {
                "code": {
                    "type": "string",
                    "description": "Self-contained Python code to execute. "
                    "Print every result you need to see.",
                }
            },
            "required": ["code"],
        },
        function=make_run_python(sandbox),
    )
