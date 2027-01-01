"""Offline smoke test: no Cube cluster and no LLM key required.

Uses a fake sandbox object with the same ``files.write`` / ``commands.run``
shape as the ``cubesandbox`` SDK to verify tool wiring, output formatting,
and Haystack ``Tool`` construction. This does NOT verify a live CubeSandbox
deployment; run ``haystack_agent_demo.py`` against a real cluster for that.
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
    from cube_code_tool import make_cube_python_tool, make_run_python

    sandbox = FakeSandbox()
    run_python = make_run_python(sandbox)
    out = run_python("print(10 * 99.0 + 5 * 356.0)")
    assert out == "2770.0\n", repr(out)
    assert sandbox.files.written["/workspace/_agent_0.py"].startswith("print(")

    # Second call uses a fresh script path (no overwrite between calls).
    run_python("print(1)")
    assert "/workspace/_agent_1.py" in sandbox.files.written

    tool = make_cube_python_tool(FakeSandbox())
    assert tool.name == "run_python"
    assert tool.parameters["required"] == ["code"]

    # Haystack Agent construction (no network call is made here).
    from haystack.components.agents import Agent
    from haystack.components.generators.chat import OpenAIChatGenerator
    from haystack.utils import Secret

    agent = Agent(
        chat_generator=OpenAIChatGenerator(
            api_key=Secret.from_token("offline-smoke-test"),
            model="deepseek-v3",
            api_base_url="https://tokenhub.tencentmaas.com/v1",
        ),
        tools=[tool],
        system_prompt="test",
        max_agent_steps=3,
    )
    assert agent is not None

    # RAG demo wiring: BM25 retrieval + prompt grounding (offline).
    from haystack.components.builders import ChatPromptBuilder
    from haystack.components.retrievers.in_memory import InMemoryBM25Retriever
    from haystack.dataclasses import ChatMessage

    from rag_code_demo import PROMPT_TEMPLATE, build_knowledge_base

    retriever = InMemoryBM25Retriever(document_store=build_knowledge_base(), top_k=3)
    docs = retriever.run(query="GPU tiered pricing SLA credit tenant usage")["documents"]
    assert {d.meta["source"] for d in docs} == {
        "gpu_pricing_policy_2026.md",
        "sla_credit_policy_2026.md",
        "tenant_acme_sep2026_usage.md",
    }
    builder = ChatPromptBuilder(
        template=[ChatMessage.from_user(PROMPT_TEMPLATE)],
        required_variables=["documents", "query"],
    )
    prompt = builder.run(documents=docs, query="final bill?")["prompt"][0].text
    assert "gpu_pricing_policy_2026.md" in prompt and "run_python" in prompt

    # Verified reference arithmetic for the RAG demo documents.
    subtotal = 500 * 2.40 + 1000 * 2.05 + 340 * 1.75
    net = subtotal * 0.92
    uptime = (43200 - 65) / 43200 * 100
    assert subtotal == 3845.0 and round(net, 2) == 3537.40
    assert round(uptime, 4) == 99.8495 and round(net * 0.90, 2) == 3183.66
    print("HAYSTACK_CUBE_SMOKE_OK")


if __name__ == "__main__":
    main()
