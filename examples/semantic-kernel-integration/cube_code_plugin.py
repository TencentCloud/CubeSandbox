"""CubeSandbox-backed Python execution plugin for Semantic Kernel.

The Semantic Kernel app runs on the host; every ``run_python`` function
call executes inside a CubeSandbox MicroVM through the official
``cubesandbox`` SDK (E2B-compatible API shape: ``Sandbox.create`` /
``files.write`` / ``commands.run`` / ``kill``).
"""

from __future__ import annotations

import itertools
from typing import TYPE_CHECKING, Annotated

from semantic_kernel.functions import kernel_function

if TYPE_CHECKING:  # pragma: no cover - typing only
    from cubesandbox import Sandbox


class CubeSandboxPlugin:
    """Semantic Kernel plugin exposing sandboxed Python execution."""

    def __init__(self, sandbox: "Sandbox") -> None:
        self._sandbox = sandbox
        self._counter = itertools.count()

    @kernel_function(
        name="run_python",
        description=(
            "Execute Python code inside an isolated CubeSandbox MicroVM and "
            "return stdout (with stderr delimited when present). Use this "
            "for any computation, data analysis, or file processing "
            "instead of guessing numeric results. Save artifacts under "
            "/workspace."
        ),
    )
    def run_python(
        self,
        code: Annotated[
            str, "Self-contained Python code to execute. Print every result."
        ],
    ) -> str:
        """Execute Python inside the CubeSandbox MicroVM and return output.

        Each call writes the snippet to a unique ``/workspace/_agent_<n>.py``
        and runs it, so concurrent calls do not overwrite each other.
        """
        script = f"/workspace/_agent_{next(self._counter)}.py"
        self._sandbox.files.write(script, code)
        result = self._sandbox.commands.run(
            f"python3 {script}", timeout=120, cwd="/workspace"
        )
        out = result.stdout or ""
        if result.stderr:
            out += "\n--- stderr ---\n" + result.stderr
        if result.exit_code != 0:
            out += f"\n[non-zero exit code: {result.exit_code}]"
        return out
