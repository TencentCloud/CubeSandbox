"""Runnable Semantic Kernel + CubeSandbox demo (needs Cube + LLM key).

Creates one CubeSandbox MicroVM for the whole chat run, registers it as
a Semantic Kernel plugin, and lets the model call ``run_python`` with
auto function calling. The sandbox is killed on exit.
"""

from __future__ import annotations

import asyncio
import os
import sys

from cubesandbox import Sandbox
from dotenv import load_dotenv
from openai import AsyncOpenAI
from semantic_kernel import Kernel
from semantic_kernel.connectors.ai import FunctionChoiceBehavior
from semantic_kernel.connectors.ai.open_ai import (
    OpenAIChatCompletion,
    OpenAIChatPromptExecutionSettings,
)
from semantic_kernel.contents import ChatHistory

from cube_code_plugin import CubeSandboxPlugin

DEFAULT_QUESTION = (
    "Use run_python to compute monthly total revenue (units * price) "
    "for: 2026-01,A,10,99.0 / 2026-01,B,5,356.0 / 2026-02,A,12,99.0 / "
    "2026-02,B,7,311.5 / 2026-03,A,9,99.0 / 2026-03,B,8,372.75. "
    "Report month -> revenue."
)


async def main() -> None:
    load_dotenv()
    question = sys.argv[1] if len(sys.argv) > 1 else DEFAULT_QUESTION

    kernel = Kernel()
    # Any OpenAI-compatible endpoint works: pass a preconfigured
    # AsyncOpenAI client so base_url points at your provider.
    kernel.add_service(
        OpenAIChatCompletion(
            ai_model_id=os.getenv("CHAT_MODEL") or "deepseek-v3",
            async_client=AsyncOpenAI(
                api_key=os.environ["OPENAI_API_KEY"],
                base_url=os.getenv("OPENAI_BASE_URL")
                or "https://tokenhub.tencentmaas.com/v1",
            ),
        )
    )

    with Sandbox.create(
        template=os.environ["CUBE_TEMPLATE_ID"], timeout=600
    ) as sandbox:
        kernel.add_plugin(
            CubeSandboxPlugin(sandbox), plugin_name="CubeSandbox"
        )
        history = ChatHistory()
        history.add_system_message(
            "You are a data analyst. Execute Python only through the "
            "run_python function (CubeSandbox MicroVM, /workspace). "
            "Report only numbers actually printed by the executed code."
        )
        history.add_user_message(question)
        settings = OpenAIChatPromptExecutionSettings(
            temperature=0,
            function_choice_behavior=FunctionChoiceBehavior.Auto(),
        )
        service = kernel.get_service(type=OpenAIChatCompletion)
        result = await service.get_chat_message_contents(
            chat_history=history, settings=settings, kernel=kernel
        )
        for message in result:
            if message.content:
                print(message.content)


if __name__ == "__main__":
    asyncio.run(main())
