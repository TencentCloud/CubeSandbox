"""An AgentScope tool that computes regional sales in a fresh CubeSandbox."""

import argparse
import asyncio
import json
import os
import sys
from pathlib import Path
from typing import Literal

from agentscope.agent import Agent, ReActConfig
from agentscope.credential import CredentialBase, DeepSeekCredential
from agentscope.formatter import OpenAIChatFormatter
from agentscope.message import TextBlock, ToolCallBlock, ToolResultState, UserMsg
from agentscope.model import ChatModelBase, ChatResponse, DeepSeekChatModel
from agentscope.permission import PermissionBehavior, PermissionDecision
from agentscope.tool import FunctionTool, ToolChunk, Toolkit
from cubesandbox import Sandbox

HERE = Path(__file__).resolve().parent
REGIONS = ("east", "west")


def run_in_cube(region: str) -> str:
    if region not in REGIONS:
        raise ValueError("Expected east or west")
    with Sandbox.create(timeout=120, allow_internet_access=False) as sandbox:
        print(f"sandbox_id={sandbox.sandbox_id}", file=sys.stderr)
        for filename in ("sales.csv", "sales.py"):
            sandbox.files.write(f"/tmp/{filename}", (HERE / filename).read_bytes())
        result = sandbox.commands.run(
            "python3 /tmp/sales.py", envs={"REGION": region}, timeout=15
        )
        if result.exit_code != 0:
            raise RuntimeError(f"sales.py exited with code {result.exit_code}")
        summary = json.loads(result.stdout)
        if not isinstance(summary, dict) or summary.keys() != {
            "region",
            "units",
            "revenue_cents",
        }:
            raise ValueError("Unexpected sales fields")
        if summary["region"] != region or not all(
            type(summary[key]) is int for key in ("units", "revenue_cents")
        ):
            raise ValueError("Unexpected sales summary")
        return json.dumps(summary)


async def summarize_sales(region: Literal["east", "west"]) -> ToolChunk:
    """Return units sold and revenue in cents for the requested region."""
    try:
        output = await asyncio.to_thread(run_in_cube, region)
    except Exception as exc:
        # Do not forward SDK tracebacks, guest stderr or credentials to the model.
        return ToolChunk(
            content=[TextBlock(text=f"Sales analysis failed ({type(exc).__name__})")],
            state=ToolResultState.ERROR,
        )
    return ToolChunk(content=[TextBlock(text=output)], state=ToolResultState.SUCCESS)


class FixedCallModel(ChatModelBase):
    """Request a single tool call, then relay its actual output. No LLM key needed."""

    def __init__(self, region: str):
        super().__init__(
            credential=CredentialBase(),
            model="fixed-call",
            parameters=self.Parameters(),
            stream=False,
        )
        self.formatter = OpenAIChatFormatter()
        self.region = region

    async def _call_api(self, model_name, messages, **kwargs):
        results = messages[-1].get_content_blocks("tool_result")
        if results:
            result = results[-1]
            if result.state != ToolResultState.SUCCESS:
                if isinstance(result.output, list) and result.output:
                    raise RuntimeError(result.output[0].text)
                raise RuntimeError("Sales tool did not complete")
            return ChatResponse(content=result.output, is_last=True)
        call = ToolCallBlock(
            id="sales-1", name="summarize_sales", input=json.dumps({"region": self.region})
        )
        return ChatResponse(content=[call], is_last=True)


def build_agent(model: ChatModelBase) -> Agent:
    tool = FunctionTool(
        summarize_sales,
        permission=PermissionDecision(
            behavior=PermissionBehavior.ALLOW, message="Run only the bundled sales example."
        ),
    )
    return Agent(
        name="Analyst",
        system_prompt="Use summarize_sales once and return its JSON output.",
        model=model,
        toolkit=Toolkit(tools=[tool]),
        react_config=ReActConfig(max_iters=2),
    )


def deepseek_flash() -> DeepSeekChatModel:
    key = os.getenv("DEEPSEEK_API_KEY", "").strip()
    if not key:
        raise ValueError("Set DEEPSEEK_API_KEY on the host to use --deepseek")
    return DeepSeekChatModel(
        credential=DeepSeekCredential(api_key=key),
        model="deepseek-flash",
        parameters=DeepSeekChatModel.Parameters(thinking_enable=False, max_tokens=256),
        stream=False,
    )


async def report(region: str, *, deepseek: bool = False) -> str:
    if not os.getenv("CUBE_TEMPLATE_ID", "").strip():
        raise ValueError("Set CUBE_TEMPLATE_ID to a ready template ID")
    agent = build_agent(deepseek_flash() if deepseek else FixedCallModel(region))
    reply = await agent.reply(UserMsg("User", f"Report sales for {region}."))
    if deepseek:
        # A plausible answer alone does not prove that the sandbox ran.
        results = [r for m in agent.state.context for r in m.get_content_blocks("tool_result")]
        if len(results) != 1 or results[0].state != ToolResultState.SUCCESS:
            raise RuntimeError("Expected one successful sales tool call")
        if json.loads(results[0].output[0].text)["region"] != region:
            raise RuntimeError("The model selected a different region")
    return reply.get_text_content()


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--region", choices=REGIONS, default="east")
    parser.add_argument(
        "--deepseek", action="store_true", help="Use DeepSeek Flash on the host"
    )
    args = parser.parse_args()
    try:
        print(asyncio.run(report(args.region, deepseek=args.deepseek)))
    except (RuntimeError, ValueError) as exc:
        raise SystemExit(str(exc)) from None
