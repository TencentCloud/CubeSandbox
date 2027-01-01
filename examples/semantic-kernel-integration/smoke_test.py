"""Offline smoke test: no Cube cluster and no LLM key required.

Uses a fake sandbox object with the same ``files.write`` / ``commands.run``
shape as the ``cubesandbox`` SDK to verify plugin wiring, output
formatting, and Semantic Kernel plugin registration. This does NOT verify
a live CubeSandbox deployment; run ``semantic_kernel_agent_demo.py``
against a real cluster for that.
"""

from __future__ import annotations

from types import SimpleNamespace


class FakeFiles:
    def __init__(self) -> None:
        self.written: dict[str, str] = {}

    def write(self, path: str, content: str) -> None:
        self.written[path] = content


class FakeCommands:
    def run(self, command: str, timeout: int = 120, cwd: str = "/workspace"):
        assert command.startswith("python3 /workspace/_agent_")
        assert cwd == "/workspace"
        return SimpleNamespace(stdout="2770.0\n", stderr="", exit_code=0)


class FakeSandbox:
    def __init__(self) -> None:
        self.files = FakeFiles()
        self.commands = FakeCommands()


def main() -> None:
    from cube_code_plugin import CubeSandboxPlugin

    sandbox = FakeSandbox()
    plugin = CubeSandboxPlugin(sandbox)
    out = plugin.run_python("print(10 * 99.0 + 5 * 356.0)")
    assert out == "2770.0\n", repr(out)
    assert sandbox.files.written["/workspace/_agent_0.py"].startswith("print(")

    # Second call uses a fresh script path (no overwrite between calls).
    plugin.run_python("print(1)")
    assert "/workspace/_agent_1.py" in sandbox.files.written

    # Semantic Kernel registration + function metadata (no network call).
    from openai import AsyncOpenAI
    from semantic_kernel import Kernel
    from semantic_kernel.connectors.ai import FunctionChoiceBehavior
    from semantic_kernel.connectors.ai.open_ai import (
        OpenAIChatCompletion,
        OpenAIChatPromptExecutionSettings,
    )
    from semantic_kernel.contents import ChatHistory

    kernel = Kernel()
    kernel.add_plugin(CubeSandboxPlugin(FakeSandbox()), plugin_name="CubeSandbox")
    function = kernel.get_function("CubeSandbox", "run_python")
    assert function.name == "run_python"
    assert [p.name for p in function.parameters] == ["code"]
    assert function.parameters[0].is_required

    # Chat service + settings construction (no network call is made here).
    kernel.add_service(
        OpenAIChatCompletion(ai_model_id="deepseek-v3", async_client=AsyncOpenAI(api_key="sk-test"))
    )
    settings = OpenAIChatPromptExecutionSettings(
        temperature=0,
        function_choice_behavior=FunctionChoiceBehavior.Auto(),
    )
    assert settings.function_choice_behavior is not None
    history = ChatHistory()
    history.add_system_message("test")
    history.add_user_message("compute")
    assert len(history.messages) == 2

    # Verified reference arithmetic for the demo question.
    assert 10 * 99.0 + 5 * 356.0 == 2770.0
    assert 12 * 99.0 + 7 * 311.5 == 3368.5
    assert 9 * 99.0 + 8 * 372.75 == 3873.0
    print("SEMANTIC_KERNEL_CUBE_SMOKE_OK")


if __name__ == "__main__":
    main()
