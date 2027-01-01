"""Runnable RAG + verifiable code-execution demo (Haystack + CubeSandbox).

Scenario: cloud GPU billing & SLA credit audit. Pure RAG answers often
mis-apply marginal tiered pricing or uptime thresholds, so this pipeline
retrieves the policy documents with BM25, grounds the prompt with
``ChatPromptBuilder``, and forces all arithmetic through the
CubeSandbox-backed ``run_python`` tool.

Expected verified figures for the bundled documents:
  tiered subtotal 3845.00 -> 8% annual discount -> 3537.40
  uptime (43200-65)/43200 = 99.8495% -> 10% SLA credit -> final 3183.66

Usage:
    cp .env.example .env   # fill in Cube + LLM settings
    pip install -r requirements.txt
    python rag_code_demo.py
"""

from __future__ import annotations

import os

from dotenv import load_dotenv

load_dotenv()

DOCUMENTS = [
    (
        "2026 Enterprise GPU Compute Tiered Pricing Policy (USD):\n"
        "- Tier 1 (0 to 500 GPU-hours): $2.40 per GPU-hour\n"
        "- Tier 2 (501 to 1,500 GPU-hours): $2.05 per GPU-hour\n"
        "- Tier 3 (above 1,500 GPU-hours): $1.75 per GPU-hour\n"
        "Note: pricing is progressive (marginal per tier). Annual Enterprise "
        "customers receive an 8% volume discount applied to the tiered subtotal.",
        "gpu_pricing_policy_2026.md",
    ),
    (
        "2026 Monthly Uptime SLA Credit Policy:\n"
        "Monthly Uptime % = (Total Minutes in Month - Unplanned Downtime "
        "Minutes) / Total Minutes in Month * 100.\n"
        "- Uptime >= 99.90%: 0% SLA credit\n"
        "- 99.00% <= Uptime < 99.90%: 10% SLA credit applied to the "
        "post-discount net bill\n"
        "- Uptime < 99.00%: 25% SLA credit applied to the post-discount net bill",
        "sla_credit_policy_2026.md",
    ),
    (
        "Tenant Usage & Incident Report - September 2026 (30-day billing cycle):\n"
        "- Tenant ID: acme-ai\n"
        "- Contract Plan: Annual Enterprise Commitment\n"
        "- Total GPU Compute Consumed: 1,840 GPU-hours\n"
        "- Unplanned Service Downtime: 65 minutes",
        "tenant_acme_sep2026_usage.md",
    ),
]

PROMPT_TEMPLATE = """Answer using ONLY the retrieved documents below.
For ALL arithmetic (tiered billing, uptime, credits) you MUST call the
run_python tool instead of calculating mentally, and cite source names.

Retrieved Documents:
{% for doc in documents %}
====== Source: {{ doc.meta.source }} ======
{{ doc.content }}
{% endfor %}
User Question: {{ query }}"""


def build_knowledge_base():
    from haystack import Document
    from haystack.document_stores.in_memory import InMemoryDocumentStore

    store = InMemoryDocumentStore()
    store.write_documents(
        [Document(content=text, meta={"source": source}) for text, source in DOCUMENTS]
    )
    return store


def main() -> None:
    from cubesandbox import Sandbox
    from haystack import Pipeline
    from haystack.components.agents import Agent
    from haystack.components.builders import ChatPromptBuilder
    from haystack.components.generators.chat import OpenAIChatGenerator
    from haystack.components.retrievers.in_memory import InMemoryBM25Retriever
    from haystack.dataclasses import ChatMessage
    from haystack.utils import Secret

    from cube_code_tool import make_cube_python_tool

    template = os.environ.get("CUBE_TEMPLATE_ID")
    if not template:
        raise SystemExit("Missing CUBE_TEMPLATE_ID (see .env.example)")
    llm_key = os.getenv("OPENAI_API_KEY") or os.getenv("TOKENHUB_API_KEY")
    if not llm_key:
        raise SystemExit("Missing LLM API key (set OPENAI_API_KEY or TOKENHUB_API_KEY)")

    generator = OpenAIChatGenerator(
        api_key=Secret.from_token(llm_key),
        model=os.getenv("CHAT_MODEL") or "deepseek-v3",
        api_base_url=os.getenv("OPENAI_BASE_URL")
        or "https://tokenhub.tencentmaas.com/v1",
        timeout=60,
        max_retries=2,
        generation_kwargs={"temperature": 0},
    )

    # One MicroVM for the whole pipeline run; killed on exit (no leaks).
    with Sandbox.create(template=template, timeout=600) as sandbox:
        agent = Agent(
            chat_generator=generator,
            tools=[make_cube_python_tool(sandbox)],
            system_prompt=(
                "You are a precise billing and SLA verification assistant. "
                "Verify every calculation in Python via run_python, show a "
                "step-by-step breakdown, and cite source document names. "
                "Report only numbers actually printed by the executed code."
            ),
            max_agent_steps=6,
            # Feed tool errors back to the model for self-correction
            # instead of crashing the pipeline.
            raise_on_tool_invocation_failure=False,
        )
        pipe = Pipeline()
        pipe.add_component(
            "retriever",
            InMemoryBM25Retriever(document_store=build_knowledge_base(), top_k=3),
        )
        pipe.add_component(
            "prompt_builder",
            ChatPromptBuilder(
                template=[ChatMessage.from_user(PROMPT_TEMPLATE)],
                required_variables=["documents", "query"],
            ),
        )
        pipe.add_component("agent", agent)
        pipe.connect("retriever.documents", "prompt_builder.documents")
        pipe.connect("prompt_builder.prompt", "agent.messages")

        query = (
            "Calculate tenant acme-ai's September GPU bill, verify whether "
            "an SLA credit applies, and provide the final payable amount "
            "with a full breakdown."
        )
        result = pipe.run(
            {"retriever": {"query": query}, "prompt_builder": {"query": query}}
        )

    for msg in reversed(result["agent"]["messages"]):
        if msg.text:
            print(msg.text)
            break


if __name__ == "__main__":
    main()
