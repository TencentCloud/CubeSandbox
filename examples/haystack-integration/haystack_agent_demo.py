"""Runnable Haystack + CubeSandbox demo.

A Haystack ``Agent`` (OpenAI-compatible chat generator) gets one tool,
``run_python``, backed by a CubeSandbox MicroVM. One sandbox is created for
the whole agent run and killed when the ``with`` block exits.

Usage:
    cp .env.example .env   # fill in Cube + LLM settings
    pip install -r requirements.txt
    python haystack_agent_demo.py
    python haystack_agent_demo.py "Compute the first 20 Fibonacci numbers."
"""

from __future__ import annotations

import os
import sys

from dotenv import load_dotenv

load_dotenv()


def main() -> None:
    from cubesandbox import Sandbox
    from haystack.components.agents import Agent
    from haystack.components.generators.chat import OpenAIChatGenerator
    from haystack.dataclasses import ChatMessage
    from haystack.utils import Secret

    from cube_code_tool import make_cube_python_tool

    template = os.environ.get("CUBE_TEMPLATE_ID")
    if not template:
        raise SystemExit("Missing CUBE_TEMPLATE_ID (see .env.example)")
    llm_key = os.getenv("OPENAI_API_KEY") or os.getenv("TOKENHUB_API_KEY")
    if not llm_key:
        raise SystemExit(
            "Missing LLM API key (set OPENAI_API_KEY or TOKENHUB_API_KEY)"
        )

    generator = OpenAIChatGenerator(
        api_key=Secret.from_token(llm_key),
        model=os.getenv("CHAT_MODEL") or "deepseek-v3",
        api_base_url=os.getenv("OPENAI_BASE_URL")
        or "https://tokenhub.tencentmaas.com/v1",
        timeout=60,
        max_retries=2,
        generation_kwargs={"temperature": 0},
    )

    question = (
        sys.argv[1]
        if len(sys.argv) > 1
        else (
            "Use the run_python tool to compute the total revenue per month "
            "for this data: month,product,units,price / "
            "2026-01,A,10,99.0 / 2026-01,B,5,356.0 / 2026-02,A,12,99.0 / "
            "2026-02,B,7,311.5 / 2026-03,A,9,99.0 / 2026-03,B,8,372.75. "
            "Revenue is units * price. Report month -> revenue numbers "
            "printed by the executed code; do not estimate."
        )
    )

    # One MicroVM for the whole agent run; the context manager kills it.
    with Sandbox.create(template=template, timeout=600) as sandbox:
        agent = Agent(
            chat_generator=generator,
            tools=[make_cube_python_tool(sandbox)],
            system_prompt=(
                "You are a data analyst. Execute Python only through the "
                "run_python tool, which runs inside an isolated CubeSandbox "
                "MicroVM (working directory /workspace). Report only numbers "
                "actually printed by the executed code."
            ),
            max_agent_steps=10,
        )
        result = agent.run(messages=[ChatMessage.from_user(question)])

    messages = result.get("messages") or []
    for msg in reversed(messages):
        if msg.text:
            print(msg.text)
            break
    else:
        print("(no final answer in messages)")


if __name__ == "__main__":
    main()
