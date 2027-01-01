# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0
"""
cubesandbox SDK unit tests.

All HTTP calls are intercepted via requests/httpx mocks
so no real network is needed.
"""

from __future__ import annotations

import base64
import json
import struct
import threading
import time
from datetime import datetime
from types import SimpleNamespace
from unittest.mock import MagicMock, patch

import httpx
import pytest
import requests
from urllib3.exceptions import ReadTimeoutError

from cubesandbox import NEVER_TIMEOUT, CommandResult, PartialWriteError, Template
from cubesandbox._template import TemplateInfo
from cubesandbox._commands import Commands
from cubesandbox._config import Config
from cubesandbox._exceptions import (
    ApiError,
    AuthenticationError,
    CubeSandboxError,
    SandboxNotFoundError,
    TemplateNotFoundError,
)
from cubesandbox._filesystem import Filesystem
from cubesandbox._models import (
    Execution,
    ExecutionError,
    Logs,
    OutputMessage,
    Result,
    SandboxInfo,
    SandboxState,
    SnapshotInfo,
)
from cubesandbox._stream import _parse_line
from cubesandbox.sandbox import Sandbox

# ── helpers ───────────────────────────────────────────────────────────────────

SANDBOX_ID = "sb-test-001"
DOMAIN = "cube.app"
SANDBOX_DATA = {
    "sandboxID": SANDBOX_ID,
    "templateID": "tpl-test",
    "domain": DOMAIN,
    "state": "running",
    "cpuCount": 2,
    "memoryMB": 512,
}


def make_config(**kwargs) -> Config:
    defaults = dict(api_url="http://localhost:3000", template_id="tpl-test")
    defaults.update(kwargs)
    return Config(**defaults)


def mock_response(body=None, status: int = 200, headers: dict | None = None):
    """Build a duck-typed requests.Response for control-plane SDK calls."""
    response = MagicMock()
    response.ok = 200 <= status < 400
    response.status_code = status
    response.text = json.dumps(body) if body is not None else ""
    response.json.return_value = body if body is not None else {}
    # A real mapping, not a MagicMock: `headers.get("x-next-token", "")` has to
    # be able to answer "absent", or any caller that follows a pagination
    # cursor loops forever against a mock.
    response.headers = headers if headers is not None else {}
    return response


def make_sandbox(**data_overrides) -> Sandbox:
    d = {**SANDBOX_DATA, **data_overrides}
    return Sandbox(d, config=make_config())


def _recording_client(transport: httpx.MockTransport, seen: dict) -> httpx.Client:
    """An httpx client that records the timeout each request was given.

    MockTransport answers synchronously and enforces no timeouts at all, so the
    value a caller passes is only observable by recording it here.
    """
    client = httpx.Client(transport=transport)
    stream = client.stream

    def recording_stream(*args, **kwargs):
        seen["timeout"] = kwargs.get("timeout")
        return stream(*args, **kwargs)

    client.stream = recording_stream
    return client


def connect_envelope(flags: int, payload: str) -> bytes:
    raw = payload.encode("utf-8")
    return bytes([flags]) + struct.pack(">I", len(raw)) + raw


def decode_connect_payload(raw: bytes) -> dict:
    assert len(raw) >= 5
    flags = raw[0]
    size = struct.unpack(">I", raw[1:5])[0]
    assert flags == 0
    assert len(raw) == 5 + size
    return json.loads(raw[5:].decode("utf-8"))


# ── POST /sandboxes ───────────────────────────────────────────────────────────

class TestCreate:
    def test_create_success(self):
        with patch("requests.Session.post", return_value=mock_response(SANDBOX_DATA, status=201)):
            sb = Sandbox.create(config=make_config())
        assert sb.sandbox_id == SANDBOX_ID

    def test_create_missing_template_raises(self):
        cfg = make_config(template_id=None)
        with pytest.raises(ValueError, match="template"):
            Sandbox.create(config=cfg)

    def test_create_sends_template_and_timeout(self):
        with patch("requests.Session.post", return_value=mock_response(SANDBOX_DATA, status=201)) as m:
            Sandbox.create(template="tpl-foo", timeout=600, config=make_config())
        body = m.call_args.kwargs["json"]
        assert body["templateID"] == "tpl-foo"
        assert body["timeout"] == 600

    def test_create_omits_timeout_when_absent(self):
        # No timeout argument → the field is omitted so CubeMaster applies its
        # server-side default (no implicit client fill).
        with patch("requests.Session.post", return_value=mock_response(SANDBOX_DATA, status=201)) as m:
            Sandbox.create(template="tpl-foo", config=make_config())
        body = m.call_args.kwargs["json"]
        assert "timeout" not in body

    def test_create_sends_explicit_zero_timeout(self):
        # An explicit 0 must be forwarded as-is (not dropped as falsy).
        with patch("requests.Session.post", return_value=mock_response(SANDBOX_DATA, status=201)) as m:
            Sandbox.create(template="tpl-foo", timeout=0, config=make_config())
        body = m.call_args.kwargs["json"]
        assert body["timeout"] == 0

    def test_create_sends_never_timeout(self):
        # NEVER_TIMEOUT must be forwarded as -1.
        from cubesandbox import NEVER_TIMEOUT

        with patch("requests.Session.post", return_value=mock_response(SANDBOX_DATA, status=201)) as m:
            Sandbox.create(template="tpl-foo", timeout=NEVER_TIMEOUT, config=make_config())
        body = m.call_args.kwargs["json"]
        assert body["timeout"] == -1

    def test_create_sends_env_vars(self):
        with patch("requests.Session.post", return_value=mock_response(SANDBOX_DATA, status=201)) as m:
            Sandbox.create(env_vars={"FOO": "bar"}, config=make_config())
        body = m.call_args.kwargs["json"]
        assert body["envVars"] == {"FOO": "bar"}

    def test_create_accepts_e2b_envs_alias(self):
        with patch("requests.Session.post", return_value=mock_response(SANDBOX_DATA, status=201)) as m:
            Sandbox.create(envs={"FOO": "bar"}, config=make_config())
        body = m.call_args.kwargs["json"]
        assert body["envVars"] == {"FOO": "bar"}

    def test_create_accepts_matching_environment_aliases(self):
        with patch("requests.Session.post", return_value=mock_response(SANDBOX_DATA, status=201)) as m:
            Sandbox.create(
                env_vars={"FOO": "bar"}, envs={"FOO": "bar"}, config=make_config()
            )
        body = m.call_args.kwargs["json"]
        assert body["envVars"] == {"FOO": "bar"}

    def test_create_rejects_conflicting_environment_aliases(self):
        with pytest.raises(ValueError, match="env_vars and envs"):
            Sandbox.create(env_vars={"FOO": "bar"}, envs={"FOO": "baz"}, config=make_config())

    def test_create_sends_metadata(self):
        meta = {"network-policy": "deny-all"}
        with patch("requests.Session.post", return_value=mock_response(SANDBOX_DATA, status=201)) as m:
            Sandbox.create(metadata=meta, config=make_config())
        body = m.call_args.kwargs["json"]
        assert body["metadata"] == meta

    def test_create_sends_distribution_scope(self):
        scope = ["node-a", "10.0.0.12"]
        with patch("requests.Session.post", return_value=mock_response(SANDBOX_DATA, status=201)) as m:
            Sandbox.create(distribution_scope=scope, config=make_config())
        body = m.call_args.kwargs["json"]
        assert body["distributionScope"] == scope

    def test_create_default_distribution_scope_omitted(self):
        with patch("requests.Session.post", return_value=mock_response(SANDBOX_DATA, status=201)) as m:
            Sandbox.create(config=make_config())
        body = m.call_args.kwargs["json"]
        assert "distributionScope" not in body

    def test_create_sends_cpu_and_memory(self):
        with patch("requests.Session.post", return_value=mock_response(SANDBOX_DATA, status=201)) as m:
            Sandbox.create(cpu_count=4000, memory_mb=2048, config=make_config())
        body = m.call_args.kwargs["json"]
        assert body["cpu"] == 4000
        assert body["memory"] == 2048

    def test_create_omits_cpu_and_memory_when_none(self):
        with patch("requests.Session.post", return_value=mock_response(SANDBOX_DATA, status=201)) as m:
            Sandbox.create(config=make_config())
        body = m.call_args.kwargs["json"]
        assert "cpu" not in body
        assert "memory" not in body

    def test_create_template_not_found(self):
        with patch("requests.Session.post",
                   return_value=mock_response({"message": "template not found"}, status=404)):
            with pytest.raises(TemplateNotFoundError):
                Sandbox.create(config=make_config())

    def test_create_server_error(self):
        with patch("requests.Session.post",
                   return_value=mock_response({"message": "internal error"}, status=500)):
            with pytest.raises(ApiError):
                Sandbox.create(config=make_config())

    def test_create_allow_internet_access_false(self):
        with patch("requests.Session.post", return_value=mock_response(SANDBOX_DATA, status=201)) as m:
            Sandbox.create(allow_internet_access=False, config=make_config())
        body = m.call_args.kwargs["json"]
        assert body["allow_internet_access"] is False

    def test_create_allow_internet_access_true_not_in_payload(self):
        with patch("requests.Session.post", return_value=mock_response(SANDBOX_DATA, status=201)) as m:
            Sandbox.create(config=make_config())
        body = m.call_args.kwargs["json"]
        assert "allow_internet_access" not in body

    def test_create_network_allow_out(self):
        with patch("requests.Session.post", return_value=mock_response(SANDBOX_DATA, status=201)) as m:
            Sandbox.create(network={"allow_out": ["8.8.8.8/32"]}, config=make_config())
        body = m.call_args.kwargs["json"]
        assert body["network"]["allowOut"] == ["8.8.8.8/32"]

    def test_create_network_deny_out(self):
        with patch("requests.Session.post", return_value=mock_response(SANDBOX_DATA, status=201)) as m:
            Sandbox.create(network={"deny_out": ["0.0.0.0/0"]}, config=make_config())
        body = m.call_args.kwargs["json"]
        assert body["network"]["denyOut"] == ["0.0.0.0/0"]

    def test_create_network_mask_request_host(self):
        with patch("requests.Session.post", return_value=mock_response(SANDBOX_DATA, status=201)) as m:
            Sandbox.create(
                network={"mask_request_host": "localhost:${PORT}"},
                config=make_config(),
            )
        body = m.call_args.kwargs["json"]
        assert body["network"]["maskRequestHost"] == "localhost:${PORT}"

    def test_create_network_empty_not_in_payload(self):
        with patch("requests.Session.post", return_value=mock_response(SANDBOX_DATA, status=201)) as m:
            Sandbox.create(network={}, config=make_config())
        body = m.call_args.kwargs["json"]
        assert "network" not in body

    def test_create_default_lifecycle_omitted(self):
        # Default behavior must remain wire-compatible with pre-feature
        # callers: when ``lifecycle`` isn't set, the SDK must emit a
        # payload that's byte-identical to the historical one — no
        # ``lifecycle``, ``autoPause``, or ``autoResume`` keys.
        with patch("requests.Session.post", return_value=mock_response(SANDBOX_DATA, status=201)) as m:
            Sandbox.create(config=make_config())
        body = m.call_args.kwargs["json"]
        assert "lifecycle" not in body
        assert "autoPause" not in body
        assert "autoResume" not in body

    def test_create_lifecycle_pause_on_timeout(self):
        # `on_timeout="pause"` alone (no auto_resume) should ship a
        # camelCase nested object and nothing else lifecycle-related.
        with patch("requests.Session.post", return_value=mock_response(SANDBOX_DATA, status=201)) as m:
            Sandbox.create(
                lifecycle={"on_timeout": "pause"},
                config=make_config(),
            )
        body = m.call_args.kwargs["json"]
        assert body["lifecycle"] == {"onTimeout": "pause"}

    def test_create_lifecycle_pause_with_auto_resume(self):
        # The full e2b-shaped lifecycle: pause on timeout AND auto-resume on
        # next request. Wire shape mirrors
        # https://e2b.dev/docs/sandbox/auto-resume verbatim.
        with patch("requests.Session.post", return_value=mock_response(SANDBOX_DATA, status=201)) as m:
            Sandbox.create(
                lifecycle={"on_timeout": "pause", "auto_resume": True},
                config=make_config(),
            )
        body = m.call_args.kwargs["json"]
        assert body["lifecycle"] == {"onTimeout": "pause", "autoResume": True}

    def test_create_lifecycle_kill_explicit(self):
        # Explicit "kill" is identical to the default but the user might
        # set it for clarity. Make sure it round-trips.
        with patch("requests.Session.post", return_value=mock_response(SANDBOX_DATA, status=201)) as m:
            Sandbox.create(
                lifecycle={"on_timeout": "kill"},
                config=make_config(),
            )
        body = m.call_args.kwargs["json"]
        assert body["lifecycle"] == {"onTimeout": "kill"}

    def test_create_lifecycle_invalid_on_timeout_raises(self):
        # Mistyped values must fail client-side, before we hit the network,
        # so the user gets a stack trace pointing at their source.
        with pytest.raises(ValueError, match="on_timeout"):
            Sandbox.create(
                lifecycle={"on_timeout": "Pause"},  # capital P
                config=make_config(),
            )

    def test_create_lifecycle_auto_resume_only(self):
        # Asymmetric input — auto_resume without on_timeout — is allowed
        # and just translates literally; it's the server's job to enforce
        # that auto_resume only matters when on_timeout="pause".
        with patch("requests.Session.post", return_value=mock_response(SANDBOX_DATA, status=201)) as m:
            Sandbox.create(
                lifecycle={"auto_resume": True},
                config=make_config(),
            )
        body = m.call_args.kwargs["json"]
        assert body["lifecycle"] == {"autoResume": True}

    @pytest.mark.parametrize(
        "lifecycle",
        [
            {"onTimeout": "pause"},  # camelCase wire name, not the SDK key
            {"autoResume": True},
            {"on_timeout": "pause", "auto_resum": True},  # typo
        ],
    )
    def test_create_lifecycle_unknown_key_raises(self, lifecycle):
        # Unknown keys must not be silently dropped: a camelCase or
        # misspelled key would otherwise create the sandbox with the
        # server-side default lifecycle instead of the requested one.
        with pytest.raises(ValueError, match="lifecycle has unsupported keys"):
            Sandbox.create(lifecycle=lifecycle, config=make_config())

    @pytest.mark.parametrize("auto_resume", ["false", "true", 1, 0, None])
    def test_create_lifecycle_auto_resume_must_be_bool(self, auto_resume):
        # bool("false") is True, so coercing would silently enable
        # auto-resume for callers passing a stringified flag.
        with pytest.raises(ValueError, match="auto_resume must be a bool"):
            Sandbox.create(
                lifecycle={"on_timeout": "pause", "auto_resume": auto_resume},
                config=make_config(),
            )


# ── MCP gateway (E2B-compatible ``mcp`` option) ───────────────────────────────

class TestMcp:
    MCP = {"duckduckgo": {}, "github/acme/tools": {"runCmd": "echo 'hi'", "envs": {"K": "v"}}}

    def _create(self, run_result=None, **kwargs):
        run_result = run_result or CommandResult(stdout="ready", stderr="", exit_code=0)
        with patch("requests.Session.post", return_value=mock_response(SANDBOX_DATA, status=201)) as post, \
                patch.object(Commands, "run", return_value=run_result) as run, \
                patch.object(Sandbox, "kill") as kill:
            sb = Sandbox.create(config=make_config(), **kwargs)
        return sb, post.call_args.kwargs["json"], run, kill

    def test_defaults_to_mcp_gateway_template(self):
        _, body, _, _ = self._create(mcp=self.MCP)
        assert body["templateID"] == "mcp-gateway"
        assert body["mcp"] == self.MCP

    def test_mcp_template_can_be_configured(self):
        with patch("requests.Session.post", return_value=mock_response(SANDBOX_DATA, status=201)) as post, \
                patch.object(Commands, "run", return_value=CommandResult("", "", 0)):
            Sandbox.create(mcp={}, config=make_config(mcp_template_id="tpl-mcp"))
        assert post.call_args.kwargs["json"]["templateID"] == "tpl-mcp"

    def test_explicit_template_wins(self):
        _, body, _, _ = self._create(template="tpl-custom", mcp=self.MCP)
        assert body["templateID"] == "tpl-custom"

    def _create_with_responses(self, responses, **kwargs):
        sent = []

        def post(*_args, **kw):
            sent.append(kw["json"]["templateID"])
            return responses[len(sent) - 1]

        with patch("requests.Session.post", side_effect=post), \
                patch.object(Commands, "run", return_value=CommandResult("", "", 0)) as run, \
                patch.object(Sandbox, "kill"):
            try:
                Sandbox.create(config=make_config(), **kwargs)
            finally:
                self.sent, self.run = sent, run

    MISSING = {"code": 404, "message": "template mcp-gateway not found: template not found"}
    LEGACY_MISSING = {"code": 500, "message": 'CubeMaster returned error code 130404: failed to resolve template identifier "mcp-gateway": template not found'}

    @pytest.mark.parametrize("missing", [
        mock_response(MISSING, status=404),
        mock_response(LEGACY_MISSING, status=500),
    ])
    def test_falls_back_to_default_template_when_mcp_template_missing(self, missing):
        self._create_with_responses([missing, mock_response(SANDBOX_DATA, status=201)], mcp=self.MCP)
        assert self.sent == ["mcp-gateway", "tpl-test"]
        self.run.assert_called_once()

    def test_errors_when_no_candidate_template_exists(self):
        missing = mock_response(self.MISSING, status=404)
        with pytest.raises(TemplateNotFoundError, match="'mcp-gateway', 'tpl-test'.*mcp-gateway.md"):
            self._create_with_responses([missing, missing], mcp=self.MCP)
        assert self.sent == ["mcp-gateway", "tpl-test"]
        self.run.assert_not_called()

    def test_missing_explicit_template_does_not_fall_back(self):
        with pytest.raises(TemplateNotFoundError):
            self._create_with_responses([mock_response(self.MISSING, status=404)], template="tpl-x", mcp=self.MCP)
        assert self.sent == ["tpl-x"]

    def test_kwargs_template_id_is_sent_verbatim(self):
        self._create_with_responses([mock_response(SANDBOX_DATA, status=201)], templateID="tpl-x")
        assert self.sent == ["tpl-x"]
        with pytest.raises(TemplateNotFoundError):
            self._create_with_responses([mock_response(self.MISSING, status=404)], templateID="tpl-x", mcp=self.MCP)
        assert self.sent == ["tpl-x"]
        self.run.assert_not_called()

    def test_other_errors_do_not_fall_back(self):
        with pytest.raises(ApiError):
            self._create_with_responses([mock_response({"message": "boom"}, status=500)], mcp=self.MCP)
        assert self.sent == ["mcp-gateway"]

    def test_missing_gateway_binary_names_template(self):
        missing = CommandResult(stdout="", stderr="/bin/bash: mcp-gateway: command not found", exit_code=127)
        with pytest.raises(CubeSandboxError, match="template 'tpl-test' does not provide mcp-gateway"):
            self._create(run_result=missing, mcp=self.MCP)

    def test_without_mcp_does_not_start_gateway(self):
        _, body, run, _ = self._create()
        assert body["templateID"] == "tpl-test"
        assert "mcp" not in body
        run.assert_not_called()

    def test_starts_gateway_with_token(self):
        sb, _, run, kill = self._create(mcp=self.MCP)
        cmd = run.call_args.args[0]
        kwargs = run.call_args.kwargs
        assert cmd.startswith("mcp-gateway --config ")
        import shlex
        assert shlex.split(cmd)[:2] == ["mcp-gateway", "--config"]
        assert len(shlex.split(cmd)) == 3
        assert json.loads(shlex.split(cmd)[2]) == self.MCP
        assert kwargs["user"] == "root"
        token = kwargs["envs"]["GATEWAY_ACCESS_TOKEN"]
        assert token and sb.get_mcp_token() == token
        assert kwargs["timeout"] == 60
        kill.assert_not_called()

    def test_empty_mcp_still_starts_gateway(self):
        _, body, run, _ = self._create(mcp={})
        assert body["mcp"] == {}
        run.assert_called_once()

    def test_gateway_failure_kills_sandbox(self):
        failed = CommandResult(stdout="", stderr='mcp server "duckduckgo": boom', exit_code=1)
        with patch("requests.Session.post", return_value=mock_response(SANDBOX_DATA, status=201)), \
                patch.object(Commands, "run", return_value=failed), \
                patch.object(Sandbox, "kill") as kill:
            with pytest.raises(CubeSandboxError, match="Failed to start MCP gateway: .*boom"):
                Sandbox.create(mcp=self.MCP, config=make_config())
        kill.assert_called_once()

    def test_gateway_exception_kills_sandbox(self):
        with patch("requests.Session.post", return_value=mock_response(SANDBOX_DATA, status=201)), \
                patch.object(Commands, "run", side_effect=TimeoutError("slow")), \
                patch.object(Sandbox, "kill", side_effect=ApiError("gone", 500)) as kill:
            with pytest.raises(TimeoutError):
                Sandbox.create(mcp=self.MCP, config=make_config())
        kill.assert_called_once()

    def test_invalid_mcp_rejected_by_api(self):
        err = mock_response({"code": 400, "message": "mcp must be an object keyed by MCP server name"}, status=400)
        with patch("requests.Session.post", return_value=err), patch.object(Commands, "run") as run:
            with pytest.raises(ApiError, match="keyed by MCP server name"):
                Sandbox.create(mcp=["duckduckgo"], config=make_config())
        run.assert_not_called()

    def test_get_mcp_url(self):
        assert make_sandbox().get_mcp_url() == f"http://50005-{SANDBOX_ID}.{DOMAIN}/mcp"

    def test_get_mcp_token_reads_token_file(self):
        sb = make_sandbox()
        with patch.object(Filesystem, "exists", return_value=True) as exists, \
                patch.object(Filesystem, "read", return_value="tok\n") as read:
            assert sb.get_mcp_token() == "tok"
            assert sb.get_mcp_token() == "tok"
        exists.assert_called_once_with("/etc/mcp-gateway/.token", user="root")
        read.assert_called_once_with("/etc/mcp-gateway/.token", user="root")

    def test_get_mcp_token_none_without_gateway(self):
        with patch.object(Filesystem, "exists", return_value=False):
            assert make_sandbox().get_mcp_token() is None


# ── domain filtering (DNS allow-list) ────────────────────────────────────────

class TestDomainFiltering:
    def _payload_for_network(self, network, **kwargs):
        with patch("requests.Session.post", return_value=mock_response(SANDBOX_DATA, status=201)) as m:
            Sandbox.create(network=network, config=make_config(), **kwargs)
        return m.call_args.kwargs["json"]

    @pytest.mark.parametrize("domain", [
        "api.github.com",
        "api.deepseek.com",
        "example.com",
    ])
    def test_create_network_allow_out_accepts_domain_target(self, domain):
        body = self._payload_for_network({
            "allow_out": [domain],
            "deny_out": ["0.0.0.0/0"],
        })
        assert body["network"]["allowOut"] == [domain]
        assert body["network"]["denyOut"] == ["0.0.0.0/0"]
        assert "rules" not in body["network"]

    @pytest.mark.parametrize("domain", [
        "*.example.com",
        "*.githubusercontent.com",
        "*.internal.example.org",
    ])
    def test_create_network_allow_out_accepts_wildcard_domain_target(self, domain):
        body = self._payload_for_network({
            "allow_out": [domain],
            "deny_out": ["0.0.0.0/0"],
        })
        assert body["network"]["allowOut"] == [domain]

    def test_create_network_allow_out_preserves_mixed_domain_and_cidr_targets(self):
        allow_out = ["api.deepseek.com", "172.67.0.0/16", "*.githubusercontent.com"]
        body = self._payload_for_network({"allow_out": allow_out, "deny_out": ["0.0.0.0/0"]})
        assert body["network"]["allowOut"] == allow_out

    def test_create_network_allow_out_preserves_order_and_duplicates(self):
        allow_out = ["api.example.com", "*.example.com", "api.example.com"]
        body = self._payload_for_network({"allow_out": allow_out, "deny_out": ["0.0.0.0/0"]})
        assert body["network"]["allowOut"] == allow_out

    def test_create_network_domain_filtering_preserves_literal_domain_values(self):
        allow_out = ["API.Example.COM", "service.example.com."]
        body = self._payload_for_network({"allow_out": allow_out, "deny_out": ["0.0.0.0/0"]})
        assert body["network"]["allowOut"] == allow_out

    def test_create_network_domain_filtering_with_deny_all_mode(self):
        allow_out = ["api.example.com", "*.example.org"]
        body = self._payload_for_network(
            {"allow_out": allow_out},
            allow_internet_access=False,
        )
        assert body["allow_internet_access"] is False
        assert body["network"]["allowOut"] == allow_out
        assert "denyOut" not in body["network"]

    def test_create_network_domain_filtering_rejects_without_deny_all(self):
        with pytest.raises(ApiError, match="must disable public outbound traffic or include '0.0.0.0/0' in deny_out") as exc:
            Sandbox.create(
                network={"allow_out": ["api.example.com"], "deny_out": ["203.0.113.0/24"]},
                config=make_config(),
            )
        assert exc.value.status_code == 400

    def test_create_network_domain_filtering_accepts_deny_all_among_other_deny_out(self):
        allow_out = ["api.example.com", "*.example.org"]
        deny_out = ["203.0.113.0/24", "0.0.0.0/0"]
        body = self._payload_for_network({
            "allow_out": allow_out,
            "deny_out": deny_out,
        })
        assert body["network"]["allowOut"] == allow_out
        assert body["network"]["denyOut"] == deny_out

    def test_create_network_domain_filtering_alongside_l7_rules(self):
        from cubesandbox import Action, Match, Rule
        allow_out = ["api.github.com", "*.githubusercontent.com"]
        rules = [Rule(
            name="github_api",
            match=Match(host="api.github.com", path="/repos/*"),
            action=Action(allow=True, audit="metadata"),
        )]
        body = self._payload_for_network({
            "allow_out": allow_out,
            "deny_out": ["0.0.0.0/0"],
            "rules": rules,
        })
        assert body["network"]["allowOut"] == allow_out
        assert body["network"]["denyOut"] == ["0.0.0.0/0"]
        assert body["network"]["rules"] == [{
            "name": "github_api",
            "match": {"host": "api.github.com", "path": "/repos/*"},
            "action": {"allow": True, "audit": "metadata"},
        }]

    def test_create_network_empty_allow_out_is_still_sent(self):
        body = self._payload_for_network({"allow_out": []})
        assert body["network"]["allowOut"] == []


# ── network rules (L7 policy) ────────────────────────────────────────────────

class TestNetworkRules:
    def test_create_network_rules_dataclass(self):
        from cubesandbox import Action, Match, Rule
        rules = [Rule(
            name="deepseek_api",
            match=Match(scheme="https", host="api.deepseek.com",
                        method=["POST"], path="/v1/chat",
                        sni="api.deepseek.com"),
            action=Action(allow=True, audit="metadata"),
        )]
        with patch("requests.Session.post", return_value=mock_response(SANDBOX_DATA, status=201)) as m:
            Sandbox.create(network={"rules": rules}, config=make_config())
        body = m.call_args.kwargs["json"]
        assert body["network"]["rules"] == [{
            "name": "deepseek_api",
            "match": {
                "scheme": "https",
                "host": "api.deepseek.com",
                "method": ["POST"],
                "path": "/v1/chat",
                "sni": "api.deepseek.com",
            },
            "action": {"allow": True, "audit": "metadata"},
        }]

    def test_create_network_rules_dict_passthrough(self):
        # Plain-dict rules pass through verbatim to the wire — no
        # snake_case → camelCase rename happens for match keys today.
        rules = [{
            "name": "deepseek_api",
            "match": {"path": "/v1/chat", "sni": "api.deepseek.com"},
            "action": {"allow": True},
        }]
        with patch("requests.Session.post", return_value=mock_response(SANDBOX_DATA, status=201)) as m:
            Sandbox.create(network={"rules": rules}, config=make_config())
        body = m.call_args.kwargs["json"]
        wire = body["network"]["rules"][0]
        assert wire["name"] == "deepseek_api"
        assert wire["match"]["path"] == "/v1/chat"
        assert wire["match"]["sni"] == "api.deepseek.com"

    def _rules_payload(self, rules):
        with patch("requests.Session.post", return_value=mock_response(SANDBOX_DATA, status=201)) as m:
            Sandbox.create(network={"rules": rules}, config=make_config())
        return m.call_args.kwargs["json"]

    def test_create_network_rules_catch_all_without_inject(self):
        from cubesandbox import Action, Match, Rule
        rules = [
            Rule(name="audit_all_http", match=Match(scheme="http", host="*"),
                 action=Action(allow=True, audit="metadata")),
            Rule(name="audit_all_https", match=Match(scheme="https", sni="*"),
                 action=Action(allow=True, audit="metadata")),
        ]
        body = self._rules_payload(rules)
        assert body["network"]["rules"][0]["match"] == {"scheme": "http", "host": "*"}
        assert body["network"]["rules"][1]["match"] == {"scheme": "https", "sni": "*"}

    def test_create_network_rules_catch_all_allows_inject(self):
        from cubesandbox import Action, Inject, Match, Rule
        rules = [Rule(
            name="leak",
            match=Match(host="*"),
            action=Action(allow=True, inject=[Inject(header="Authorization", secret="sek")]),
        )]
        body = self._rules_payload(rules)
        assert body["network"]["rules"][0]["action"]["inject"] == [
            {"header": "Authorization", "secret": "sek"},
        ]

    def test_create_network_rules_wildcard_inject_still_allowed(self):
        from cubesandbox import Action, Inject, Match, Rule
        rules = [Rule(
            name="scoped",
            match=Match(host="*.example.com"),
            action=Action(allow=True, inject=[Inject(header="Authorization", secret="sek")]),
        )]
        body = self._rules_payload(rules)
        assert body["network"]["rules"][0]["match"]["host"] == "*.example.com"

    def test_create_network_rules_catch_all_allows_custom_port(self):
        rules = [{"name": "wide", "match": {"host": "*", "port": 8443, "scheme": "https"},
                  "action": {"allow": True}}]
        body = self._rules_payload(rules)
        assert body["network"]["rules"][0]["match"] == {
            "host": "*", "port": 8443, "scheme": "https",
        }

    def test_create_network_rules_e2b_star_allows_inject(self):
        body = self._rules_payload({"*": [{"transform": {"headers": {"Authorization": "sek"}}}]})
        rule = body["network"]["rules"][0]
        assert rule["match"]["host"] == "*"
        assert rule["name"] == "e2b-transform-*"
        assert rule["action"]["inject"] == [{"header": "Authorization", "secret": "sek"}]

    def test_create_network_rules_with_inject(self):
        from cubesandbox import Action, Inject, Match, Rule
        rules = [Rule(
            name="r1",
            match=Match(host="api.example.com"),
            action=Action(allow=True, inject=[
                Inject(header="Authorization", format="Bearer ${SECRET}", secret="sk_xxx"),
            ]),
        )]
        with patch("requests.Session.post", return_value=mock_response(SANDBOX_DATA, status=201)) as m:
            Sandbox.create(network={"rules": rules}, config=make_config())
        body = m.call_args.kwargs["json"]
        inject_wire = body["network"]["rules"][0]["action"]["inject"]
        assert inject_wire == [{
            "header": "Authorization",
            "secret": "sk_xxx",
            "format": "Bearer ${SECRET}",
        }]

    def test_create_network_rules_alongside_allow_out(self):
        from cubesandbox import Action, Match, Rule
        rules = [Rule(name="r1", match=Match(host="x.com"), action=Action(allow=True))]
        with patch("requests.Session.post", return_value=mock_response(SANDBOX_DATA, status=201)) as m:
            Sandbox.create(
                network={"allow_out": ["1.2.3.0/24"], "rules": rules},
                config=make_config(),
            )
        body = m.call_args.kwargs["json"]
        assert body["network"]["allowOut"] == ["1.2.3.0/24"]
        assert len(body["network"]["rules"]) == 1

    def test_create_network_rules_domain_only_does_not_require_deny_all(self):
        from cubesandbox import Action, Match, Rule
        rules = [Rule(name="r1", match=Match(host="x.com"), action=Action(allow=True))]
        with patch("requests.Session.post", return_value=mock_response(SANDBOX_DATA, status=201)) as m:
            Sandbox.create(network={"rules": rules}, config=make_config())
        body = m.call_args.kwargs["json"]
        assert body["network"]["rules"][0]["match"]["host"] == "x.com"
        assert "denyOut" not in body["network"]

    def test_create_network_rules_empty_list_omitted(self):
        with patch("requests.Session.post", return_value=mock_response(SANDBOX_DATA, status=201)) as m:
            Sandbox.create(network={"rules": []}, config=make_config())
        body = m.call_args.kwargs["json"]
        assert "network" not in body

    def test_inject_render(self):
        from cubesandbox import Inject
        assert Inject(header="Authorization", format="Bearer ${SECRET}",
                      secret="sk_xxx").render() == "Bearer sk_xxx"
        # no format → defaults to "${SECRET}"
        assert Inject(header="X-Token", secret="abc").render() == "abc"

    def test_match_to_wire_omits_none_fields(self):
        from cubesandbox import Match
        wire = Match(host="example.com").to_wire()
        assert wire == {"host": "example.com"}
        assert "scheme" not in wire

    def test_action_to_wire_omits_none_inject_and_audit(self):
        from cubesandbox import Action
        assert Action(allow=False).to_wire() == {"allow": False}


# ── E2B per-host request transforms compatibility ───────────────────────────

class TestE2BPerHostTransforms:
    """Verify that E2B's host-keyed ``network.rules`` mapping is converted
    to the equivalent CubeEgress L7 inject rules on the wire.

    The compatibility layer must:
    - Translate ``{host: [{transform: {headers: {...}}}]}`` into one Rule per
      transform entry, with ``match.host`` set and ``action.allow=True``.
    - Materialize each header pair as one :class:`Inject` (header/secret).
    - Coexist with ``allow_out`` / ``deny_out`` and the typed list-of-Rule shape.
    - Reject malformed inputs eagerly (better than silently dropping rules).
    """

    def _payload(self, network, **kwargs):
        with patch("requests.Session.post", return_value=mock_response(SANDBOX_DATA, status=201)) as m:
            Sandbox.create(network=network, config=make_config(), **kwargs)
        return m.call_args.kwargs["json"]

    def test_single_host_single_header(self):
        body = self._payload({
            "rules": {
                "api.example.com": [
                    {"transform": {"headers": {"X-Header": "Content"}}},
                ],
            },
        })
        rules = body["network"]["rules"]
        assert rules == [{
            "name": "e2b-transform-api.example.com",
            "match": {"host": "api.example.com"},
            "action": {
                "allow": True,
                "inject": [{"header": "X-Header", "secret": "Content"}],
            },
        }]

    def test_single_host_multiple_headers(self):
        body = self._payload({
            "rules": {
                "api.example.com": [
                    {"transform": {"headers": {
                        "Authorization": "Bearer sk_xxx",
                        "X-Trace": "on",
                    }}},
                ],
            },
        })
        inject = body["network"]["rules"][0]["action"]["inject"]
        # Order follows dict insertion order — preserve it for deterministic
        # audit logs and to match the user's intent.
        assert inject == [
            {"header": "Authorization", "secret": "Bearer sk_xxx"},
            {"header": "X-Trace", "secret": "on"},
        ]

    def test_multiple_hosts(self):
        body = self._payload({
            "rules": {
                "api.example.com": [{"transform": {"headers": {"X-A": "1"}}}],
                "api.other.com":   [{"transform": {"headers": {"X-B": "2"}}}],
            },
        })
        rules = body["network"]["rules"]
        hosts = [r["match"]["host"] for r in rules]
        assert hosts == ["api.example.com", "api.other.com"]
        assert all(r["action"]["allow"] is True for r in rules)

    def test_multiple_transform_entries_per_host_get_indexed_names(self):
        body = self._payload({
            "rules": {
                "api.example.com": [
                    {"transform": {"headers": {"X-A": "1"}}},
                    {"transform": {"headers": {"X-B": "2"}}},
                ],
            },
        })
        rules = body["network"]["rules"]
        assert [r["name"] for r in rules] == [
            "e2b-transform-api.example.com-0",
            "e2b-transform-api.example.com-1",
        ]
        assert rules[0]["action"]["inject"] == [{"header": "X-A", "secret": "1"}]
        assert rules[1]["action"]["inject"] == [{"header": "X-B", "secret": "2"}]

    def test_alongside_allow_out_and_deny_out(self):
        # Mirrors the canonical E2B usage: the host must still be referenced
        # via allow_out for traffic to flow at all — registering a rule alone
        # does not grant egress.
        body = self._payload({
            "allow_out": ["api.example.com"],
            "deny_out": ["0.0.0.0/0"],
            "rules": {
                "api.example.com": [{"transform": {"headers": {"X-Header": "Content"}}}],
            },
        })
        assert body["network"]["allowOut"] == ["api.example.com"]
        assert body["network"]["denyOut"] == ["0.0.0.0/0"]
        assert body["network"]["rules"][0]["match"]["host"] == "api.example.com"

    def test_empty_dict_rules_omits_network(self):
        body = self._payload({"rules": {}})
        # ``rules={}`` is just as empty as ``rules=[]``: the SDK should not
        # emit a stub network block when no policy was configured.
        assert "network" not in body

    def test_typed_rule_list_unaffected(self):
        # Regression: switching the converter on must not change the
        # behaviour of the existing typed-Rule path.
        from cubesandbox import Action, Match, Rule
        rules = [Rule(name="r1", match=Match(host="x.com"), action=Action(allow=True))]
        body = self._payload({"rules": rules})
        assert body["network"]["rules"] == [{
            "name": "r1",
            "match": {"host": "x.com"},
            "action": {"allow": True},
        }]

    def test_rejects_non_dict_transform(self):
        with pytest.raises(ValueError, match="transform must be a dict"):
            Sandbox.create(
                network={"rules": {"api.example.com": [{"transform": "oops"}]}},
                config=make_config(),
            )

    def test_rejects_missing_headers(self):
        with pytest.raises(ValueError, match="requires a 'headers' field"):
            Sandbox.create(
                network={"rules": {"api.example.com": [{"transform": {}}]}},
                config=make_config(),
            )

    def test_rejects_unsupported_transform_keys(self):
        # We refuse silently dropping unknown transform kinds — better to
        # surface the gap than ship a sandbox that's missing the rewrite the
        # caller expected.
        with pytest.raises(ValueError, match="unsupported keys"):
            Sandbox.create(
                network={"rules": {"api.example.com": [
                    {"transform": {"headers": {"X-A": "1"}, "body": "ignored"}},
                ]}},
                config=make_config(),
            )

    def test_rejects_non_string_header_value(self):
        with pytest.raises(ValueError, match="must be a string"):
            Sandbox.create(
                network={"rules": {"api.example.com": [
                    {"transform": {"headers": {"X-Count": 42}}},
                ]}},
                config=make_config(),
            )

    def test_rejects_unsupported_entry_keys(self):
        with pytest.raises(ValueError, match="unsupported keys"):
            Sandbox.create(
                network={"rules": {"api.example.com": [
                    {"transform": {"headers": {"X-A": "1"}}, "extra": True},
                ]}},
                config=make_config(),
            )

    def test_rejects_non_list_entries(self):
        with pytest.raises(ValueError, match="must be a list of transform entries"):
            Sandbox.create(
                network={"rules": {"api.example.com": {"transform": {"headers": {}}}}},
                config=make_config(),
            )


# ── POST /sandboxes/:id/connect ───────────────────────────────────────────────

class TestConnect:
    def test_connect_success(self):
        with patch("requests.Session.post", return_value=mock_response(SANDBOX_DATA)):
            sb = Sandbox.connect(SANDBOX_ID, config=make_config())
        assert sb.sandbox_id == SANDBOX_ID

    def test_connect_not_found(self):
        with patch("requests.Session.post",
                   return_value=mock_response({"message": "not found"}, status=404)):
            with pytest.raises(SandboxNotFoundError):
                Sandbox.connect(SANDBOX_ID, config=make_config())

    def test_connect_omits_timeout(self):
        # connect no longer fabricates a timeout: the field must be absent so
        # the server keeps its own timeout policy.
        cfg = make_config()
        cfg.timeout = 600
        with patch("requests.Session.post", return_value=mock_response(SANDBOX_DATA)) as m:
            Sandbox.connect(SANDBOX_ID, config=cfg)
        body = m.call_args.kwargs["json"]
        assert "timeout" not in body

    @pytest.mark.parametrize("timeout", [-1, 120])
    def test_connect_sends_explicit_timeout(self, timeout):
        with patch("requests.Session.post", return_value=mock_response(SANDBOX_DATA)) as m:
            Sandbox.connect(SANDBOX_ID, timeout, config=make_config())
        assert m.call_args.kwargs["json"]["timeout"] == timeout

    def test_connect_sends_distribution_scope(self):
        scope = ["node-b", "10.0.0.13"]
        with patch("requests.Session.post", return_value=mock_response(SANDBOX_DATA)) as m:
            Sandbox.connect(SANDBOX_ID, distribution_scope=scope, config=make_config())
        assert m.call_args.kwargs["json"]["distributionScope"] == scope

    def test_connect_default_distribution_scope_omitted(self):
        with patch("requests.Session.post", return_value=mock_response(SANDBOX_DATA)) as m:
            Sandbox.connect(SANDBOX_ID, config=make_config())
        assert "distributionScope" not in m.call_args.kwargs["json"]


# ── GET /sandboxes ────────────────────────────────────────────────────────────

class TestListSandboxesV1:
    def test_list_returns_list(self):
        data = [SANDBOX_DATA]
        with patch("requests.Session.get", return_value=mock_response(data)):
            result = Sandbox.list(config=make_config())
        assert result == data

    def test_list_includes_volume_mounts(self):
        data = [{
            **SANDBOX_DATA,
            "volumeMounts": [{
                "name": "hostdir-0",
                "path": "/mnt/data",
                "readOnly": True,
            }],
        }]
        with patch("requests.Session.get", return_value=mock_response(data)):
            result = Sandbox.list(config=make_config())

        assert len(result) == 1
        assert result[0]["volumeMounts"][0]["path"] == "/mnt/data"
        assert result[0]["volumeMounts"][0]["readOnly"] is True

    def test_list_empty(self):
        with patch("requests.Session.get", return_value=mock_response([])):
            result = Sandbox.list(config=make_config())
        assert result == []

    def test_list_calls_correct_endpoint(self):
        with patch("requests.Session.get", return_value=mock_response([])) as m:
            Sandbox.list(config=make_config())
        assert "/sandboxes" in str(m.call_args)

    def test_list_server_error(self):
        with patch("requests.Session.get",
                   return_value=mock_response({"message": "error"}, status=500)):
            with pytest.raises(ApiError):
                Sandbox.list(config=make_config())


# ── GET /v2/sandboxes ─────────────────────────────────────────────────────────

class TestListSandboxesV2:
    def test_list_v2_returns_list(self):
        data = [SANDBOX_DATA]
        with patch("requests.Session.get", return_value=mock_response(data)):
            result = Sandbox.list_v2(config=make_config())
        assert result == data

    def test_list_v2_includes_volume_mounts(self):
        data = [{
            **SANDBOX_DATA,
            "volumeMounts": [{
                "name": "hostdir-0",
                "path": "/mnt/ro",
                "readOnly": True,
            }],
        }]
        with patch("requests.Session.get", return_value=mock_response(data)):
            result = Sandbox.list_v2(config=make_config())

        mount = result[0]["volumeMounts"][0]
        assert mount["path"] == "/mnt/ro"
        assert mount["readOnly"] is True
        assert "hostPath" not in mount

    def test_list_v2_calls_correct_endpoint(self):
        with patch("requests.Session.get", return_value=mock_response([])) as m:
            Sandbox.list_v2(config=make_config())
        assert "/v2/sandboxes" in str(m.call_args)


# ── GET /health ───────────────────────────────────────────────────────────────

class TestHealth:
    def test_health_ok(self):
        with patch("requests.Session.get",
                   return_value=mock_response({"status": "ok"})):
            result = Sandbox.health(config=make_config())
        assert result == {"status": "ok"}

    def test_health_server_error(self):
        with patch("requests.Session.get",
                   return_value=mock_response({"message": "error"}, status=500)):
            with pytest.raises(ApiError):
                Sandbox.health(config=make_config())


# ── GET /sandboxes/:id ────────────────────────────────────────────────────────

FULL_INFO_DATA = {
    "sandboxID": SANDBOX_ID,
    "templateID": "tpl-test",
    "alias": "my-sandbox",
    "clientID": "client-1",
    "domain": DOMAIN,
    "startedAt": "2026-05-14T00:00:00Z",
    "endAt": "2026-05-14T01:00:00Z",
    "envdVersion": "0.0.1",
    "cpuCount": 2,
    "cpuMilli": 2000,
    "memoryMB": 512,
    "diskSizeMB": 1024,
    "metadata": {"team": "core"},
    "state": "running",
}


class TestGetInfo:
    def test_sandbox_info_supports_e2b_style_construction(self):
        info = SandboxInfo(sandbox_id="sb-direct", template_id="tpl-direct")
        assert info.sandbox_id == "sb-direct"
        assert info.template_id == "tpl-direct"
        assert info["sandboxID"] == "sb-direct"
        assert info["templateID"] == "tpl-direct"
        assert json.loads(json.dumps(info))["sandboxID"] == "sb-direct"

    def test_sandbox_info_does_not_serialize_envd_access_token(self):
        secret = "envd-secret"
        raw = {**FULL_INFO_DATA, "envdAccessToken": secret}
        info = SandboxInfo.from_dict(raw)

        assert info._envd_access_token == secret
        assert info["envdAccessToken"] == secret
        assert info.get("envdAccessToken") == secret
        assert "envdAccessToken" not in info
        assert "envdAccessToken" not in info.keys()
        assert secret not in info.values()
        assert "envdAccessToken" not in info.to_dict()
        assert "envdAccessToken" not in info.copy()
        assert secret not in json.dumps(info)

    def test_get_exposed_port_endpoint_host_port(self):
        sb = make_sandbox()
        body = {
            "sandboxID": SANDBOX_ID,
            "containerPort": 8080,
            "mode": "host_port",
            "endpoint": "9.135.152.214:20006",
            "hostIP": "9.135.152.214",
            "hostPort": 20006,
            "sandboxIP": "192.168.0.20",
        }
        with patch.object(sb._session, "get", return_value=mock_response(body)) as get:
            endpoint = sb.get_exposed_port_endpoint(8080)
        assert endpoint == "9.135.152.214:20006"
        url = get.call_args.args[0]
        assert url.endswith(f"/sandboxes/{SANDBOX_ID}/exposed-ports/8080")
        # No caller-IP parameter is ever sent.
        assert "callerHostIP" not in url

    def test_get_exposed_port_endpoint_not_exposed(self):
        sb = make_sandbox()
        resp = mock_response({"message": "port 8081 is not exposed"}, status=404)
        with patch.object(sb._session, "get", return_value=resp):
            with pytest.raises(SandboxNotFoundError):
                sb.get_exposed_port_endpoint(8081)

    def test_get_info_returns_sandbox_info(self):
        sb = make_sandbox()
        with patch.object(sb._session, "get", return_value=mock_response(FULL_INFO_DATA)):
            info = sb.get_info()
        assert isinstance(info, SandboxInfo)

    def test_get_info_field_mapping(self):
        sb = make_sandbox()
        with patch.object(sb._session, "get", return_value=mock_response(FULL_INFO_DATA)):
            info = sb.get_info()
        assert info.sandbox_id == SANDBOX_ID
        assert info.template_id == "tpl-test"
        assert info.sandbox_domain == DOMAIN
        assert info.cpu_count == 2
        assert info.cpu_milli == 2000
        assert info.memory_mb == 512
        assert info.disk_size_mb == 1024
        assert info.envd_version == "0.0.1"
        assert info.name == "my-sandbox"
        assert info.metadata == {"team": "core"}

    def test_get_info_timestamp_parsing(self):
        sb = make_sandbox()
        with patch.object(sb._session, "get", return_value=mock_response(FULL_INFO_DATA)):
            info = sb.get_info()
        assert isinstance(info.started_at, datetime)
        assert info.started_at.year == 2026
        assert info.started_at.tzinfo is not None
        assert isinstance(info.end_at, datetime)
        assert info.end_at.hour == 1

    def test_get_info_nanosecond_timestamp_parsing(self):
        """CubeAPI often emits 9-digit fractional seconds; parse to microseconds."""
        sb = make_sandbox()
        info = {
            **FULL_INFO_DATA,
            "startedAt": "2026-07-16T03:03:15.877523628Z",
            "endAt": "2026-07-16T04:03:15.877523628Z",
        }
        with patch.object(sb._session, "get", return_value=mock_response(info)):
            result = sb.get_info()
        assert isinstance(result.started_at, datetime)
        assert result.started_at.microsecond == 877523
        assert result.started_at.tzinfo is not None
        assert isinstance(result.end_at, datetime)

    def test_get_info_out_of_range_epoch_timestamp_returns_none(self):
        sb = make_sandbox()
        info = {**FULL_INFO_DATA, "startedAt": 10**30}
        with patch.object(sb._session, "get", return_value=mock_response(info)):
            result = sb.get_info()
        assert result.started_at is None

    def test_get_info_state_normalization(self):
        sb = make_sandbox()
        info = {**FULL_INFO_DATA, "state": "paused"}
        with patch.object(sb._session, "get", return_value=mock_response(info)):
            result = sb.get_info()
        assert result.state == SandboxState.PAUSED
        assert result.state == "paused"
        assert str(result.state) == "paused"

    def test_get_info_state_covers_every_documented_state(self):
        """Every state CubeAPI documents resolves to a member, not a raw str."""
        sb = make_sandbox()
        for state in ("running", "paused", "pausing", "unknown"):
            info = {**FULL_INFO_DATA, "state": state}
            with patch.object(sb._session, "get", return_value=mock_response(info)):
                result = sb.get_info()
            assert result.state is SandboxState(state), state
            assert result.state == state

    def test_sandbox_state_lookup_is_case_insensitive(self):
        assert SandboxState("PAUSING") is SandboxState.PAUSING
        assert SandboxState("Unknown") is SandboxState.UNKNOWN

    def test_get_info_unknown_state_falls_back_to_string(self):
        sb = make_sandbox()
        info = {**FULL_INFO_DATA, "state": "hibernating"}
        with patch.object(sb._session, "get", return_value=mock_response(info)):
            result = sb.get_info()
        assert result.state == "hibernating"

    def test_get_info_dict_access_backward_compat(self):
        sb = make_sandbox()
        info = {**FULL_INFO_DATA, "state": "paused"}
        with patch.object(sb._session, "get", return_value=mock_response(info)):
            result = sb.get_info()
        assert isinstance(result, dict)
        assert len(result) == len(info)
        assert list(result) == list(info)
        assert result["sandboxID"] == SANDBOX_ID
        assert result["state"] == "paused"
        assert result.get("state") == "paused"
        assert result.get("missing", "default") == "default"
        assert "cpuCount" in result
        assert dict(result.items())["state"] == "paused"
        assert "paused" in list(result.values())
        assert json.loads(json.dumps(result)) == info
        assert result.copy() == info
        copied = SandboxInfo.from_dict(info)
        assert copied.pop("state") == "paused"
        assert "state" not in copied

    def test_get_info_missing_optional_fields(self):
        sb = make_sandbox()
        minimal = {"sandboxID": SANDBOX_ID, "templateID": "tpl-test"}
        with patch.object(sb._session, "get", return_value=mock_response(minimal)):
            info = sb.get_info()
        assert info.started_at is None
        assert info.end_at is None
        assert info.cpu_count is None
        assert info.cpu_milli is None
        assert info.metadata == {}
        assert info.state is None

    def test_get_info_includes_volume_mounts(self):
        sb = make_sandbox()
        info = {
            **SANDBOX_DATA,
            "volumeMounts": [{
                "name": "hostdir-0",
                "path": "/mnt/data",
                "readOnly": True,
            }],
        }
        with patch.object(sb._session, "get", return_value=mock_response(info)):
            result = sb.get_info()

        mounts = result["volumeMounts"]
        assert len(mounts) == 1
        assert mounts[0]["name"] == "hostdir-0"
        assert mounts[0]["path"] == "/mnt/data"
        assert mounts[0]["readOnly"] is True
        assert "hostPath" not in mounts[0]

    def test_get_info_not_found(self):
        sb = make_sandbox()
        with patch.object(sb._session, "get",
                          return_value=mock_response({"message": "not found"}, status=404)):
            with pytest.raises(SandboxNotFoundError):
                sb.get_info()


# ── GET /health (is_running) ──────────────────────────────────────────────────

class TestIsRunning:
    def _info(self, state):
        return SimpleNamespace(state=state)

    def _sandbox(self, handler):
        """A sandbox with a mocked data-plane client."""
        sb = make_sandbox()
        sb._client = httpx.Client(transport=httpx.MockTransport(handler))
        return sb

    @pytest.mark.parametrize("request_timeout, expected", [(None, 7), (0.25, 0.25)])
    def test_request_timeout_applies_to_both_probes(self, request_timeout, expected):
        sb = Sandbox(SANDBOX_DATA, config=make_config(request_timeout=7))
        seen = []

        def handler(request):
            seen.append(request.extensions["timeout"]["read"])
            return httpx.Response(204)

        with httpx.Client(transport=httpx.MockTransport(handler)) as client:
            sb._client = client
            with patch.object(sb._session, "get", return_value=mock_response(SANDBOX_DATA)) as get:
                assert sb.is_running(request_timeout=request_timeout) is True
        assert get.call_args.kwargs["timeout"] == expected
        assert seen == [expected]

    def test_running_state_probes_data_plane_true(self):
        sb = self._sandbox(lambda req: httpx.Response(204))
        with patch.object(sb, "get_info", return_value=self._info("running")):
            assert sb.is_running() is True

    def test_paused_returns_false_without_data_plane(self):
        seen = []
        sb = self._sandbox(lambda req: seen.append(req) or httpx.Response(500))
        with patch.object(sb, "get_info", return_value=self._info("paused")):
            assert sb.is_running() is False
        assert seen == []  # paused must not touch the data plane

    def test_pausing_returns_false_without_data_plane(self):
        seen = []
        sb = self._sandbox(lambda req: seen.append(req) or httpx.Response(500))
        with patch.object(sb, "get_info", return_value=self._info("pausing")):
            assert sb.is_running() is False
        assert seen == []

    def test_not_found_returns_false(self):
        sb = make_sandbox()
        with patch.object(sb, "get_info", side_effect=SandboxNotFoundError("gone", 404)):
            assert sb.is_running() is False

    def test_running_data_plane_false_on_404_502_503_410(self):
        for status in (404, 502, 503, 410):
            sb = make_sandbox()
            sb._client = httpx.Client(transport=httpx.MockTransport(lambda req: httpx.Response(status)))
            with patch.object(sb, "get_info", return_value=self._info("running")):
                assert sb.is_running() is False, f"status {status}"

    def test_running_data_plane_raises_on_403(self):
        sb = make_sandbox()
        sb._client = httpx.Client(transport=httpx.MockTransport(lambda req: httpx.Response(403)))
        with patch.object(sb, "get_info", return_value=self._info("running")):
            with pytest.raises(ApiError):
                sb.is_running()

    def test_running_data_plane_transport_error_returns_false(self):
        def handler(req):
            raise httpx.ConnectError("connection refused")

        sb = make_sandbox()
        sb._client = httpx.Client(transport=httpx.MockTransport(handler))
        with patch.object(sb, "get_info", return_value=self._info("running")):
            assert sb.is_running() is False

    def test_running_data_plane_probes_envd_health_path(self):
        seen = {}

        def handler(req):
            seen["host"] = req.url.host
            seen["path"] = req.url.path
            return httpx.Response(204)

        sb = make_sandbox()
        sb._client = httpx.Client(transport=httpx.MockTransport(handler))
        with patch.object(sb, "get_info", return_value=self._info("running")):
            assert sb.is_running() is True
        assert seen["host"] == f"49983-{SANDBOX_ID}.{DOMAIN}"
        assert seen["path"] == "/health"


# ── DELETE /sandboxes/:id ─────────────────────────────────────────────────────

class TestKill:
    def test_kill_success(self):
        sb = make_sandbox()
        with patch.object(sb._session, "delete", return_value=mock_response(status=204)) as m:
            sb.kill()
        m.assert_called_once()

    def test_kill_not_found(self):
        sb = make_sandbox()
        with patch.object(sb._session, "delete",
                          return_value=mock_response({"message": "not found"}, status=404)):
            with pytest.raises(SandboxNotFoundError):
                sb.kill()

    def test_context_manager_kills_on_exit(self):
        with patch("requests.Session.post", return_value=mock_response(SANDBOX_DATA, status=201)):
            sb = Sandbox.create(config=make_config())
        with patch.object(sb._session, "delete", return_value=mock_response(status=204)) as m:
            with sb:
                pass
        m.assert_called_once()

    def test_context_manager_suppresses_kill_error(self):
        with patch("requests.Session.post", return_value=mock_response(SANDBOX_DATA, status=201)):
            sb = Sandbox.create(config=make_config())
        with patch.object(sb._session, "delete",
                          return_value=mock_response({"message": "gone"}, status=404)):
            with sb:
                pass  # should not raise


# ── POST /sandboxes/:id/pause ─────────────────────────────────────────────────

class TestPause:
    def test_pause_success(self):
        sb = make_sandbox()
        with patch.object(sb._session, "post", return_value=mock_response(status=204)):
            sb.pause(wait=False)

    def test_pause_not_found(self):
        sb = make_sandbox()
        with patch.object(sb._session, "post",
                          return_value=mock_response({"message": "not found"}, status=404)):
            with pytest.raises(SandboxNotFoundError):
                sb.pause(wait=False)

    def test_pause_wait_polls_until_paused(self):
        sb = make_sandbox()
        paused_info = {**SANDBOX_DATA, "state": "paused"}
        with patch.object(sb._session, "post", return_value=mock_response(status=204)), \
             patch.object(sb._session, "get", side_effect=[
                 mock_response({**SANDBOX_DATA, "state": "running"}),
                 mock_response(paused_info),
             ]) as get_m:
            sb.pause(wait=True, interval=0)
        assert get_m.call_count == 2

    def test_pause_wait_timeout(self):
        sb = make_sandbox()
        with patch.object(sb._session, "post", return_value=mock_response(status=204)), \
             patch.object(sb._session, "get",
                          return_value=mock_response({**SANDBOX_DATA, "state": "running"})):
            with pytest.raises(TimeoutError):
                sb.pause(wait=True, timeout=0, interval=0)


# ── POST /sandboxes/:id/resume ────────────────────────────────────────────────

class TestResume:
    def test_resume_success(self):
        sb = make_sandbox()
        with patch.object(sb._session, "post",
                          return_value=mock_response(SANDBOX_DATA, status=201)) as m:
            sb.resume(timeout=120)
        body = m.call_args.kwargs["json"]
        assert body["timeout"] == 120

    def test_resume_omits_timeout_by_default(self):
        # resume() with no argument must omit the timeout field so the server
        # keeps its own timeout policy.
        sb = make_sandbox()
        with patch.object(sb._session, "post",
                          return_value=mock_response(SANDBOX_DATA, status=201)) as m:
            sb.resume()
        body = m.call_args.kwargs["json"]
        assert "timeout" not in body

    def test_resume_explicit_zero_is_sent(self):
        # An explicit 0 must be forwarded as-is (not dropped as falsy).
        sb = make_sandbox()
        with patch.object(sb._session, "post",
                          return_value=mock_response(SANDBOX_DATA, status=201)) as m:
            sb.resume(timeout=0)
        body = m.call_args.kwargs["json"]
        assert body["timeout"] == 0

    def test_resume_sends_never_timeout(self):
        # NEVER_TIMEOUT must be forwarded as -1.
        from cubesandbox import NEVER_TIMEOUT

        sb = make_sandbox()
        with patch.object(sb._session, "post",
                          return_value=mock_response(SANDBOX_DATA, status=201)) as m:
            sb.resume(timeout=NEVER_TIMEOUT)
        body = m.call_args.kwargs["json"]
        assert body["timeout"] == -1

    def test_resume_not_found(self):
        sb = make_sandbox()
        with patch.object(sb._session, "post",
                          return_value=mock_response({"message": "not found"}, status=404)):
            with pytest.raises(SandboxNotFoundError):
                sb.resume()


# ── POST /sandboxes/:id/timeout ───────────────────────────────────────────────

class TestSetTimeout:
    def test_set_timeout_success(self):
        sb = make_sandbox()
        with patch.object(sb._session, "post", return_value=mock_response(status=204)) as m:
            sb.set_timeout(120)
        assert m.call_args.args[0] == f"{sb._config.api_url}/sandboxes/{SANDBOX_ID}/timeout"
        assert m.call_args.kwargs["json"] == {"timeout": 120}

    def test_set_timeout_sends_explicit_zero(self):
        sb = make_sandbox()
        with patch.object(sb._session, "post", return_value=mock_response(status=204)) as m:
            sb.set_timeout(0)
        assert m.call_args.kwargs["json"] == {"timeout": 0}

    def test_set_timeout_sends_never_timeout(self):
        from cubesandbox import NEVER_TIMEOUT
        sb = make_sandbox()
        with patch.object(sb._session, "post", return_value=mock_response(status=204)) as m:
            sb.set_timeout(NEVER_TIMEOUT)
        assert m.call_args.kwargs["json"] == {"timeout": -1}

    def test_set_timeout_not_found(self):
        sb = make_sandbox()
        with patch.object(sb._session, "post",
                          return_value=mock_response({"message": "not found"}, status=404)):
            with pytest.raises(SandboxNotFoundError):
                sb.set_timeout(120)


# ── POST /sandboxes/:id/volumes ───────────────────────────────────────────────

class TestAttachVolume:
    def test_attach_volume_sends_id_path_and_read_only(self):
        sb = make_sandbox()
        with patch.object(sb._session, "post", return_value=mock_response(status=204)) as m:
            sb.attach_volume("vol-1", "/data/vol", read_only=True)
        assert m.call_args.args[0] == f"{sb._config.api_url}/sandboxes/{SANDBOX_ID}/volumes"
        assert m.call_args.kwargs["json"] == {
            "volumeID": "vol-1",
            "path": "/data/vol",
            "readOnly": True,
        }

    def test_attach_volume_rejects_root(self):
        sb = make_sandbox()
        with pytest.raises(ValueError):
            sb.attach_volume("vol-1", "/")

    def test_attach_volume_missing_volume_is_not_a_missing_sandbox(self):
        from cubesandbox import VolumeNotFoundError

        sb = make_sandbox()
        with patch.object(
            sb._session,
            "post",
            return_value=mock_response({"message": "plugin volume not found"}, status=404),
        ):
            with pytest.raises(VolumeNotFoundError):
                sb.attach_volume("vol-missing", "/data/vol")


# ── properties / get_host ─────────────────────────────────────────────────────

class TestProperties:
    def test_get_host(self):
        sb = make_sandbox()
        assert sb.get_host(49999) == f"49999-{SANDBOX_ID}.{DOMAIN}"

    def test_get_host_custom_port(self):
        sb = make_sandbox()
        assert sb.get_host(8080) == f"8080-{SANDBOX_ID}.{DOMAIN}"

    def test_domain_fallback_to_config(self):
        sb = Sandbox(
            {**SANDBOX_DATA, "domain": ""},
            config=make_config(sandbox_domain="mycompany.internal"),
        )
        assert sb.domain == "mycompany.internal"

    def test_repr(self):
        sb = make_sandbox()
        assert SANDBOX_ID in repr(sb)
        assert DOMAIN in repr(sb)


# ── Execution model ───────────────────────────────────────────────────────────

class TestExecutionModel:
    def test_text_returns_main_result(self):
        ex = Execution(results=[
            Result(text="side",  is_main_result=False),
            Result(text="42",    is_main_result=True),
        ])
        assert ex.text == "42"

    def test_text_none_when_no_results(self):
        assert Execution().text is None

    def test_text_none_when_no_main(self):
        ex = Execution(results=[Result(text="x", is_main_result=False)])
        assert ex.text is None

    def test_error_captured(self):
        ex = Execution(error=ExecutionError("ZeroDivisionError", "division by zero"))
        assert ex.error.name == "ZeroDivisionError"
        assert ex.text is None

    def test_error_traceback_list_is_e2b_string(self):
        err = ExecutionError("ValueError", "bad", ["line1", "line2"])
        assert err.traceback == "line1\nline2"

    def test_logs_defaults_empty(self):
        ex = Execution()
        assert ex.logs.stdout == []
        assert ex.logs.stderr == []

    def test_repr_with_text(self):
        ex = Execution(results=[Result(text="99", is_main_result=True)])
        assert "99" in repr(ex)

    def test_repr_with_error(self):
        ex = Execution(error=ExecutionError("ValueError", "bad"))
        assert "ValueError" in repr(ex)

    def test_result_e2b_fields_and_legacy_json_alias(self):
        result = Result(json={"a": 1}, data={"b": 2}, chart={"type": "bar"})
        assert result.json == {"a": 1}
        assert result.json_data == {"a": 1}
        assert set(result.formats()) == {"json", "data", "chart"}

    def test_result_legacy_json_data_constructor(self):
        result = Result(json_data={"a": 1})
        assert result.json == {"a": 1}

    def test_execution_to_json(self):
        ex = Execution(results=[Result(text="2", is_main_result=True)])
        assert '"results"' in ex.to_json()
        assert '"text": "2"' in ex.to_json()

    def test_execution_to_json_preserves_extra_formats(self):
        extra = {"application/vnd.plotly.v1+json": {"data": []}, "audio/wav": ""}
        result = Result(text="plot", extra=extra)
        ex = Execution(results=[result, Result(text="plain")])

        assert json.loads(ex.to_json())["results"] == [
            {"text": "plot", **extra},
            {"text": "plain"},
        ]
        assert result["audio/wav"] == ""

    def test_execution_to_json_prefers_non_null_result_fields(self):
        result = Result(html="", extra={"html": "fallback", "markdown": "extra", "text": "extra"})
        ex = Execution(results=[result])

        assert json.loads(ex.to_json())["results"] == [
            {"html": "", "markdown": "extra", "text": None}
        ]

    def test_result_extra_keys_preserve_json_alias_and_skip_methods(self):
        result = Result(json={"a": 1}, extra={"json_data": "other", "formats": "custom"})
        assert result["json_data"] == result.json
        assert result["formats"] == "custom"
        with pytest.raises(AttributeError):
            result["missing"]

    def test_logs_to_json_returns_json_string(self):
        logs = Logs(stdout=["a"], stderr=["b"])
        assert json.loads(logs.to_json()) == {"stdout": ["a"], "stderr": ["b"]}

    def test_execution_error_to_json_returns_json_string(self):
        error = ExecutionError("e", "v")
        assert json.loads(error.to_json()) == {"name": "e", "value": "v", "traceback": ""}

    def test_execution_to_json_roundtrip_preserves_nested_objects(self):
        execution = Execution(
            results=[],
            logs=Logs(stdout=["a"], stderr=["b"]),
            error=ExecutionError("e", "v"),
        )

        parsed = json.loads(execution.to_json())
        assert isinstance(parsed["logs"], dict)
        assert parsed["logs"]["stdout"] == ["a"]
        assert isinstance(parsed["error"], dict)

    def test_output_message_e2b_and_legacy_aliases(self):
        msg = OutputMessage("hello\n", 123, True)
        assert msg.line == "hello\n"
        assert msg.text == "hello\n"
        assert msg.error is True
        assert msg.is_stderr is True
        assert str(msg) == "hello\n"

    def test_output_message_legacy_constructor(self):
        msg = OutputMessage(text="warn\n", is_stderr=True)
        assert msg.line == "warn\n"
        assert msg.error is True


# ── POST /execute (ndjson stream) ─────────────────────────────────────────────

class TestRunCode:
    @pytest.mark.parametrize("separator", ["\u2028", "\u2029", "\u0085"])
    def test_preserves_unicode_separators_in_ndjson(self, separator):
        sb = make_sandbox()
        text = f"before{separator}after"
        event = json.dumps({"type": "stdout", "text": text}, ensure_ascii=False).encode()
        split = event.index(separator.encode()) + 1
        calls = []

        def chunks():
            # Split both the UTF-8 separator and the CRLF across reads.
            yield event[:split]
            yield event[split:] + b"\r"
            yield b'\n{"type":"stderr","text":"warn"}\n'
            assert calls == [text]  # callbacks must not wait for EOF
            yield b'{"type":"result","text":"done","is_main_result":true}'

        def handler(request: httpx.Request) -> httpx.Response:
            return httpx.Response(200, content=chunks())

        with httpx.Client(transport=httpx.MockTransport(handler)) as client:
            sb._client = client
            execution = sb.run_code("print(x)", on_stdout=lambda m: calls.append(m.text))

        assert execution.logs.stdout == [text]
        assert execution.logs.stderr == ["warn"]
        assert execution.text == "done"


# ── _parse_line (ndjson stream) ───────────────────────────────────────────────

class TestParseStream:
    def test_parses_result(self):
        ex = Execution()
        _parse_line(ex, '{"type":"result","text":"2","is_main_result":true}')
        assert ex.text == "2"

    def test_parses_e2b_result_fields(self):
        ex = Execution()
        _parse_line(
            ex,
            '{"type":"result","json":{"a":1},"data":{"b":2},"chart":{"type":"bar"},"is_main_result":true}',
        )
        result = ex.results[0]
        assert result.json == {"a": 1}
        assert result.json_data == {"a": 1}
        assert result.data == {"b": 2}
        assert result.chart == {"type": "bar"}

    def test_parses_stdout(self):
        ex = Execution()
        _parse_line(ex, '{"type":"stdout","text":"hello\\n","timestamp":"t1"}')
        assert ex.logs.stdout == ["hello\n"]

    def test_parses_stderr(self):
        ex = Execution()
        _parse_line(ex, '{"type":"stderr","text":"warn\\n","timestamp":"t1"}')
        assert ex.logs.stderr == ["warn\n"]

    def test_parses_error(self):
        ex = Execution()
        _parse_line(ex, '{"type":"error","name":"ValueError","value":"bad","traceback":["l1"]}')
        assert ex.error.name == "ValueError"

    def test_parses_execution_count(self):
        ex = Execution()
        _parse_line(ex, '{"type":"number_of_executions","execution_count":5}')
        assert ex.execution_count == 5

    def test_ignores_bad_json(self):
        ex = Execution()
        _parse_line(ex, "not json at all")
        assert ex.results == []

    @pytest.mark.parametrize("line", ["null", "42", '"hello"', "[1, 2]", "true"])
    def test_ignores_non_object_json(self, line):
        ex = Execution()
        _parse_line(ex, line)
        _parse_line(ex, '{"type":"stdout","text":"after\\n"}')
        assert ex.results == []
        assert ex.error is None
        assert ex.logs.stdout == ["after\n"]

    def test_run_code_keeps_output_after_non_object_line(self):
        body = b'null\n{"type":"stdout","text":"after\\n"}\n'
        transport = httpx.MockTransport(lambda request: httpx.Response(200, content=body))
        sb = make_sandbox()
        sb._client = httpx.Client(transport=transport)
        execution = sb.run_code("print('after')")
        assert execution.logs.stdout == ["after\n"]

    def test_ignores_empty_line(self):
        ex = Execution()
        _parse_line(ex, "")
        assert ex.results == []

    def test_ignores_unknown_type(self):
        ex = Execution()
        _parse_line(ex, '{"type":"unknown_event","data":"x"}')
        assert ex.results == []

    def test_stdout_callback(self):
        ex, calls = Execution(), []
        _parse_line(ex, '{"type":"stdout","text":"hi\\n"}',
                    on_stdout=lambda m: calls.append((m.line, m.text, m.error)))
        assert calls == [("hi\n", "hi\n", False)]

    def test_stderr_callback(self):
        ex, calls = Execution(), []
        _parse_line(ex, '{"type":"stderr","text":"warn\\n"}',
                    on_stderr=lambda m: calls.append((m.line, m.text, m.error, m.is_stderr)))
        assert calls == [("warn\n", "warn\n", True, True)]

    def test_result_callback(self):
        ex, calls = Execution(), []
        _parse_line(ex, '{"type":"result","text":"42","is_main_result":true}',
                    on_result=lambda r: calls.append(r.text))
        assert calls == ["42"]

    def test_error_callback(self):
        ex, calls = Execution(), []
        _parse_line(ex, '{"type":"error","name":"Err","value":"v","traceback":[]}',
                    on_error=lambda e: calls.append(e.name))
        assert calls == ["Err"]

    def test_multiple_stdout_lines(self):
        ex = Execution()
        for i in range(3):
            _parse_line(ex, f'{{"type":"stdout","text":"line{i}\\n"}}')
        assert len(ex.logs.stdout) == 3

    def test_multiple_results_last_main(self):
        ex = Execution()
        _parse_line(ex, '{"type":"result","text":"a","is_main_result":false}')
        _parse_line(ex, '{"type":"result","text":"b","is_main_result":true}')
        assert ex.text == "b"
        assert len(ex.results) == 2


# ── Config ────────────────────────────────────────────────────────────────────

class TestConfig:
    def test_defaults(self, monkeypatch):
        for k in ("CUBE_API_URL", "CUBE_TEMPLATE_ID", "CUBE_PROXY_NODE_IP",
                  "CUBE_PROXY_PORT_HTTP", "CUBE_PROXY_SCHEME", "CUBE_SANDBOX_DOMAIN"):
            monkeypatch.delenv(k, raising=False)
        cfg = Config()
        assert cfg.api_url == "http://127.0.0.1:3000"
        assert cfg.proxy_port == 80
        assert cfg.proxy_scheme == "http"
        assert cfg.sandbox_domain == "cube.app"
        assert cfg.template_id is None
        assert cfg.proxy_node_ip is None

    def test_trailing_slash_stripped(self):
        cfg = Config(api_url="http://localhost:3000/")
        assert cfg.api_url == "http://localhost:3000"

    def test_env_override(self, monkeypatch):
        monkeypatch.setenv("CUBE_API_URL",         "http://1.2.3.4:3000")
        monkeypatch.setenv("CUBE_TEMPLATE_ID",     "tpl-env")
        monkeypatch.setenv("CUBE_PROXY_NODE_IP",   "1.2.3.4")
        monkeypatch.setenv("CUBE_PROXY_PORT_HTTP", "9090")
        monkeypatch.setenv("CUBE_PROXY_SCHEME",    "https")
        monkeypatch.setenv("CUBE_SANDBOX_DOMAIN",  "mybox.io")
        cfg = Config()
        assert cfg.api_url        == "http://1.2.3.4:3000"
        assert cfg.template_id    == "tpl-env"
        assert cfg.proxy_node_ip  == "1.2.3.4"
        assert cfg.proxy_port     == 9090
        assert cfg.proxy_scheme   == "https"
        assert cfg.sandbox_domain == "mybox.io"

    def test_proxy_scheme_normalization(self, monkeypatch):
        monkeypatch.delenv("CUBE_PROXY_SCHEME", raising=False)
        monkeypatch.delenv("CUBE_PROXY_PORT_HTTP", raising=False)

        assert Config(proxy_scheme="HTTPS").proxy_scheme == "https"
        assert Config(proxy_scheme=" http ").proxy_scheme == "http"
        # Port 443 defaults to https; other ports default to http.
        assert Config(proxy_port=443).proxy_scheme == "https"
        assert Config(proxy_port=8443).proxy_scheme == "http"
        # Explicit scheme wins over port-based fallback.
        assert Config(proxy_scheme="http", proxy_port=443).proxy_scheme == "http"
        assert Config(proxy_scheme="https", proxy_port=80).proxy_scheme == "https"
        # Unrecognized or empty values fall back by port.
        assert Config(proxy_scheme="ftp").proxy_scheme == "http"
        assert Config(proxy_scheme="ftp", proxy_port=443).proxy_scheme == "https"
        assert Config(proxy_scheme="   ", proxy_port=443).proxy_scheme == "https"
        assert Config(proxy_scheme=None, proxy_port=443).proxy_scheme == "https"  # type: ignore[arg-type]

        monkeypatch.setenv("CUBE_PROXY_PORT_HTTP", "443")
        assert Config().proxy_scheme == "https"
        monkeypatch.setenv("CUBE_PROXY_SCHEME", "http")
        assert Config().proxy_scheme == "http"

        assert "proxy_scheme='https'" in repr(Config(proxy_scheme="https"))


# ── Commands submodule ────────────────────────────────────────────────────────

class TestCommands:
    def test_run_success(self):
        sb = make_sandbox()
        seen = {}

        def handler(request: httpx.Request) -> httpx.Response:
            seen["method"] = request.method
            seen["host"] = request.url.host
            seen["path"] = request.url.path
            seen["headers"] = request.headers
            seen["payload"] = decode_connect_payload(request.content)
            stdout = base64.b64encode(b"hello\nworld\n").decode()
            body = b"".join(
                [
                    connect_envelope(0, '{"event":{"start":{"pid":123}}}'),
                    connect_envelope(0, json.dumps({"event": {"data": {"stdout": stdout}}})),
                    connect_envelope(0, '{"event":{"end":{"exitCode":0,"exited":true}}}'),
                    connect_envelope(0x02, "{}"),
                ]
            )
            return httpx.Response(200, stream=httpx.ByteStream(body))

        client = httpx.Client(transport=httpx.MockTransport(handler))
        with patch.object(sb, "_build_data_client", return_value=client):
            result = sb.commands.run("echo hello", cwd="/work", env={"A": "B"})

        assert result.stdout == "hello\nworld\n"
        assert result.exit_code == 0
        assert seen["method"] == "POST"
        assert seen["host"] == f"49983-{SANDBOX_ID}.{DOMAIN}"
        assert seen["path"] == "/process.Process/Start"
        assert seen["headers"]["content-type"] == "application/connect+json"
        assert seen["headers"]["connect-protocol-version"] == "1"
        assert seen["headers"]["connect-content-encoding"] == "identity"
        assert seen["headers"]["authorization"] == "Basic cm9vdDo="
        assert seen["payload"]["process"]["cmd"] == "/bin/bash"
        assert seen["payload"]["process"]["cwd"] == "/work"
        assert seen["payload"]["process"]["envs"] == {"A": "B"}
        assert seen["payload"]["process"]["args"] == ["-l", "-c", "echo hello"]

    def test_run_defaults_cwd_to_empty(self):
        sb = make_sandbox()
        seen = {}

        def handler(request: httpx.Request) -> httpx.Response:
            seen["payload"] = decode_connect_payload(request.content)
            body = b"".join(
                [
                    connect_envelope(0, '{"event":{"end":{"exitCode":0,"exited":true}}}'),
                    connect_envelope(0x02, "{}"),
                ]
            )
            return httpx.Response(200, stream=httpx.ByteStream(body))

        client = httpx.Client(transport=httpx.MockTransport(handler))
        with patch.object(sb, "_build_data_client", return_value=client):
            result = sb.commands.run("pwd", user="nobody")

        assert result.exit_code == 0
        assert seen["payload"]["process"]["cwd"] == ""

    # envd reads Connect-Timeout-Ms as a hard wall-clock deadline, so a
    # non-positive one has already passed and the request is never answered.
    # Both values below arrive in ordinary use: 0 is how the e2b SDK spells
    # "no deadline", and NEVER_TIMEOUT is how this one does.
    #
    # The client-side deadline is asserted as well as the header. httpx reads
    # the same number, and only None disables it there -- 0 times out every
    # socket operation at once and -1 is rejected -- so forwarding the raw
    # value would trade the hang for an immediate failure. MockTransport
    # enforces no timeouts at all, which is why what was passed is inspected
    # rather than its effect.
    @pytest.mark.parametrize("timeout", [0, NEVER_TIMEOUT])
    def test_run_omits_non_positive_timeout_header(self, timeout):
        sb = make_sandbox()
        seen = {}

        def handler(request: httpx.Request) -> httpx.Response:
            seen["headers"] = request.headers
            body = b"".join(
                [
                    connect_envelope(0, '{"event":{"end":{"exitCode":0,"exited":true}}}'),
                    connect_envelope(0x02, "{}"),
                ]
            )
            return httpx.Response(200, stream=httpx.ByteStream(body))

        client = _recording_client(httpx.MockTransport(handler), seen)
        with patch.object(sb, "_build_data_client", return_value=client):
            result = sb.commands.run("echo hi", timeout=timeout)

        assert result.exit_code == 0
        assert "connect-timeout-ms" not in seen["headers"]
        assert seen["timeout"] is None

    def test_run_sends_positive_timeout_header(self):
        sb = make_sandbox()
        seen = {}

        def handler(request: httpx.Request) -> httpx.Response:
            seen["headers"] = request.headers
            body = b"".join(
                [
                    connect_envelope(0, '{"event":{"end":{"exitCode":0,"exited":true}}}'),
                    connect_envelope(0x02, "{}"),
                ]
            )
            return httpx.Response(200, stream=httpx.ByteStream(body))

        client = _recording_client(httpx.MockTransport(handler), seen)
        with patch.object(sb, "_build_data_client", return_value=client):
            result = sb.commands.run("echo hi", timeout=30)

        assert result.exit_code == 0
        assert seen["headers"]["connect-timeout-ms"] == "30000"
        assert seen["timeout"] == 30

    def test_run_stderr_event(self):
        sb = make_sandbox()

        def handler(request: httpx.Request) -> httpx.Response:
            stderr = base64.b64encode(b"warn\nerror\n").decode()
            body = b"".join(
                [
                    connect_envelope(0, '{"event":{"start":{"pid":123}}}'),
                    connect_envelope(0, json.dumps({"event": {"data": {"stderr": stderr}}})),
                    connect_envelope(0, '{"event":{"end":{"exitCode":0,"exited":true}}}'),
                    connect_envelope(0x02, "{}"),
                ]
            )
            return httpx.Response(200, stream=httpx.ByteStream(body))

        client = httpx.Client(transport=httpx.MockTransport(handler))
        with patch.object(sb, "_build_data_client", return_value=client):
            result = sb.commands.run("echo warn >&2")

        assert result.stdout == ""
        assert result.stderr == "warn\nerror\n"
        assert result.exit_code == 0

    @pytest.mark.parametrize("stream", ["stdout", "stderr"])
    def test_run_preserves_utf8_split_across_data_events(self, stream):
        sb = make_sandbox()
        output = b"a" * 32767 + "\u4e2d".encode("utf-8")
        chunks = (output[:32768], output[32768:])

        def handler(request: httpx.Request) -> httpx.Response:
            body = b"".join(
                [
                    connect_envelope(
                        0,
                        json.dumps({"event": {"data": {
                            stream: base64.b64encode(chunk).decode(),
                        }}}),
                    )
                    for chunk in chunks
                ]
                + [
                    connect_envelope(0, '{"event":{"end":{"exitCode":0,"exited":true}}}'),
                    connect_envelope(0x02, "{}"),
                ]
            )
            return httpx.Response(200, stream=httpx.ByteStream(body))

        client = httpx.Client(transport=httpx.MockTransport(handler))
        with patch.object(sb, "_build_data_client", return_value=client):
            result = sb.commands.run("printf data")

        assert getattr(result, stream) == "a" * 32767 + "\u4e2d"
        assert "\ufffd" not in getattr(result, stream)

    def test_run_replaces_invalid_utf8(self):
        sb = make_sandbox()
        stdout = base64.b64encode(b"ok\xff\xfe").decode()
        stderr = base64.b64encode(b"\xe4\xb8").decode()

        def handler(request: httpx.Request) -> httpx.Response:
            body = b"".join(
                [
                    connect_envelope(
                        0,
                        json.dumps({"event": {"data": {
                            "stdout": stdout,
                            "stderr": stderr,
                        }}}),
                    ),
                    connect_envelope(0, '{"event":{"end":{"exitCode":0,"exited":true}}}'),
                    connect_envelope(0x02, "{}"),
                ]
            )
            return httpx.Response(200, stream=httpx.ByteStream(body))

        client = httpx.Client(transport=httpx.MockTransport(handler))
        with patch.object(sb, "_build_data_client", return_value=client):
            result = sb.commands.run("printf data")

        assert result.stdout == "ok\ufffd\ufffd"
        assert result.stderr == "\ufffd"

    def test_run_exit_code_nonzero(self):
        sb = make_sandbox()

        def handler(request: httpx.Request) -> httpx.Response:
            body = b"".join(
                [
                    connect_envelope(0, '{"event":{"start":{"pid":123}}}'),
                    connect_envelope(0, '{"event":{"end":{"exitCode":1,"exited":true}}}'),
                    connect_envelope(0x02, "{}"),
                ]
            )
            return httpx.Response(200, stream=httpx.ByteStream(body))

        client = httpx.Client(transport=httpx.MockTransport(handler))
        with patch.object(sb, "_build_data_client", return_value=client):
            result = sb.commands.run("false")
        assert result.exit_code == 1

    def test_run_exit_code_from_status_string(self):
        sb = make_sandbox()

        def handler(request: httpx.Request) -> httpx.Response:
            body = b"".join(
                [
                    connect_envelope(0, '{"event":{"start":{"pid":123}}}'),
                    connect_envelope(0, '{"event":{"end":{"exited":true,"status":"exit status 7"}}}'),
                    connect_envelope(0x02, "{}"),
                ]
            )
            return httpx.Response(200, stream=httpx.ByteStream(body))

        client = httpx.Client(transport=httpx.MockTransport(handler))
        with patch.object(sb, "_build_data_client", return_value=client):
            result = sb.commands.run("false")
        assert result.exit_code == 7

    def test_run_exit_code_from_signal_status(self):
        sb = make_sandbox()

        def handler(request: httpx.Request) -> httpx.Response:
            body = b"".join(
                [
                    connect_envelope(0, '{"event":{"start":{"pid":123}}}'),
                    connect_envelope(
                        0,
                        '{"event":{"end":{"exited":false,"status":"signal 9 (SIGKILL)"}}}',
                    ),
                    connect_envelope(0x02, "{}"),
                ]
            )
            return httpx.Response(200, stream=httpx.ByteStream(body))

        client = httpx.Client(transport=httpx.MockTransport(handler))
        with patch.object(sb, "_build_data_client", return_value=client):
            result = sb.commands.run("kill")
        assert result.exit_code == 137

    def test_run_timeout_forwarded(self):
        sb = make_sandbox()
        seen = {}

        def handler(request: httpx.Request) -> httpx.Response:
            seen["headers"] = request.headers
            body = b"".join(
                [
                    connect_envelope(0, '{"event":{"start":{"pid":123}}}'),
                    connect_envelope(0, '{"event":{"end":{"exitCode":0,"exited":true}}}'),
                    connect_envelope(0x02, "{}"),
                ]
            )
            return httpx.Response(200, stream=httpx.ByteStream(body))

        client = httpx.Client(transport=httpx.MockTransport(handler))
        with patch.object(sb, "_build_data_client", return_value=client):
            sb.commands.run("sleep 1", timeout=5.0)
        assert seen["headers"]["connect-timeout-ms"] == "5000"

    def test_run_http_error_includes_response_body(self):
        sb = make_sandbox()

        def handler(request: httpx.Request) -> httpx.Response:
            return httpx.Response(400, json={"message": "sandbox is not ready"})

        client = httpx.Client(transport=httpx.MockTransport(handler))
        with patch.object(sb, "_build_data_client", return_value=client):
            with pytest.raises(RuntimeError, match="HTTP 400: sandbox is not ready"):
                sb.commands.run("echo hello")

    def test_commands_property(self):
        assert isinstance(make_sandbox().commands, Commands)

    def test_command_result_fields(self):
        r = CommandResult(stdout="out", stderr="err", exit_code=0)
        assert r.stdout == "out"
        assert r.stderr == "err"
        assert r.exit_code == 0


# ── Filesystem submodule ──────────────────────────────────────────────────────

class TestFilesystem:
    def test_read_success(self):
        sb = make_sandbox()
        seen = {}

        def handler(request: httpx.Request) -> httpx.Response:
            seen["method"] = request.method
            seen["host"] = request.url.host
            seen["path"] = request.url.path
            seen["query_path"] = request.url.params.get("path")
            seen["query_user"] = request.url.params.get("username")
            return httpx.Response(200, text="file content")

        client = httpx.Client(transport=httpx.MockTransport(handler))
        with patch.object(sb, "_build_data_client", return_value=client):
            content = sb.files.read("/tmp/foo.txt")
        assert content == "file content"
        assert seen["method"] == "GET"
        assert seen["host"] == f"49983-{SANDBOX_ID}.{DOMAIN}"
        assert seen["path"] == "/files"
        assert seen["query_path"] == "/tmp/foo.txt"
        assert seen["query_user"] == "root"

    def test_read_empty_when_no_text(self):
        sb = make_sandbox()

        def handler(request: httpx.Request) -> httpx.Response:
            return httpx.Response(200, text="")

        client = httpx.Client(transport=httpx.MockTransport(handler))
        with patch.object(sb, "_build_data_client", return_value=client):
            content = sb.files.read("/tmp/empty.txt")
        assert content == ""

    def test_read_raises_on_error(self):
        sb = make_sandbox()

        def handler(request: httpx.Request) -> httpx.Response:
            return httpx.Response(404, json={"message": "No such file or directory"})

        client = httpx.Client(transport=httpx.MockTransport(handler))
        with patch.object(sb, "_build_data_client", return_value=client):
            with pytest.raises(IOError, match="Failed to read"):
                sb.files.read("/tmp/missing.txt")

    def test_read_bytes_preserves_binary(self):
        # PNG magic: format="bytes" keeps 0x89; text would turn it into U+FFFD.
        png = bytes([0x89, 0x50, 0x4E, 0x47])
        sb = make_sandbox()

        def handler(request: httpx.Request) -> httpx.Response:
            return httpx.Response(200, content=png)

        client = httpx.Client(transport=httpx.MockTransport(handler))
        with patch.object(sb, "_build_data_client", return_value=client):
            got = sb.files.read("/tmp/x.png", format="bytes")
        assert isinstance(got, bytearray)
        assert bytes(got) == png

    def test_read_stream_yields_bytes(self):
        png = bytes([0x89, 0x50, 0x4E, 0x47])
        sb = make_sandbox()

        def handler(request: httpx.Request) -> httpx.Response:
            return httpx.Response(200, content=png)

        client = httpx.Client(transport=httpx.MockTransport(handler))
        with patch.object(sb, "_build_data_client", return_value=client):
            chunks = list(sb.files.read("/tmp/x.png", format="stream"))
        assert b"".join(chunks) == png

    def test_read_empty_content_length_zero(self):
        sb = make_sandbox()

        def handler(request: httpx.Request) -> httpx.Response:
            return httpx.Response(200, content=b"", headers={"content-length": "0"})

        client = httpx.Client(transport=httpx.MockTransport(handler))
        with patch.object(sb, "_build_data_client", return_value=client):
            assert sb.files.read("/tmp/empty", format="text") == ""
            assert sb.files.read("/tmp/empty", format="bytes") == bytearray()
            assert list(sb.files.read("/tmp/empty", format="stream")) == []

    def test_write_uses_envd_file_api(self):
        sb = make_sandbox()
        seen = {}

        def handler(request: httpx.Request) -> httpx.Response:
            seen["method"] = request.method
            seen["host"] = request.url.host
            seen["path"] = request.url.path
            seen["query_path"] = request.url.params.get("path")
            seen["query_user"] = request.url.params.get("username")
            seen["content_type"] = request.headers.get("content-type")
            seen["body"] = request.content
            return httpx.Response(200, json=[{"path": "/tmp/foo.txt"}])

        client = httpx.Client(transport=httpx.MockTransport(handler))
        with patch.object(sb, "_build_data_client", return_value=client):
            sb.files.write("/tmp/foo.txt", "file content")

        assert seen["method"] == "POST"
        assert seen["host"] == f"49983-{SANDBOX_ID}.{DOMAIN}"
        assert seen["path"] == "/files"
        assert seen["query_path"] == "/tmp/foo.txt"
        assert seen["query_user"] == "root"
        assert seen["content_type"] == "application/octet-stream"
        assert seen["body"] == b"file content"

    def test_write_falls_back_to_multipart_for_old_envd(self):
        sb = make_sandbox()
        seen = {"calls": 0}

        def handler(request: httpx.Request) -> httpx.Response:
            seen["calls"] += 1
            if seen["calls"] == 1:
                return httpx.Response(
                    415,
                    text="unsupported media type",
                )
            seen["content_type"] = request.headers.get("content-type")
            seen["body"] = request.content
            return httpx.Response(200, json=[{"path": "/tmp/foo.txt"}])

        client = httpx.Client(transport=httpx.MockTransport(handler))
        with patch.object(sb, "_build_data_client", return_value=client):
            sb.files.write("/tmp/foo.txt", "file content", user="root")

        assert seen["calls"] == 2
        assert "multipart/form-data" in seen["content_type"]
        assert b"file content" in seen["body"]

    def test_list_success(self):
        sb = make_sandbox()
        seen = {}

        def handler(request: httpx.Request) -> httpx.Response:
            seen["method"] = request.method
            seen["host"] = request.url.host
            seen["path"] = request.url.path
            seen["content_type"] = request.headers.get("content-type")
            seen["body"] = json.loads(request.content)
            return httpx.Response(200, json={
                "entries": [
                    {"name": "a.txt", "type": "FILE_TYPE_FILE", "path": "/tmp/a.txt",
                     "size": "10", "permissions": "-rw-r--r--"},
                    {"name": "sub", "type": "FILE_TYPE_DIRECTORY", "path": "/tmp/sub",
                     "size": "0", "permissions": "drwxr-xr-x"},
                ]
            })

        client = httpx.Client(transport=httpx.MockTransport(handler))
        with patch.object(sb, "_build_data_client", return_value=client):
            entries = sb.files.list("/tmp")
        assert seen["method"] == "POST"
        assert seen["host"] == f"49983-{SANDBOX_ID}.{DOMAIN}"
        assert seen["path"] == "/filesystem.Filesystem/ListDir"
        assert seen["content_type"] == "application/json"
        assert seen["body"] == {"path": "/tmp"}
        assert len(entries) == 2
        assert entries[0]["name"] == "a.txt"
        assert entries[1]["type"] == "FILE_TYPE_DIRECTORY"

    def test_list_returns_empty_for_empty_dir(self):
        sb = make_sandbox()

        def handler(request: httpx.Request) -> httpx.Response:
            return httpx.Response(200, json={})

        client = httpx.Client(transport=httpx.MockTransport(handler))
        with patch.object(sb, "_build_data_client", return_value=client):
            entries = sb.files.list("/empty")
        assert entries == []

    def test_list_includes_user_when_provided(self):
        sb = make_sandbox()
        seen = {}

        def handler(request: httpx.Request) -> httpx.Response:
            seen["body"] = json.loads(request.content)
            seen["authorization"] = request.headers.get("authorization")
            return httpx.Response(200, json={"entries": []})

        client = httpx.Client(transport=httpx.MockTransport(handler))
        with patch.object(sb, "_build_data_client", return_value=client):
            sb.files.list("/tmp", user="nobody")

        assert seen["body"] == {"path": "/tmp"}
        assert seen["authorization"] == "Basic bm9ib2R5Og=="

    def test_stat_success(self):
        sb = make_sandbox()
        seen = {}

        def handler(request: httpx.Request) -> httpx.Response:
            seen["body"] = json.loads(request.content)
            return httpx.Response(200, json={
                "entry": {"name": "hello.txt", "type": "FILE_TYPE_FILE",
                          "path": "/tmp/hello.txt", "size": "30"}
            })

        client = httpx.Client(transport=httpx.MockTransport(handler))
        with patch.object(sb, "_build_data_client", return_value=client):
            entry = sb.files.stat("/tmp/hello.txt")
        assert seen["body"] == {"path": "/tmp/hello.txt"}
        assert entry["name"] == "hello.txt"
        assert entry["size"] == "30"

    def test_stat_includes_user_when_provided(self):
        sb = make_sandbox()
        seen = {}

        def handler(request: httpx.Request) -> httpx.Response:
            seen["body"] = json.loads(request.content)
            seen["authorization"] = request.headers.get("authorization")
            return httpx.Response(200, json={
                "entry": {"name": "hello.txt", "type": "FILE_TYPE_FILE", "path": "/tmp/hello.txt", "size": "30"}
            })

        client = httpx.Client(transport=httpx.MockTransport(handler))
        with patch.object(sb, "_build_data_client", return_value=client):
            entry = sb.files.stat("/tmp/hello.txt", user="nobody")

        assert seen["body"] == {"path": "/tmp/hello.txt"}
        assert seen["authorization"] == "Basic bm9ib2R5Og=="
        assert entry["name"] == "hello.txt"

    def test_exists_returns_true(self):
        sb = make_sandbox()

        def handler(request: httpx.Request) -> httpx.Response:
            return httpx.Response(200, json={
                "entry": {"name": "f.txt", "type": "FILE_TYPE_FILE", "path": "/tmp/f.txt"}
            })

        client = httpx.Client(transport=httpx.MockTransport(handler))
        with patch.object(sb, "_build_data_client", return_value=client):
            assert sb.files.exists("/tmp/f.txt") is True

    def test_exists_includes_user_when_provided(self):
        sb = make_sandbox()
        seen = {}

        def handler(request: httpx.Request) -> httpx.Response:
            seen["body"] = json.loads(request.content)
            seen["authorization"] = request.headers.get("authorization")
            return httpx.Response(200, json={
                "entry": {"name": "f.txt", "type": "FILE_TYPE_FILE", "path": "/tmp/f.txt"}
            })

        client = httpx.Client(transport=httpx.MockTransport(handler))
        with patch.object(sb, "_build_data_client", return_value=client):
            assert sb.files.exists("/tmp/f.txt", user="nobody") is True

        assert seen["body"] == {"path": "/tmp/f.txt"}
        assert seen["authorization"] == "Basic bm9ib2R5Og=="

    def test_exists_returns_false_on_404(self):
        sb = make_sandbox()

        def handler(request: httpx.Request) -> httpx.Response:
            return httpx.Response(404, json={
                "code": "not_found", "message": "file not found: /tmp/missing.txt"
            })

        client = httpx.Client(transport=httpx.MockTransport(handler))
        with patch.object(sb, "_build_data_client", return_value=client):
            assert sb.files.exists("/tmp/missing.txt") is False

    def test_exists_raises_on_proxy_sandbox_not_found(self):
        sb = make_sandbox()

        def handler(request: httpx.Request) -> httpx.Response:
            return httpx.Response(502, json={
                "sandboxId": "sb-test", "message": "The sandbox was not found", "code": 502,
            })

        client = httpx.Client(transport=httpx.MockTransport(handler))
        with patch.object(sb, "_build_data_client", return_value=client):
            with pytest.raises(SandboxNotFoundError, match="The sandbox was not found"):
                sb.files.exists("/tmp/f.txt")

    def test_exists_raises_on_404_without_envd_code(self):
        sb = make_sandbox()

        def handler(request: httpx.Request) -> httpx.Response:
            return httpx.Response(404, json={"error": "not found"})

        client = httpx.Client(transport=httpx.MockTransport(handler))
        with patch.object(sb, "_build_data_client", return_value=client):
            with pytest.raises(IOError, match="Filesystem Stat failed"):
                sb.files.exists("/tmp/f.txt")

    def test_remove_success(self):
        sb = make_sandbox()
        seen = {}

        def handler(request: httpx.Request) -> httpx.Response:
            seen["body"] = json.loads(request.content)
            seen["path"] = request.url.path
            return httpx.Response(200, json={})

        client = httpx.Client(transport=httpx.MockTransport(handler))
        with patch.object(sb, "_build_data_client", return_value=client):
            sb.files.remove("/tmp/old.txt")
        assert seen["path"] == "/filesystem.Filesystem/Remove"
        assert seen["body"] == {"path": "/tmp/old.txt"}

    def test_remove_includes_user_when_provided(self):
        sb = make_sandbox()
        seen = {}

        def handler(request: httpx.Request) -> httpx.Response:
            seen["body"] = json.loads(request.content)
            seen["authorization"] = request.headers.get("authorization")
            return httpx.Response(200, json={})

        client = httpx.Client(transport=httpx.MockTransport(handler))
        with patch.object(sb, "_build_data_client", return_value=client):
            sb.files.remove("/tmp/old.txt", user="nobody")

        assert seen["body"] == {"path": "/tmp/old.txt"}
        assert seen["authorization"] == "Basic bm9ib2R5Og=="

    def test_rename_success(self):
        sb = make_sandbox()
        seen = {}

        def handler(request: httpx.Request) -> httpx.Response:
            seen["body"] = json.loads(request.content)
            return httpx.Response(200, json={
                "entry": {"name": "new.txt", "type": "FILE_TYPE_FILE",
                          "path": "/tmp/new.txt"}
            })

        client = httpx.Client(transport=httpx.MockTransport(handler))
        with patch.object(sb, "_build_data_client", return_value=client):
            entry = sb.files.rename("/tmp/old.txt", "/tmp/new.txt")
        assert seen["body"] == {"source": "/tmp/old.txt", "destination": "/tmp/new.txt"}
        assert entry["name"] == "new.txt"

    def test_rename_includes_user_when_provided(self):
        sb = make_sandbox()
        seen = {}

        def handler(request: httpx.Request) -> httpx.Response:
            seen["body"] = json.loads(request.content)
            seen["authorization"] = request.headers.get("authorization")
            return httpx.Response(200, json={
                "entry": {"name": "new.txt", "type": "FILE_TYPE_FILE", "path": "/tmp/new.txt"}
            })

        client = httpx.Client(transport=httpx.MockTransport(handler))
        with patch.object(sb, "_build_data_client", return_value=client):
            entry = sb.files.rename("/tmp/old.txt", "/tmp/new.txt", user="nobody")

        assert seen["body"] == {"source": "/tmp/old.txt", "destination": "/tmp/new.txt"}
        assert seen["authorization"] == "Basic bm9ib2R5Og=="
        assert entry["name"] == "new.txt"

    def test_make_dir_success(self):
        sb = make_sandbox()
        seen = {}

        def handler(request: httpx.Request) -> httpx.Response:
            seen["body"] = json.loads(request.content)
            return httpx.Response(200, json={
                "entry": {"name": "newdir", "type": "FILE_TYPE_DIRECTORY",
                          "path": "/tmp/newdir"}
            })

        client = httpx.Client(transport=httpx.MockTransport(handler))
        with patch.object(sb, "_build_data_client", return_value=client):
            entry = sb.files.make_dir("/tmp/newdir")
        assert seen["body"] == {"path": "/tmp/newdir"}
        assert entry["type"] == "FILE_TYPE_DIRECTORY"

    def test_make_dir_includes_user_when_provided(self):
        sb = make_sandbox()
        seen = {}

        def handler(request: httpx.Request) -> httpx.Response:
            seen["body"] = json.loads(request.content)
            seen["authorization"] = request.headers.get("authorization")
            return httpx.Response(200, json={
                "entry": {"name": "newdir", "type": "FILE_TYPE_DIRECTORY", "path": "/tmp/newdir"}
            })

        client = httpx.Client(transport=httpx.MockTransport(handler))
        with patch.object(sb, "_build_data_client", return_value=client):
            entry = sb.files.make_dir("/tmp/newdir", user="nobody")

        assert seen["body"] == {"path": "/tmp/newdir"}
        assert seen["authorization"] == "Basic bm9ib2R5Og=="
        assert entry["type"] == "FILE_TYPE_DIRECTORY"

    def test_write_files_success(self):
        sb = make_sandbox()
        paths = []

        def handler(request: httpx.Request) -> httpx.Response:
            paths.append(request.url.params.get("path"))
            return httpx.Response(200, json=[{"path": request.url.params.get("path")}])

        client = httpx.Client(transport=httpx.MockTransport(handler))
        with patch.object(sb, "_build_data_client", return_value=client):
            n = sb.files.write_files([
                ("/tmp/a.txt", "aaa"),
                ("/tmp/b.txt", b"bbb"),
                ("/tmp/c.txt", "ccc"),
            ])
        assert n == 3
        assert paths == ["/tmp/a.txt", "/tmp/b.txt", "/tmp/c.txt"]

    def test_write_files_stops_on_error(self):
        sb = make_sandbox()
        paths = []

        def handler(request: httpx.Request) -> httpx.Response:
            path = request.url.params["path"]
            paths.append(path)
            if path == "/tmp/b.txt":
                return httpx.Response(500, json={"message": "disk full"})
            return httpx.Response(200, json=[])

        client = httpx.Client(transport=httpx.MockTransport(handler))
        with patch.object(sb, "_build_data_client", return_value=client):
            with pytest.raises(PartialWriteError, match="write_files failed at /tmp/b.txt") as exc:
                sb.files.write_files([
                    ("/tmp/a.txt", "ok"),
                    ("/tmp/b.txt", "fail"),
                    ("/tmp/c.txt", "skip"),
                ])
        assert exc.value.written == 1
        assert isinstance(exc.value.__cause__, OSError)
        assert "disk full" in str(exc.value.__cause__)
        assert paths == ["/tmp/a.txt", "/tmp/b.txt", "/tmp/b.txt"]

    @pytest.mark.parametrize("error_type", [httpx.RemoteProtocolError, httpx.WriteTimeout])
    @pytest.mark.parametrize("multipart", [False, True], ids=["direct", "multipart"])
    @pytest.mark.parametrize("written", [0, 1])
    def test_write_files_stops_on_transport_error(self, error_type, multipart, written):
        sb = make_sandbox()
        files = [("/a", "a"), ("/b", b"b"), ("/c", "c")]
        failed_path = files[written][0]
        error = error_type("upload interrupted")
        uploads = []

        def handler(request: httpx.Request) -> httpx.Response:
            path = request.url.params["path"]
            content_type = request.headers["content-type"].split(";", 1)[0]
            uploads.append((path, content_type))
            if path != failed_path:
                return httpx.Response(200)
            if multipart and content_type == "application/octet-stream":
                return httpx.Response(415)
            raise error

        client = httpx.Client(transport=httpx.MockTransport(handler))
        with patch.object(sb, "_build_data_client", return_value=client):
            with pytest.raises(PartialWriteError, match=failed_path) as exc:
                sb.files.write_files(files)

        assert exc.value.written == written
        assert exc.value.__cause__ is error
        expected = [(path, "application/octet-stream") for path, _ in files[: written + 1]]
        if multipart:
            expected.append((failed_path, "multipart/form-data"))
        assert uploads == expected

    def test_filesystem_rpc_raises_on_error(self):
        sb = make_sandbox()

        def handler(request: httpx.Request) -> httpx.Response:
            return httpx.Response(500, json={"message": "internal error"})

        client = httpx.Client(transport=httpx.MockTransport(handler))
        with patch.object(sb, "_build_data_client", return_value=client):
            with pytest.raises(IOError, match="Filesystem ListDir failed"):
                sb.files.list("/tmp")

    def test_watch_dir_receives_events(self):
        sb = make_sandbox()

        def _connect_frame(flags, payload_str):
            raw = payload_str.encode()
            return struct.pack(">bI", flags, len(raw)) + raw

        stream_data = b"".join([
            _connect_frame(0, '{"start":{}}'),
            _connect_frame(0, '{"filesystem":{"name":"a.txt","type":"EVENT_TYPE_CREATE"}}'),
            _connect_frame(0, '{"filesystem":{"name":"a.txt","type":"EVENT_TYPE_WRITE"}}'),
            _connect_frame(0, '{"filesystem":{"name":"b.txt","type":"EVENT_TYPE_REMOVE"}}'),
        ])

        def handler(request: httpx.Request) -> httpx.Response:
            return httpx.Response(200, stream=httpx.ByteStream(stream_data))

        client = httpx.Client(transport=httpx.MockTransport(handler))
        with patch.object(sb, "_build_data_client", return_value=client):
            with sb.files.watch_dir("/tmp/test") as watcher:
                events = list(watcher)

        assert len(events) == 3
        assert events[0]["name"] == "a.txt"
        assert events[0]["type"] == "EVENT_TYPE_CREATE"
        assert events[1]["type"] == "EVENT_TYPE_WRITE"
        assert events[2]["name"] == "b.txt"
        assert events[2]["type"] == "EVENT_TYPE_REMOVE"

    def test_watch_dir_error_from_server(self):
        sb = make_sandbox()

        def _connect_frame(flags, payload_str):
            raw = payload_str.encode()
            return struct.pack(">bI", flags, len(raw)) + raw

        stream_data = _connect_frame(
            0x02, '{"error":{"code":"not_found","message":"path not found"}}'
        )

        def handler(request: httpx.Request) -> httpx.Response:
            return httpx.Response(200, stream=httpx.ByteStream(stream_data))

        client = httpx.Client(transport=httpx.MockTransport(handler))
        with patch.object(sb, "_build_data_client", return_value=client):
            with sb.files.watch_dir("/nonexistent") as watcher:
                with pytest.raises(IOError, match="path not found"):
                    list(watcher)

    def test_watch_dir_http_error(self):
        sb = make_sandbox()

        def handler(request: httpx.Request) -> httpx.Response:
            return httpx.Response(404, text="not found")

        client = httpx.Client(transport=httpx.MockTransport(handler))
        with patch.object(sb, "_build_data_client", return_value=client):
            with pytest.raises(IOError, match="WatchDir failed"):
                sb.files.watch_dir("/tmp/test")

    def test_files_property(self):
        assert isinstance(make_sandbox().files, Filesystem)


# ── IPOverrideTransport ───────────────────────────────────────────────────────

class TestIPOverrideTransport:
    """IPOverrideTransport must copy request content for all body types."""

    def _handle(self, request: httpx.Request) -> None:
        """Run handle_request and assert the request body was copied successfully
        before the connection attempt fails."""
        from cubesandbox._transport import IPOverrideTransport

        transport = IPOverrideTransport("127.0.0.1", 1)
        with pytest.raises(httpx.ConnectError):
            transport.handle_request(request)

    def test_content_bytes(self):
        """content=bytes (files.write first attempt) must not raise."""
        req = httpx.Request(
            "POST",
            "http://49983-sb-test.cube.app/files",
            params={"path": "/tmp/t.txt", "username": "root"},
            content=b"hello",
        )
        self._handle(req)

    def test_files_multipart(self):
        """files= multipart (files.write fallback) must reach ConnectError."""
        req = httpx.Request(
            "POST",
            "http://49983-sb-test.cube.app/files",
            params={"path": "/tmp/t.txt", "username": "root"},
            files={"file": ("t.txt", b"hello")},
        )
        self._handle(req)

    def test_get_no_body(self):
        """GET (files.read) with no body must reach ConnectError."""
        req = httpx.Request(
            "GET",
            "http://49983-sb-test.cube.app/files",
            params={"path": "/tmp/t.txt", "username": "root"},
        )
        self._handle(req)

    def test_extensions_forwarded(self):
        """request.extensions must survive the rebuild (#2213).

        httpx passes per-request timeouts via extensions["timeout"]; the
        proxied request without them applies no connect/read/write/pool
        timeout, so commands.run(timeout=N) can block forever.
        """
        from cubesandbox._transport import IPOverrideTransport

        timeout = {"timeout": httpx.Timeout(5.0, connect=2.0)}
        req = httpx.Request(
            "POST",
            "http://49983-sb-test.cube.app/files",
            params={"path": "/tmp/t.txt", "username": "root"},
            content=b"hello",
            extensions=dict(timeout),
        )
        transport = IPOverrideTransport("127.0.0.1", 1)
        captured = {}
        with patch.object(
            httpx.HTTPTransport,
            "handle_request",
            lambda self, request: captured.setdefault("req", request),
        ):
            transport.handle_request(req)
        assert captured["req"].extensions["timeout"] == timeout["timeout"]

    def test_https_sets_sni_hostname_and_preserves_host(self):
        from cubesandbox._transport import IPOverrideTransport

        orig_ext = {"timeout": httpx.Timeout(5.0)}
        req = httpx.Request(
            "POST",
            "https://49999-sb-tls.cube.app/execute",
            content=b'{"code":"1+1"}',
            extensions=orig_ext,
        )
        transport = IPOverrideTransport("127.0.0.1", 8443)
        captured: dict[str, httpx.Request] = {}
        with patch.object(
            httpx.HTTPTransport,
            "handle_request",
            lambda self, request: captured.setdefault("req", request),
        ):
            transport.handle_request(req)

        proxied = captured["req"]
        assert proxied.url == httpx.URL("https://127.0.0.1:8443/execute")
        assert proxied.headers["host"] == "49999-sb-tls.cube.app"
        assert proxied.extensions["sni_hostname"] == "49999-sb-tls.cube.app"
        assert proxied.extensions["timeout"] == orig_ext["timeout"]
        # Original request.extensions must not be mutated in place.
        assert "sni_hostname" not in orig_ext

    def test_http_does_not_set_sni_hostname(self):
        from cubesandbox._transport import IPOverrideTransport

        req = httpx.Request("GET", "http://49983-sb-test.cube.app/health")
        transport = IPOverrideTransport("127.0.0.1", 8080)
        captured: dict[str, httpx.Request] = {}
        with patch.object(
            httpx.HTTPTransport,
            "handle_request",
            lambda self, request: captured.setdefault("req", request),
        ):
            transport.handle_request(req)

        proxied = captured["req"]
        assert proxied.url == httpx.URL("http://127.0.0.1:8080/health")
        assert proxied.headers["host"] == "49983-sb-test.cube.app"
        assert "sni_hostname" not in proxied.extensions

    def test_preserves_explicit_sni_hostname(self):
        from cubesandbox._transport import IPOverrideTransport

        req = httpx.Request(
            "GET",
            "https://49999-sb-tls.cube.app/health",
            extensions={"sni_hostname": "override.cube.app"},
        )
        transport = IPOverrideTransport("127.0.0.1", 8443)
        captured: dict[str, httpx.Request] = {}
        with patch.object(
            httpx.HTTPTransport,
            "handle_request",
            lambda self, request: captured.setdefault("req", request),
        ):
            transport.handle_request(req)

        assert captured["req"].extensions["sni_hostname"] == "override.cube.app"

    def test_missing_host_header_filled_from_original_url(self):
        from cubesandbox._transport import IPOverrideTransport

        req = httpx.Request("GET", "https://49983-sb-test.cube.app/health")
        del req.headers["host"]
        transport = IPOverrideTransport("127.0.0.1", 8443)
        captured: dict[str, httpx.Request] = {}
        with patch.object(
            httpx.HTTPTransport,
            "handle_request",
            lambda self, request: captured.setdefault("req", request),
        ):
            transport.handle_request(req)

        assert captured["req"].headers["host"] == "49983-sb-test.cube.app"

    def test_https_real_tls_sni_and_cert_verification(self, tmp_path):
        """Real TLS handshake through IPOverrideTransport sends virtual SNI
        and passes X.509 hostname verification against the virtual host SAN."""
        import shutil
        import ssl
        import subprocess
        from http.server import BaseHTTPRequestHandler, HTTPServer

        from cubesandbox._transport import IPOverrideTransport

        if shutil.which("openssl") is None:
            pytest.skip("openssl binary not available")

        virtual_host = "49999-sb-tls.cube.app"
        key_path = tmp_path / "key.pem"
        cert_path = tmp_path / "cert.pem"
        # Cert SAN names ONLY the virtual host (not 127.0.0.1), so verification
        # succeeds if and only if sni_hostname is forwarded to start_tls.
        subprocess.run(
            [
                "openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes",
                "-keyout", str(key_path), "-out", str(cert_path), "-days", "1",
                "-subj", "/CN=cube-test",
                "-addext", f"subjectAltName=DNS:{virtual_host}",
            ],
            check=True,
            capture_output=True,
        )

        captured: dict[str, str | None] = {"sni": None, "host": None}

        class Handler(BaseHTTPRequestHandler):
            def do_GET(self):
                captured["host"] = self.headers.get("Host")
                self.send_response(200)
                self.send_header("Content-Length", "2")
                self.end_headers()
                self.wfile.write(b"ok")

            def log_message(self, format, *args):  # noqa: A002
                pass

        server = HTTPServer(("127.0.0.1", 0), Handler)
        server_ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        server_ctx.load_cert_chain(certfile=str(cert_path), keyfile=str(key_path))

        def _sni_cb(ssl_sock, server_name, ctx):
            captured["sni"] = server_name

        server_ctx.sni_callback = _sni_cb
        server.socket = server_ctx.wrap_socket(server.socket, server_side=True)
        port = server.server_address[1]

        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            client_ctx = ssl.create_default_context(cafile=str(cert_path))
            transport = IPOverrideTransport("127.0.0.1", port, ssl_context=client_ctx)
            with httpx.Client(transport=transport) as client:
                resp = client.get(f"https://{virtual_host}/health")
            assert resp.status_code == 200
            assert resp.text == "ok"
            assert captured["sni"] == virtual_host
            assert captured["host"] == virtual_host
        finally:
            server.shutdown()
            server.server_close()
            thread.join(timeout=5)


# ── proxy_scheme across all data-plane URLs ───────────────────────────────────

class TestProxySchemeDataPlane:
    """Every data-plane call must honor Config.proxy_scheme (CUBE_PROXY_SCHEME)."""

    @staticmethod
    def _https_sandbox(**cfg_overrides) -> Sandbox:
        cfg = make_config(proxy_scheme="https", **cfg_overrides)
        return Sandbox(dict(SANDBOX_DATA), config=cfg)

    def test_get_mcp_url_uses_proxy_scheme(self, monkeypatch):
        monkeypatch.delenv("CUBE_PROXY_SCHEME", raising=False)
        assert self._https_sandbox().get_mcp_url() == f"https://50005-{SANDBOX_ID}.{DOMAIN}/mcp"
        port443_sb = Sandbox(dict(SANDBOX_DATA), config=make_config(proxy_port=443))
        assert port443_sb.get_mcp_url() == f"https://50005-{SANDBOX_ID}.{DOMAIN}/mcp"
        http_sb = Sandbox(dict(SANDBOX_DATA), config=make_config(proxy_scheme="http", proxy_port=443))
        assert http_sb.get_mcp_url() == f"http://50005-{SANDBOX_ID}.{DOMAIN}/mcp"

    def test_run_code_uses_https(self):
        sb = self._https_sandbox()
        seen: list[str] = []

        def handler(request: httpx.Request) -> httpx.Response:
            seen.append(str(request.url))
            body = b'{"type":"result","text":"2","is_main_result":true}\n'
            return httpx.Response(200, content=body)

        client = httpx.Client(transport=httpx.MockTransport(handler))
        with patch.object(sb, "_build_data_client", return_value=client):
            ex = sb.run_code("1 + 1")

        assert ex.text == "2"
        assert seen == [f"https://49999-{SANDBOX_ID}.{DOMAIN}/execute"]

    def test_is_running_uses_https(self):
        sb = self._https_sandbox()
        seen: list[str] = []

        def handler(request: httpx.Request) -> httpx.Response:
            seen.append(str(request.url))
            return httpx.Response(200)

        client = httpx.Client(transport=httpx.MockTransport(handler))
        with patch.object(sb, "get_info", return_value=SimpleNamespace(state="running")), \
                patch.object(sb, "_build_data_client", return_value=client):
            assert sb.is_running() is True

        assert seen == [f"https://49983-{SANDBOX_ID}.{DOMAIN}/health"]

    def test_commands_run_uses_https(self):
        sb = self._https_sandbox()
        seen: list[str] = []

        def handler(request: httpx.Request) -> httpx.Response:
            seen.append(str(request.url))
            body = b"".join([
                connect_envelope(0, '{"event":{"end":{"exitCode":0,"exited":true}}}'),
                connect_envelope(0x02, "{}"),
            ])
            return httpx.Response(200, stream=httpx.ByteStream(body))

        client = httpx.Client(transport=httpx.MockTransport(handler))
        with patch.object(sb, "_build_data_client", return_value=client):
            res = sb.commands.run("echo hi")

        assert res.exit_code == 0
        assert seen == [f"https://49983-{SANDBOX_ID}.{DOMAIN}/process.Process/Start"]

    def test_filesystem_operations_use_https(self):
        sb = self._https_sandbox()
        seen: list[tuple[str, str]] = []
        write_attempts = {"n": 0}

        def handler(request: httpx.Request) -> httpx.Response:
            seen.append((request.method, f"{request.url.scheme}://{request.url.host}{request.url.path}"))
            if request.url.path == "/filesystem.Filesystem/Stat":
                return httpx.Response(200, json={"entry": {"name": "a"}})
            if request.url.path == "/files" and request.method == "GET":
                return httpx.Response(200, text="hello")
            if request.url.path == "/files" and request.method == "POST":
                write_attempts["n"] += 1
                # Fail first attempt to exercise multipart fallback URL as well.
                return httpx.Response(415 if write_attempts["n"] == 1 else 200)
            if request.url.path == "/filesystem.Filesystem/WatchDir":
                return httpx.Response(200, stream=httpx.ByteStream(connect_envelope(0x02, "{}")))
            raise AssertionError(f"unexpected request: {request.method} {request.url}")

        client = httpx.Client(transport=httpx.MockTransport(handler))
        with patch.object(sb, "_build_data_client", return_value=client):
            assert sb.files.stat("/a") == {"name": "a"}
            assert sb.files.read("/a") == "hello"
            sb.files.write("/a", "hi")
            with sb.files.watch_dir("/tmp") as watcher:
                assert list(watcher) == []

        base = f"https://49983-{SANDBOX_ID}.{DOMAIN}"
        assert seen == [
            ("POST", f"{base}/filesystem.Filesystem/Stat"),
            ("GET", f"{base}/files"),
            ("POST", f"{base}/files"),
            ("POST", f"{base}/files"),
            ("POST", f"{base}/filesystem.Filesystem/WatchDir"),
        ]

    def test_pty_operations_use_https(self):
        from cubesandbox._pty import PtySize

        sb = self._https_sandbox()
        seen: list[str] = []

        def handler(request: httpx.Request) -> httpx.Response:
            seen.append(str(request.url))
            if request.url.path == "/process.Process/Start":
                body = b"".join([
                    connect_envelope(0, '{"event":{"start":{"pid":42}}}'),
                    connect_envelope(0, '{"event":{"end":{"exitCode":0,"exited":true}}}'),
                    connect_envelope(0x02, "{}"),
                ])
                return httpx.Response(200, stream=httpx.ByteStream(body))
            if request.url.path == "/process.Process/SendSignal":
                return httpx.Response(200, json={})
            raise AssertionError(f"unexpected request: {request.url}")

        client = httpx.Client(transport=httpx.MockTransport(handler))
        with patch.object(sb, "_build_data_client", return_value=client):
            handle = sb.pty.create(PtySize(rows=24, cols=80))
            assert handle.pid == 42
            assert handle.wait() == 0
            assert sb.pty.kill(42) is True

        base = f"https://49983-{SANDBOX_ID}.{DOMAIN}"
        assert seen == [
            f"{base}/process.Process/Start",
            f"{base}/process.Process/SendSignal",
        ]

    def test_env_proxy_scheme_flows_through_create_and_connect(self, monkeypatch):
        monkeypatch.setenv("CUBE_PROXY_SCHEME", "https")
        monkeypatch.setenv("CUBE_TEMPLATE_ID", "tpl-test")
        monkeypatch.delenv("CUBE_PROXY_PORT_HTTP", raising=False)

        with patch("cubesandbox.sandbox.requests.Session.post", return_value=mock_response(SANDBOX_DATA)):
            created = Sandbox.create()
            connected = Sandbox.connect(SANDBOX_ID)

        assert created.get_mcp_url() == f"https://50005-{SANDBOX_ID}.{DOMAIN}/mcp"
        assert connected.get_mcp_url() == f"https://50005-{SANDBOX_ID}.{DOMAIN}/mcp"

    def test_mutated_config_proxy_scheme_is_normalized(self, monkeypatch):
        monkeypatch.delenv("CUBE_PROXY_SCHEME", raising=False)
        cfg = make_config(proxy_port=443)
        sb = Sandbox(dict(SANDBOX_DATA), config=cfg)
        cfg.proxy_scheme = "  HTTPS  "
        assert sb.get_mcp_url() == f"https://50005-{SANDBOX_ID}.{DOMAIN}/mcp"
        cfg.proxy_scheme = ""
        assert sb.get_mcp_url() == f"https://50005-{SANDBOX_ID}.{DOMAIN}/mcp"


# ── close / __del__ ───────────────────────────────────────────────────────────

class TestClose:
    def test_close_is_idempotent(self):
        sb = make_sandbox()
        sb.close()
        sb.close()  # should not raise

    def test_del_closes_client(self):
        sb = make_sandbox()
        mock_client = MagicMock()
        sb._client = mock_client
        sb.__del__()
        mock_client.close.assert_called_once()


# ── Sandbox.rollback ──────────────────────────────────────────────────────────


class TestRollback:
    """Tests for ``Sandbox.rollback`` and its connection-reset side effect.

    Background: rolling back restarts the sandbox process, so any
    keep-alive sockets the SDK was holding against jupyter-server (or the
    cube-api control plane) become half-closed. The next ``run_code`` would
    block on a zombie socket. ``rollback`` must drop those pools so the
    next request opens a fresh connection.
    """

    @staticmethod
    def _requests_response(body=None, status: int = 200):
        """Build a duck-typed requests.Response. ``_check_response`` reads
        ``.ok``, ``.status_code``, ``.text`` and ``.json()`` — give it those
        directly via MagicMock instead of the project's httpx-based
        ``mock_response`` helper (which is what makes the other test classes
        in this file fail; orthogonal to rollback)."""
        m = MagicMock()
        m.ok = 200 <= status < 400
        m.status_code = status
        m.text = json.dumps(body) if body is not None else ""
        m.json.return_value = body if body is not None else {}
        return m

    def test_create_snapshot_sends_the_requested_mode(self):
        """`mode` is the whole contract: a request without it is a full
        snapshot, which pauses the sandbox and stores guest memory."""
        sb = make_sandbox()
        body = {"snapshotID": "snap-1", "names": ["snap-1"], "mode": "fs-only"}
        with patch.object(sb._session, "post",
                          return_value=self._requests_response(body)) as post_m:
            info = sb.create_snapshot(mode="fs-only")
        url = post_m.call_args.args[0]
        assert url.endswith(f"/sandboxes/{sb.sandbox_id}/snapshots")
        assert post_m.call_args.kwargs["json"] == {"mode": "fs-only"}
        assert info.snapshot_id == "snap-1"
        assert info.mode == "fs-only"

    @pytest.mark.parametrize("ttl", [0, 60, 9_223_372_036])
    def test_create_snapshot_ttl_round_trip(self, ttl):
        sb = make_sandbox()
        expiry = "2030-01-01T00:00:00Z"
        body = {"snapshotID": "snap-ttl", "expiresAt": expiry}
        with patch.object(sb._session, "post", return_value=self._requests_response(body)) as post_m:
            info = sb.create_snapshot(ttl_seconds=ttl)
        assert post_m.call_args.kwargs["json"] == {"ttlSeconds": ttl}
        assert info.expires_at == expiry

    @pytest.mark.parametrize("ttl", [-1, 1.5, True, 9_223_372_037])
    def test_create_snapshot_rejects_invalid_ttl_before_request(self, ttl):
        sb = make_sandbox()
        with patch.object(sb._session, "post") as post_m:
            with pytest.raises(ValueError):
                sb.create_snapshot(ttl_seconds=ttl)
        post_m.assert_not_called()

    def test_create_snapshot_omits_the_mode_when_not_requested(self):
        """The server default is full; sending nothing keeps old servers happy."""
        sb = make_sandbox()
        body = {"snapshotID": "snap-1", "names": ["snap-1"], "mode": "full"}
        with patch.object(sb._session, "post",
                          return_value=self._requests_response(body)) as post_m:
            info = sb.create_snapshot()
        assert post_m.call_args.kwargs["json"] == {}
        assert info.mode == "full"

    def test_snapshot_info_defaults_to_full_mode(self):
        """An older control plane omits `mode`; the artifact it produced is full."""
        sb = make_sandbox()
        body = {"snapshotID": "snap-1", "names": ["snap-1"]}
        with patch.object(sb._session, "post",
                          return_value=self._requests_response(body)):
            info = sb.create_snapshot()
        assert info.mode == "full"

    def test_rollback_returns_response_body(self):
        sb = make_sandbox()
        body = {"sandboxID": sb.sandbox_id, "snapshotID": "snap-1", "status": "success"}
        with patch.object(sb._session, "post", return_value=self._requests_response(body)):
            assert sb.rollback("snap-1") == body

    def test_rollback_posts_snapshot_id_to_correct_url(self):
        sb = make_sandbox()
        with patch.object(sb._session, "post",
                          return_value=self._requests_response({"status": "success"})) as post_m:
            sb.rollback("snap-xyz")
        url = post_m.call_args.args[0]
        assert url.endswith(f"/sandboxes/{sb.sandbox_id}/rollback")
        assert post_m.call_args.kwargs["json"] == {"snapshotID": "snap-xyz"}

    def test_rollback_not_found_raises(self):
        sb = make_sandbox()
        with patch.object(sb._session, "post",
                          return_value=self._requests_response({"message": "not found"}, status=404)):
            with pytest.raises(SandboxNotFoundError):
                sb.rollback("snap-1")

    def test_rollback_closes_httpx_client_so_run_code_rebuilds(self):
        """After rollback, the cached httpx.Client must be dropped so the next
        run_code() lazily opens a fresh connection (the old one points at a
        torn-down jupyter kernel)."""
        sb = make_sandbox()
        mock_client = MagicMock()
        sb._client = mock_client
        with patch.object(sb._session, "post",
                          return_value=self._requests_response({"status": "success"})):
            sb.rollback("snap-1")
        mock_client.close.assert_called_once()
        assert sb._client is None

    def test_rollback_swallows_client_close_errors(self):
        """_client.close() failing should not fail rollback — the goal is just
        to drop the reference so the next call opens a new client."""
        sb = make_sandbox()
        mock_client = MagicMock()
        mock_client.close.side_effect = RuntimeError("already closed")
        sb._client = mock_client
        with patch.object(sb._session, "post",
                          return_value=self._requests_response({"status": "ok"})):
            sb.rollback("snap-1")  # should not raise
        assert sb._client is None

    def test_rollback_when_client_never_built_is_safe(self):
        """If run_code was never called, _client is None — rollback should
        still reset cleanly without trying to close None."""
        sb = make_sandbox()
        assert sb._client is None
        with patch.object(sb._session, "post",
                          return_value=self._requests_response({"status": "ok"})):
            sb.rollback("snap-1")  # must not raise AttributeError on None.close()

    def test_rollback_rebuilds_session_pool(self):
        """The requests.Session is also pooled and recreated post-rollback so
        intermediate proxies that drop idle conns on rollback don't bite us."""
        sb = make_sandbox()
        old_session = sb._session
        with patch.object(old_session, "post",
                          return_value=self._requests_response({"status": "ok"})):
            sb.rollback("snap-1")
        # New session object, not the same instance.
        assert sb._session is not old_session

    def test_rollback_does_not_reset_until_after_response_check(self):
        """If the rollback request itself fails (e.g. 404), we shouldn't have
        reset connections — the sandbox state didn't change, so the old
        client is still valid."""
        sb = make_sandbox()
        mock_client = MagicMock()
        sb._client = mock_client
        with patch.object(sb._session, "post",
                          return_value=self._requests_response({"message": "not found"}, status=404)):
            with pytest.raises(SandboxNotFoundError):
                sb.rollback("snap-1")
        # _client untouched because rollback didn't actually happen
        mock_client.close.assert_not_called()
        assert sb._client is mock_client


# ── Sandbox.delete_snapshot ───────────────────────────────────────────────────


class TestDeleteSnapshot:
    @staticmethod
    def _delete_response(body=None, status: int = 204):
        m = MagicMock()
        m.ok = 200 <= status < 400
        m.status_code = status
        m.text = json.dumps(body) if body is not None else ""
        m.json.return_value = body if body is not None else {}
        return m

    def test_delete_by_id_returns_true(self):
        with patch("requests.Session.delete", return_value=self._delete_response()) as delete_m:
            assert Sandbox.delete_snapshot("snap-1", config=make_config()) is True
        url = delete_m.call_args.args[0]
        assert url.endswith("/templates/snap-1")
        assert delete_m.call_args.kwargs["params"] == {"snapshot_only": "true"}

    def test_delete_escapes_name_in_url_path(self):
        with patch("requests.Session.delete", return_value=self._delete_response()) as delete_m:
            Sandbox.delete_snapshot("team/app:v1?x#y%41", config=make_config())
        url = delete_m.call_args.args[0]
        assert url.endswith("/templates/team%2Fapp%3Av1%3Fx%23y%2541")

    def test_delete_by_name_returns_true(self):
        with patch("requests.Session.delete", return_value=self._delete_response()):
            assert Sandbox.delete_snapshot("prod", config=make_config()) is True

    def test_delete_missing_returns_false(self):
        resp = self._delete_response({"message": "snapshot missing not found"}, status=404)
        with patch("requests.Session.delete", return_value=resp):
            assert Sandbox.delete_snapshot("missing", config=make_config()) is False

    def test_delete_conflict_raises(self):
        resp = self._delete_response(
            {"message": 'snapshot name "prod" is ambiguous'}, status=409
        )
        with patch("requests.Session.delete", return_value=resp):
            with pytest.raises(ApiError):
                Sandbox.delete_snapshot("prod", config=make_config())


class TestListSnapshots:
    def test_forwards_name_query_param(self):
        cfg = make_config()
        body = [{"snapshotID": "snap-1", "names": ["prod"]}]
        resp = mock_response(body)
        resp.headers = {"x-next-token": ""}
        with patch("requests.Session.get", return_value=resp) as get:
            Sandbox.list_snapshots(name="prod", config=cfg)
        assert get.call_args.kwargs["params"] == {"name": "prod"}

    def test_omits_name_when_not_set(self):
        cfg = make_config()
        resp = mock_response([])
        resp.headers = {}
        with patch("requests.Session.get", return_value=resp) as get:
            Sandbox.list_snapshots(config=cfg)
        assert get.call_args.kwargs["params"] == {}


# ── Sandbox.clone ─────────────────────────────────────────────────────────────


class TestClone:
    """Tests for ``Sandbox.clone(n, *, concurrency)`` (1.6)."""

    @staticmethod
    def _patch_clone_internals(snapshot_id: str = "snap-test"):
        """Return a context-manager-yielding tuple of (snapshot_mock, create_mock,
        delete_mock). Each ``Sandbox.create`` call returns a freshly minted
        Sandbox instance with a unique ``sandboxID``.
        """
        from contextlib import ExitStack
        from itertools import count

        snap_obj = MagicMock()
        snap_obj.snapshot_id = snapshot_id
        counter = count()

        def _make(*_args, **_kwargs):
            n = next(counter)
            return Sandbox({**SANDBOX_DATA, "sandboxID": f"sb-clone-{n:03d}"},
                           config=make_config())

        stack = ExitStack()
        snap_p = stack.enter_context(
            patch.object(Sandbox, "create_snapshot", return_value=snap_obj)
        )
        create_p = stack.enter_context(
            patch.object(Sandbox, "create", side_effect=_make)
        )
        delete_p = stack.enter_context(
            patch.object(Sandbox, "delete_snapshot")
        )
        return stack, snap_p, create_p, delete_p

    # ─── basic / sequential ──────────────────────────────────────────────────

    def test_clone_default_returns_one(self):
        sb = make_sandbox()
        stack, _snap, create_p, delete_p = self._patch_clone_internals()
        with stack:
            result = sb.clone()
            assert len(result) == 1
            assert create_p.call_count == 1
            delete_p.assert_not_called()

            response = MagicMock(ok=True)
            with patch.object(result[0]._session, "delete", return_value=response):
                result[0].kill()
            delete_p.assert_called_once_with("snap-test", config=sb._config)

    def test_clone_n_sequential(self):
        sb = make_sandbox()
        stack, _snap, create_p, _delete = self._patch_clone_internals()
        with stack:
            result = sb.clone(n=5)
        assert len(result) == 5
        assert create_p.call_count == 5

    def test_clone_zero(self):
        """n=0 short-circuits — no create calls, snapshot still cleaned up."""
        sb = make_sandbox()
        stack, _snap, create_p, delete_p = self._patch_clone_internals()
        with stack:
            result = sb.clone(n=0)
        assert result == []
        assert create_p.call_count == 0
        delete_p.assert_called_once()

    def test_clone_uses_snapshot_id_as_template(self):
        sb = make_sandbox()
        stack, _snap, create_p, _delete = self._patch_clone_internals(
            snapshot_id="snap-xyz"
        )
        with stack:
            sb.clone(n=2)
        for call in create_p.call_args_list:
            assert call.kwargs["template"] == "snap-xyz"

    def test_clone_deletes_snapshot_after_last_clone_is_killed(self):
        sb = make_sandbox()
        stack, _snap, _create, delete_p = self._patch_clone_internals(
            snapshot_id="snap-to-clean"
        )
        with stack:
            clones = sb.clone(n=3)
            delete_p.assert_not_called()
            response = MagicMock(ok=True)
            for clone in clones:
                with patch.object(clone._session, "delete", return_value=response):
                    clone.kill()
            delete_p.assert_called_once_with("snap-to-clean", config=sb._config)

    def test_clone_cleanup_is_idempotent_for_repeated_kill(self):
        sb = make_sandbox()
        stack, _snap, _create, delete_p = self._patch_clone_internals()
        with stack:
            clone = sb.clone()[0]
            response = MagicMock(ok=True)
            with patch.object(clone._session, "delete", return_value=response):
                clone.kill()
                clone.kill()
            delete_p.assert_called_once()

    def test_clone_cleanup_is_thread_safe(self):
        from concurrent.futures import ThreadPoolExecutor

        sb = make_sandbox()
        stack, _snap, _create, delete_p = self._patch_clone_internals()
        with stack:
            clones = sb.clone(n=8)
            response = MagicMock(ok=True)
            patches = [
                patch.object(clone._session, "delete", return_value=response)
                for clone in clones
            ]
            for session_patch in patches:
                session_patch.start()
            try:
                with ThreadPoolExecutor(max_workers=8) as pool:
                    list(pool.map(lambda clone: clone.kill(), clones))
            finally:
                for session_patch in patches:
                    session_patch.stop()
            delete_p.assert_called_once()

    def test_clone_deletes_snapshot_even_on_error(self):
        """If a Sandbox.create call raises, the ephemeral snapshot is still
        deleted via the ``finally`` branch."""
        sb = make_sandbox()
        snap_obj = MagicMock()
        snap_obj.snapshot_id = "snap-err"
        with (
            patch.object(Sandbox, "create_snapshot", return_value=snap_obj),
            patch.object(Sandbox, "create", side_effect=ApiError("boom")),
            patch.object(Sandbox, "delete_snapshot") as delete_p,
        ):
            with pytest.raises(ApiError):
                sb.clone(n=2)
        delete_p.assert_called_once_with("snap-err", config=sb._config)

    def test_clone_swallows_delete_snapshot_failure(self):
        """A failing ``delete_snapshot`` is best-effort and must not propagate."""
        sb = make_sandbox()
        stack, _snap, _create, delete_p = self._patch_clone_internals()
        delete_p.side_effect = ApiError("snapshot delete failed")
        with stack:
            result = sb.clone(n=2)
            response = MagicMock(ok=True)
            for clone in result:
                with patch.object(clone._session, "delete", return_value=response):
                    clone.kill()  # should not raise
            assert len(result) == 2

    # ─── concurrent ──────────────────────────────────────────────────────────

    def test_clone_concurrent_returns_n(self):
        sb = make_sandbox()
        stack, _snap, create_p, _delete = self._patch_clone_internals()
        with stack:
            result = sb.clone(n=8, concurrency=4)
        assert len(result) == 8
        assert create_p.call_count == 8

    def test_clone_concurrency_caps_at_n(self):
        """``concurrency=10`` with ``n=3`` should not blow up — workers ==
        ``min(n, concurrency) == 3``."""
        sb = make_sandbox()
        stack, _snap, create_p, _delete = self._patch_clone_internals()
        with stack:
            result = sb.clone(n=3, concurrency=10)
        assert len(result) == 3
        assert create_p.call_count == 3

    def test_clone_concurrent_partial_failure_propagates(self):
        """If any clone fails the exception bubbles up, the snapshot is still
        cleaned up via ``finally``, AND every sibling sandbox that succeeded
        is killed before the exception leaves ``clone()``.

        This is the canonical "no resource leak on partial failure" test.
        Previously ``clone()`` returned a partial list silently (or, after
        as_completed broke early, dropped some results entirely). The new
        contract is all-or-nothing: caller either gets *n* sandboxes or
        gets an exception with no orphans left running on the backend.
        """
        sb = make_sandbox()
        snap_obj = MagicMock()
        snap_obj.snapshot_id = "snap-partial"
        # Counter is mutated from worker threads — guard with a lock so the
        # "fail on the 3rd call" trigger is deterministic regardless of how
        # the GIL slices the LOAD/ADD/STORE around ``+= 1``.
        lock = threading.Lock()
        call_count = {"n": 0}
        created: list[Sandbox] = []  # track every Sandbox we hand back

        def _flaky(*_args, **_kwargs):
            with lock:
                call_count["n"] += 1
                idx = call_count["n"]
            if idx == 3:
                raise ApiError("create failed")
            inst = Sandbox(
                {**SANDBOX_DATA, "sandboxID": f"sb-{idx:03d}"},
                config=make_config(),
            )
            with lock:
                created.append(inst)
            return inst

        with (
            patch.object(Sandbox, "create_snapshot", return_value=snap_obj),
            patch.object(Sandbox, "create", side_effect=_flaky),
            patch.object(Sandbox, "delete_snapshot") as delete_p,
            patch.object(Sandbox, "kill") as kill_p,
        ):
            with pytest.raises(ApiError, match="create failed"):
                sb.clone(n=5, concurrency=3)

        # kill() is mocked and therefore cannot release clone ownership. The
        # error-path backstop must still delete the temporary snapshot.
        delete_p.assert_called_once_with("snap-partial", config=sb._config)
        # Every sandbox that ``Sandbox.create`` actually returned must have
        # been killed by clone() before it raised. We assert the count
        # matches what _flaky produced — n=5 with the 3rd raising means 4
        # successes (calls 1, 2, 4, 5).
        assert len(created) == 4, f"sanity: _flaky should have produced 4 sandboxes, got {len(created)}"
        assert kill_p.call_count == 4, (
            f"clone() leaked {4 - kill_p.call_count} sandbox(es) on partial failure"
        )

    def test_clone_concurrent_drains_all_futures_on_failure(self):
        """Even if an *early* future fails, clone() must wait for every other
        in-flight future and either kill or return its result. The bug being
        defended against: ``as_completed`` + ``raise`` short-circuits the
        loop, leaving in-flight futures to complete in the background and
        silently leak their sandboxes once the executor's __exit__ joins.
        """
        sb = make_sandbox()
        snap_obj = MagicMock()
        snap_obj.snapshot_id = "snap-drain"

        # Force a deterministic failure ordering: first call fails fast,
        # the rest sleep a bit and succeed. as_completed will yield the
        # failure first; a buggy implementation drops the slow ones.
        lock = threading.Lock()
        call_idx = {"n": 0}
        observed: list[str] = []

        def _mixed(*_args, **_kwargs):
            with lock:
                call_idx["n"] += 1
                idx = call_idx["n"]
            if idx == 1:
                observed.append(f"fail-{idx}")
                raise ApiError("first one fails")
            time.sleep(0.05)  # let the failure win the as_completed race
            inst = Sandbox(
                {**SANDBOX_DATA, "sandboxID": f"sb-{idx:03d}"},
                config=make_config(),
            )
            observed.append(f"ok-{idx}")
            return inst

        with (
            patch.object(Sandbox, "create_snapshot", return_value=snap_obj),
            patch.object(Sandbox, "create", side_effect=_mixed),
            patch.object(Sandbox, "delete_snapshot"),
            patch.object(Sandbox, "kill") as kill_p,
        ):
            with pytest.raises(ApiError, match="first one fails"):
                sb.clone(n=4, concurrency=4)

        # All 4 backend calls must have completed (1 fail + 3 ok); the SDK
        # must not have abandoned any in-flight future.
        ok_count = sum(1 for x in observed if x.startswith("ok"))
        assert ok_count == 3, (
            f"expected all 3 successful futures to be drained, got {ok_count}: {observed}"
        )
        # And every successful sandbox must have been killed.
        assert kill_p.call_count == 3, (
            f"expected 3 cleanup kills for the drained successes, got {kill_p.call_count}"
        )

    def test_clone_concurrent_kill_failure_does_not_mask_original(self):
        """If cleanup kill() itself raises, clone() must still propagate the
        original create failure — best-effort cleanup, never mask the cause."""
        sb = make_sandbox()
        snap_obj = MagicMock()
        snap_obj.snapshot_id = "snap-kill-fail"
        lock = threading.Lock()
        idx = {"n": 0}

        def _one_fails(*_args, **_kwargs):
            with lock:
                idx["n"] += 1
                i = idx["n"]
            if i == 2:
                raise ApiError("creation boom")
            return Sandbox(
                {**SANDBOX_DATA, "sandboxID": f"sb-{i:03d}"},
                config=make_config(),
            )

        with (
            patch.object(Sandbox, "create_snapshot", return_value=snap_obj),
            patch.object(Sandbox, "create", side_effect=_one_fails),
            patch.object(Sandbox, "delete_snapshot"),
            patch.object(Sandbox, "kill", side_effect=RuntimeError("kill boom")),
        ):
            # Original ApiError must propagate, not the RuntimeError from kill().
            with pytest.raises(ApiError, match="creation boom"):
                sb.clone(n=3, concurrency=3)

    def test_clone_concurrency_one_no_threads(self):
        """``concurrency=1`` must not spawn a ThreadPoolExecutor.

        We patch ``ThreadPoolExecutor`` at the import site so any accidental
        instantiation raises immediately.
        """
        sb = make_sandbox()
        stack, _snap, create_p, _delete = self._patch_clone_internals()
        with stack:
            with patch("concurrent.futures.ThreadPoolExecutor",
                       side_effect=AssertionError("must not be used")):
                result = sb.clone(n=4, concurrency=1)
        assert len(result) == 4
        assert create_p.call_count == 4

    def test_clone_n_one_no_threads_even_with_concurrency(self):
        """Single-clone fast path skips the executor."""
        sb = make_sandbox()
        stack, _snap, create_p, _delete = self._patch_clone_internals()
        with stack:
            with patch("concurrent.futures.ThreadPoolExecutor",
                       side_effect=AssertionError("must not be used")):
                result = sb.clone(n=1, concurrency=8)
        assert len(result) == 1
        assert create_p.call_count == 1

    def test_clone_no_longer_accepts_snapshot_name(self):
        """``snapshot_name`` was removed in this revision (it leaked
        implementation detail and forced ephemeral snapshots to share names
        under concurrency)."""
        sb = make_sandbox()
        stack, _snap, _create, _delete = self._patch_clone_internals()
        with stack:
            with pytest.raises(TypeError, match="snapshot_name"):
                sb.clone(n=1, snapshot_name="leaky")  # type: ignore[call-arg]


class TestFork:
    """Tests for ``Sandbox.fork(count, *, timeout)`` — server-side E2B fork:
    one ``POST /sandboxes/{id}/fork`` round-trip returning an array of
    ``{sandbox}|{error}``; per-fork independent success/failure, never
    all-or-nothing."""

    @staticmethod
    def _fork_body(sb, count, timeout=None):
        """Return a 201-style body with ``count`` all-successful fork entries."""
        return [
            {
                "sandbox": {
                    **SANDBOX_DATA,
                    "sandboxID": f"sb-fork-{i:03d}",
                    "clientID": "req-fork",
                    "envdVersion": "2.3.4",
                    "trafficAccessToken": None,
                }
            }
            for i in range(count)
        ]

    @staticmethod
    def _fork_error(code=130409, message="derivation rejected"):
        return {"error": {"code": code, "message": message}}

    def _make_ok_sandbox(self):
        # A real instance whose `_session.post` we patch; nothing hits the network.
        return make_sandbox()

    def test_fork_default_returns_one(self):
        sb = self._make_ok_sandbox()
        body = self._fork_body(sb, 1)
        with patch.object(sb._session, "post", return_value=mock_response(body)) as post:
            result = sb.fork()
        assert len(result) == 1
        assert isinstance(result[0], Sandbox)
        assert result[0].sandbox_id == "sb-fork-000"
        post.assert_called_once_with(
            f"http://localhost:3000/sandboxes/{sb.sandbox_id}/fork",
            json={"count": 1},
            timeout=1600.0,
        )

    def test_fork_count_sequential(self):
        sb = self._make_ok_sandbox()
        body = self._fork_body(sb, 5)
        with patch.object(sb._session, "post", return_value=mock_response(body)) as post:
            result = sb.fork(count=5)
        assert len(result) == 5
        assert all(isinstance(r, Sandbox) for r in result)
        post.assert_called_once_with(
            f"http://localhost:3000/sandboxes/{sb.sandbox_id}/fork",
            json={"count": 5},
            timeout=1600.0,
        )

    def test_fork_passes_timeout_in_payload(self):
        sb = self._make_ok_sandbox()
        body = self._fork_body(sb, 2)
        with patch.object(sb._session, "post", return_value=mock_response(body)) as post:
            sb.fork(count=2, timeout=60)
        post.assert_called_once_with(
            f"http://localhost:3000/sandboxes/{sb.sandbox_id}/fork",
            json={"count": 2, "timeout": 60},
            timeout=1600.0,
        )

    def test_fork_timeout_none_omits_timeout(self):
        sb = self._make_ok_sandbox()
        body = self._fork_body(sb, 2)
        with patch.object(sb._session, "post", return_value=mock_response(body)) as post:
            sb.fork(count=2)
        post.assert_called_once_with(
            f"http://localhost:3000/sandboxes/{sb.sandbox_id}/fork",
            json={"count": 2},
            timeout=1600.0,
        )

    def test_fork_rejects_count_out_of_range(self):
        sb = self._make_ok_sandbox()
        for bad in (0, -1, 101):
            with pytest.raises(ValueError, match="count must be between 1 and 100"):
                sb.fork(count=bad)

    def test_fork_rejects_result_count_mismatch(self):
        """A response array shorter/longer than count is a contract violation."""
        sb = self._make_ok_sandbox()
        for body in ([self._fork_body(sb, 1)], [self._fork_body(sb, 4)]):
            with patch.object(sb._session, "post", return_value=mock_response(body)):
                with pytest.raises(ApiError, match="expected 3"):
                    sb.fork(count=3)

    def test_fork_partial_failure_keeps_successes(self):
        """Server returns a mix of sandbox + error entries: successes are kept
        (never killed) and failures surface as exception entries at their slot."""
        sb = self._make_ok_sandbox()
        body = [
            {"sandbox": {**SANDBOX_DATA, "sandboxID": "sb-fork-000"}},
            self._fork_error(),
            {"sandbox": {**SANDBOX_DATA, "sandboxID": "sb-fork-002"}},
            {"sandbox": {**SANDBOX_DATA, "sandboxID": "sb-fork-003"}},
            self._fork_error(),
        ]
        with patch.object(sb._session, "post", return_value=mock_response(body)) as post:
            with patch.object(Sandbox, "kill") as kill_p:
                result = sb.fork(count=5)
        assert len(result) == 5, "fork must report one outcome per requested slot"
        ok = [r for r in result if isinstance(r, Sandbox)]
        errs = [r for r in result if isinstance(r, BaseException)]
        assert len(ok) == 3
        assert len(errs) == 2
        assert [r.sandbox_id for r in ok] == ["sb-fork-000", "sb-fork-002", "sb-fork-003"]
        assert all(isinstance(e, ApiError) for e in errs)
        assert "derivation rejected" in str(errs[0])
        # Per-fork business code goes to ret_code, not status_code.
        assert errs[0].ret_code == 130409
        assert errs[0].status_code is None
        # Successes are preserved and NOT killed by fork itself.
        kill_p.assert_not_called()
        post.assert_called_once()

    def test_fork_all_fail_returns_exceptions(self):
        """Every entry is an error: fork returns all Exception entries."""
        sb = self._make_ok_sandbox()
        body = [self._fork_error(code=130409, message="boom") for _ in range(3)]
        with patch.object(sb._session, "post", return_value=mock_response(body)):
            result = sb.fork(count=3)
        assert len(result) == 3
        assert all(isinstance(r, BaseException) for r in result)
        assert all("boom" in str(r) for r in result)

    def test_fork_defaults_to_long_request_timeout(self):
        """fork carries its own request budget; requests' default is no timeout."""
        sb = self._make_ok_sandbox()
        with patch.object(sb._session, "post", return_value=mock_response(self._fork_body(sb, 1))) as post:
            sb.fork()
        assert post.call_args.kwargs["timeout"] == 1600.0

    def test_fork_request_timeout_override(self):
        sb = self._make_ok_sandbox()
        with patch.object(sb._session, "post", return_value=mock_response(self._fork_body(sb, 1))) as post:
            sb.fork(request_timeout=30)
        assert post.call_args.kwargs["timeout"] == 30

    def test_fork_request_failure_raises(self):
        """A whole-request failure (HTTP error, e.g. sandbox not found) is raised;
        no fork was attempted."""
        sb = self._make_ok_sandbox()
        with patch.object(
            sb._session,
            "post",
            return_value=mock_response(
                {"code": 404, "message": "sandbox not found"}, status=404
            ),
        ):
            with pytest.raises(SandboxNotFoundError):
                sb.fork(count=3)


# ── Templates ─────────────────────────────────────────────────────────────────

class TestTemplateAPI:
    def test_build_log_cursor_and_diagnostics(self):
        cfg = make_config()
        filters = {"since": 5, "limit": 2, "node": "n1", "level": "error", "component": "container"}
        page = {"lines": ["bad interpreter"], "events": [{"cursor": 7}], "nextCursor": 7}
        with patch("requests.Session.get", return_value=mock_response(page)) as get:
            assert Template.get_build_logs("tpl", "build", **filters, config=cfg) == page
            assert get.call_args.kwargs["params"] == filters
        status = {"buildID": "build", "status": "error", "diagnostics": {"hint": "check shebang"}}
        with patch("requests.Session.get", return_value=mock_response(status)):
            assert Template.get_build_status("tpl", "build", config=cfg).diagnostics == status["diagnostics"]

    def test_build_uses_current_templates_endpoint(self):
        body = {
            "jobID": "job-001",
            "templateID": "tpl-python",
            "status": "running",
            "phase": "Pulling",
            "progress": 10,
        }
        config = make_config()

        with patch("requests.Session.post", return_value=mock_response(body)) as post:
            job = Template.build(
                template_id="tpl-python",
                image="python:3.11-slim",
                instance_type="default",
                writable_layer_size="1G",
                exposed_ports=[80],
                probe_port=80,
                probe_path="/health",
                cpu_count=2000,
                memory_mb=2048,
                max_cpu_count=8000,
                max_memory_mb=4096,
                envs={"A": "1"},
                allow_internet_access=True,
                config=config,
            )

        post.assert_called_once_with(
            "http://localhost:3000/templates",
            json={
                "image": "python:3.11-slim",
                "instanceType": "default",
                "writableLayerSize": "1G",
                "exposedPorts": [80],
                "probePort": 80,
                "probePath": "/health",
                "cpu": 2000,
                "memory": 2048,
                "maxCpu": 8000,
                "maxMemory": 4096,
                "env": ["A=1"],
                "allowInternetAccess": True,
            },
            headers={"Content-Type": "application/json"},
            timeout=config.request_timeout,
        )
        assert job.job_id == "job-001"
        assert job.template_id == "tpl-python"

    def test_build_forwards_create_from_image_options(self):
        body = {
            "jobID": "job-002",
            "templateID": "tpl-network",
            "status": "accepted",
            "phase": "",
            "progress": 0,
        }
        config = make_config()

        with patch("requests.Session.post", return_value=mock_response(body)) as post:
            Template.build(
                image="registry.example.com/app:latest",
                writable_layer_size="20Gi",
                network_type="tap",
                nodes=["node-a", "10.0.0.12"],
                registry_username="pull-user",
                registry_password="pull-pass",
                command=["/bin/sh", "-c"],
                args=["sleep infinity"],
                dns=["8.8.8.8", "1.1.1.1"],
                hosts=[{"ip": "10.0.0.8", "hostnames": ["registry.internal"]}],
                allow_out=["172.67.0.0/16"],
                deny_out=["10.0.0.0/8"],
                enable_ivshmem=True,
                backend="jfs",
                user="1000:1000",
                config=config,
            )

        post.assert_called_once_with(
            "http://localhost:3000/templates",
            json={
                "image": "registry.example.com/app:latest",
                "writableLayerSize": "20Gi",
                "networkType": "tap",
                "nodes": ["node-a", "10.0.0.12"],
                "registryUsername": "pull-user",
                "registryPassword": "pull-pass",
                "command": ["/bin/sh", "-c"],
                "args": ["sleep infinity"],
                "dns": ["8.8.8.8", "1.1.1.1"],
                "hosts": [{"ip": "10.0.0.8", "hostnames": ["registry.internal"]}],
                "allowOut": ["172.67.0.0/16"],
                "denyOut": ["10.0.0.0/8"],
                "enableIvshmem": True,
                "backend": "jfs",
                "user": "1000:1000",
            },
            headers={"Content-Type": "application/json"},
            timeout=config.request_timeout,
        )

    def test_build_omits_backend_when_none(self):
        body = {
            "jobID": "job-003",
            "templateID": "tpl-backend",
            "status": "accepted",
        }
        with patch("requests.Session.post", return_value=mock_response(body)) as post:
            Template.build(image="python:3.11-slim", config=make_config())
        assert "backend" not in post.call_args.kwargs["json"]
        assert "user" not in post.call_args.kwargs["json"]

    def test_build_rejects_allow_out_domain_without_deny_all(self):
        with pytest.raises(ApiError, match="must disable public outbound traffic or include '0.0.0.0/0' in deny_out") as exc:
            Template.build(
                image="registry.example.com/app:latest",
                allow_out=["api.example.com"],
                config=make_config(),
            )
        assert exc.value.status_code == 400

    def test_build_accepts_allow_out_domain_when_internet_disabled(self):
        body = {
            "jobID": "job-domain",
            "templateID": "tpl-domain",
            "status": "accepted",
        }

        with patch("requests.Session.post", return_value=mock_response(body)) as post:
            Template.build(
                image="registry.example.com/app:latest",
                allow_out=["api.example.com"],
                allow_internet_access=False,
                config=make_config(),
            )

        sent = post.call_args.kwargs["json"]
        assert sent["allowOut"] == ["api.example.com"]
        assert sent["allowInternetAccess"] is False
        assert "denyOut" not in sent

    def test_build_accepts_allow_out_domain_with_deny_all(self):
        body = {
            "jobID": "job-domain",
            "templateID": "tpl-domain",
            "status": "accepted",
        }
        config = make_config()

        with patch("requests.Session.post", return_value=mock_response(body)) as post:
            Template.build(
                image="registry.example.com/app:latest",
                allow_out=["api.example.com"],
                deny_out=["0.0.0.0/0"],
                config=config,
            )

        sent = post.call_args.kwargs["json"]
        assert sent["allowOut"] == ["api.example.com"]
        assert sent["denyOut"] == ["0.0.0.0/0"]

    def test_template_info_from_dict_handles_empty_aliases(self):
        info = TemplateInfo.from_dict({
            "templateID": "tpl-test",
            "aliases": [],
            "networkType": "tap",
            "allowInternetAccess": True,
        })
        assert info.template_id == "tpl-test"
        assert info.name == ""
        assert info.network_type == "tap"
        assert info.allow_internet_access is True

    def test_template_info_from_dict_name_fallback_from_aliases(self):
        info = TemplateInfo.from_dict({
            "templateID": "tpl-alias",
            "aliases": ["my-alias"],
        })
        assert info.name == "my-alias"

    def test_build_forwards_name_into_payload(self):
        body = {"jobID": "job-name", "templateID": "tpl-name", "status": "accepted"}
        with patch("requests.Session.post", return_value=mock_response(body)) as post:
            Template.build(image="python:3.11-slim", name="my-alias", config=make_config())
        sent = post.call_args.kwargs["json"]
        assert sent["name"] == "my-alias"
        assert sent["image"] == "python:3.11-slim"

    def test_build_omits_name_when_none(self):
        body = {"jobID": "j", "templateID": "t", "status": "accepted"}
        with patch("requests.Session.post", return_value=mock_response(body)) as post:
            Template.build(image="python:3.11-slim", config=make_config())
        assert "name" not in post.call_args.kwargs["json"]

    def test_set_alias_forwards_put_with_alias(self):
        body = {"templateID": "tpl-1", "aliases": ["my-alias"], "status": "READY"}
        with patch("requests.Session.put", return_value=mock_response(body)) as put:
            info = Template.set_alias("tpl-1", "my-alias", config=make_config())
        assert put.call_args.args[0].endswith("/templates/tpl-1/alias")
        assert put.call_args.kwargs["json"] == {"alias": "my-alias"}
        assert info.template_id == "tpl-1"
        assert info.name == "my-alias"

    def test_set_alias_clear_sends_empty_string(self):
        body = {"templateID": "tpl-1", "aliases": [], "status": "READY"}
        with patch("requests.Session.put", return_value=mock_response(body)) as put:
            info = Template.set_alias("tpl-1", None, config=make_config())
        assert put.call_args.kwargs["json"] == {"alias": ""}
        assert info.name == ""

    def test_template_get_parses_network_fields(self):
        body = {
            "templateID": "tpl-network",
            "status": "READY",
            "networkType": "tap",
            "allowInternetAccess": False,
            "createRequest": {
                "network_type": "tap",
                "cubevs_context": {
                    "allowInternetAccess": False,
                    "allowOut": ["172.67.0.0/16"],
                    "denyOut": ["10.0.0.0/8"],
                },
            },
        }
        config = make_config()

        with patch("requests.Session.get", return_value=mock_response(body)) as get:
            info = Template.get("tpl-network", config=config)

        get.assert_called_once_with(
            "http://localhost:3000/templates/tpl-network",
            params={},
            headers={},
            timeout=config.request_timeout,
        )
        assert info.template_id == "tpl-network"
        assert info.network_type == "tap"
        assert info.allow_internet_access is False
        assert info.create_request["cubevs_context"]["allowOut"] == ["172.67.0.0/16"]

    def test_build_rejects_unsupported_models(self):
        with pytest.raises(ValueError, match="image is required"):
            Template.build(config=make_config())
        with pytest.raises(ValueError, match="dockerfile"):
            Template.build(image="python:3.11-slim", dockerfile="FROM python", config=make_config())
        with pytest.raises(ValueError, match="start_cmd"):
            Template.build(image="python:3.11-slim", start_cmd="python app.py", config=make_config())

    def test_rebuild_uses_post_templates_template_id(self):
        body = {"jobID": "job-002", "templateID": "tpl-python", "status": "queued"}

        with patch("requests.Session.post", return_value=mock_response(body)) as post:
            job = Template.rebuild("tpl-python", force=True, config=make_config())

        post.assert_called_once_with(
            "http://localhost:3000/templates/tpl-python",
            json={"force": True},
            headers={"Content-Type": "application/json"},
            timeout=make_config().request_timeout,
        )
        assert job.job_id == "job-002"

    def test_update_is_not_supported_locally(self):
        with patch("requests.Session.patch") as patch_call:
            with pytest.raises(NotImplementedError, match="does not support"):
                Template.update("tpl-python", name="new-name", config=make_config())

        patch_call.assert_not_called()


# ── Exports ───────────────────────────────────────────────────────────────────

class TestExports:
    def test_command_result_importable(self):
        from cubesandbox import CommandResult  # noqa: F401

    def test_command_result_in_all(self):
        import cubesandbox
        assert "CommandResult" in cubesandbox.__all__


# ── list_v2 pagination ────────────────────────────────────────────────────────

class TestListV2Pagination:
    """`list_v2` promises *all* sandboxes, so it must follow the cursor.

    `GET /v2/sandboxes` answers at most `limit` (100 by default) per page and
    hands the next position back in `x-next-token`. Dropping that header — which
    is what the method used to do — silently truncates the list for any caller
    with more sandboxes than one page, while the docstring still says "all".
    """

    @staticmethod
    def _page(items, next_token=None):
        headers = {} if next_token is None else {"x-next-token": next_token}
        return mock_response(items, headers=headers)

    def test_follows_the_cursor_until_it_is_exhausted(self):
        # 250 sandboxes over a 100-per-page endpoint: three pages.
        first = [{"sandboxID": f"sb-{i:03d}"} for i in range(100)]
        second = [{"sandboxID": f"sb-{i:03d}"} for i in range(100, 200)]
        third = [{"sandboxID": f"sb-{i:03d}"} for i in range(200, 250)]

        with patch("requests.Session.get") as get_call:
            get_call.side_effect = [
                self._page(first, next_token="c100"),
                self._page(second, next_token="c200"),
                # No header on the last page: that is the end of the list.
                self._page(third),
            ]
            result = Sandbox.list_v2(config=make_config())

        assert len(result) == 250, (
            "list_v2 must follow x-next-token, not return only the first page"
        )
        assert [item["sandboxID"] for item in result] == [
            f"sb-{i:03d}" for i in range(250)
        ]
        # The cursor is sent back as the query parameter the endpoint declares.
        # `requests` receives it as `params=`, so assert on the kwargs.
        sent = [call.kwargs.get("params") for call in get_call.call_args_list]
        assert get_call.call_args_list[0].args[0].endswith("/v2/sandboxes")
        assert not sent[0], "page one must not carry a cursor"
        assert sent[1] == {"nextToken": "c100"}
        assert sent[2] == {"nextToken": "c200"}

    def test_single_page_is_returned_unchanged(self):
        only = [{"sandboxID": "sb-1"}, {"sandboxID": "sb-2"}]

        with patch("requests.Session.get") as get_call:
            get_call.return_value = self._page(only)
            result = Sandbox.list_v2(config=make_config())

        assert result == only
        assert get_call.call_count == 1, "a cursor-less page must not trigger a refetch"


# ── Control-plane timeouts ────────────────────────────────────────────────────

class TestControlPlaneTimeout:
    """Every control-plane call passes a bounded ``timeout=``.

    ``requests`` defaults to ``timeout=None`` (block forever), so a single
    blackholed control-plane call wedges the SDK indefinitely. The data plane
    (``_transport.build_client``) and the volume API (``_volume``) already wire
    ``Config.request_timeout``; this asserts the sandbox/template control plane
    does the same, so a dropped ``timeout=`` regresses loudly.

    Long routes mirror CubeAPI's per-router budgets (``CubeAPI/src/routes.rs``):
    pause/resume/connect sit on the 120 s router, create_snapshot/rollback and
    template/snapshot deletes on the 240 s router. Each gets a
    ``max(cfg.request_timeout, BUDGET)`` floor so a tight ``request_timeout``
    never preempts a legitimately-slow op — mirroring ``Sandbox.fork``'s
    ``FORK_REQUEST_TIMEOUT_S``. Fast routes pass ``cfg.request_timeout`` straight.
    """

    SENTINEL = 7.0  # below both long-route floors, so max() picks the floor

    def _cfg(self) -> Config:
        return make_config(request_timeout=self.SENTINEL)

    @staticmethod
    def _expected(method: str, url: str) -> float:
        # 120 s router (CubeAPI PAUSE_RESUME_ROUTE_TIMEOUT)
        if url.endswith("/pause") or url.endswith("/resume") or url.endswith("/connect"):
            return 160.0
        # 240 s router (CubeAPI SNAPSHOT_LONG_ROUTE_TIMEOUT)
        if url.endswith("/rollback"):
            return 280.0
        if url.endswith("/snapshots") and method == "post":  # create_snapshot
            return 280.0
        if "/templates/" in url and method == "delete":  # delete_snapshot + Template.delete
            return 280.0
        return 7.0  # 30 s default router

    @staticmethod
    def _collect(mocks):
        """Flatten (method, url, timeout) per call; mocks order = post,get,put,delete."""
        out = []
        for method, m in zip(("post", "get", "put", "delete"), mocks):
            for call in m.call_args_list:
                out.append((method, call.args[0], call.kwargs.get("timeout")))
        return out

    def _assert_tiers(self, mocks) -> None:
        mismatches = []
        for method, url, got in self._collect(mocks):
            exp = self._expected(method, url)
            if got != exp:
                mismatches.append((method, url, got, exp))
        assert not mismatches, f"control-plane timeout mismatch: {mismatches}"

    def test_instance_calls_pass_request_timeout(self):
        cfg = self._cfg()
        sb = Sandbox(SANDBOX_DATA, config=cfg)
        get_body = {**SANDBOX_DATA, "endpoint": "127.0.0.1:20006"}
        patches = [
            patch("requests.Session.post", return_value=mock_response(SANDBOX_DATA)),
            patch("requests.Session.get", return_value=mock_response(get_body)),
            patch("requests.Session.put", return_value=mock_response(SANDBOX_DATA)),
            patch("requests.Session.delete", return_value=mock_response(SANDBOX_DATA)),
        ]
        mocks = [p.start() for p in patches]
        try:
            sb.pause(wait=False)
            sb.resume()
            sb.set_timeout(60)
            sb.update_network(None)
            sb.kill()
            sb.get_info()
            sb.get_exposed_port_endpoint(8080)
            sb.create_snapshot()
            sb.rollback("snap-1")
        finally:
            for p in patches:
                p.stop()
        self._assert_tiers(mocks)

    def test_classmethod_calls_pass_request_timeout(self):
        cfg = self._cfg()

        def _get_resp(url, **_):
            # list_snapshots iterates resp.json() as a list; every other call
            # parses it as a dict via *.from_dict, so a dict response works.
            return mock_response([] if url.endswith("/snapshots") else SANDBOX_DATA)

        patches = [
            patch("requests.Session.post", return_value=mock_response(SANDBOX_DATA)),
            patch("requests.Session.get", side_effect=_get_resp),
            patch("requests.Session.put", return_value=mock_response(SANDBOX_DATA)),
            patch("requests.Session.delete", return_value=mock_response(SANDBOX_DATA)),
        ]
        mocks = [p.start() for p in patches]
        try:
            Sandbox.create(template="tpl-test", config=cfg)
            Sandbox.connect(SANDBOX_ID, config=cfg)
            Sandbox.list(config=cfg)
            Sandbox.list_v2(config=cfg)
            Sandbox.health(config=cfg)
            Sandbox.list_snapshots(config=cfg)
            Sandbox.delete_snapshot("snap-test", config=cfg)
            Template.list(config=cfg)
            Template.get("tpl-test", config=cfg)
            Template.build(image="python:3.11-slim", config=cfg)
            Template.rebuild("tpl-test", config=cfg)
            Template.get_build_status("tpl-test", "build-1", config=cfg)
            Template.get_build_logs("tpl-test", "build-1", config=cfg)
            Template.delete("tpl-test", config=cfg)
            Template.set_alias("tpl-test", "alias-1", config=cfg)
        finally:
            for p in patches:
                p.stop()
        self._assert_tiers(mocks)

    def test_request_timeout_above_floors_passes_through(self):
        """max() means a request_timeout above every floor wins everywhere."""
        cfg = make_config(request_timeout=999.0)
        sb = Sandbox(SANDBOX_DATA, config=cfg)
        patches = [
            patch("requests.Session.post", return_value=mock_response(SANDBOX_DATA)),
            patch("requests.Session.get", return_value=mock_response(SANDBOX_DATA)),
            patch("requests.Session.put", return_value=mock_response(SANDBOX_DATA)),
            patch("requests.Session.delete", return_value=mock_response(SANDBOX_DATA)),
        ]
        mocks = [p.start() for p in patches]
        try:
            sb.pause(wait=False)
            sb.create_snapshot()
            sb.rollback("snap-1")
            sb.kill()
        finally:
            for p in patches:
                p.stop()
        seen = {t for _, _, t in self._collect(mocks)}
        assert seen == {999.0}, (
            f"request_timeout above floors should pass through; saw {seen}"
        )


class TestRootfsResize:
    """Tests for rootfs_size parameter forwarding on Sandbox.create."""

    def test_create_forwards_rootfs_size_and_omits_when_none(self):
        cfg = make_config()
        with patch("requests.Session.post", return_value=mock_response(SANDBOX_DATA)) as mock_post:
            Sandbox.create(template="tpl-test", rootfs_size=" 20Gi ", config=cfg)
            payload = mock_post.call_args.kwargs["json"]
            assert payload["rootfsSize"] == "20Gi"

            Sandbox.create(template="tpl-test", config=cfg)
            payload_omitted = mock_post.call_args.kwargs["json"]
            assert "rootfsSize" not in payload_omitted

    def test_blank_or_non_string_rootfs_size_raises_value_error(self):
        cfg = make_config()
        for bad in ("", "   "):
            with pytest.raises(ValueError, match="must not be empty"):
                Sandbox.create(template="tpl-test", rootfs_size=bad, config=cfg)
        with pytest.raises(ValueError, match="must be a string"):
            Sandbox.create(template="tpl-test", rootfs_size=20, config=cfg)  # type: ignore[arg-type]


@pytest.fixture
def advance_clock(monkeypatch):
    now = 0.0

    def advance(seconds):
        nonlocal now
        now += seconds

    monkeypatch.setattr(time, "monotonic", lambda: now)
    monkeypatch.setattr(time, "sleep", advance)
    return advance


class TestRemoteStatus:
    """Tests for snapshot and pause remote_status SDK helpers."""

    def test_snapshot_info_parses_backend_and_remote_status(self):
        info = SnapshotInfo.from_dict({
            "snapshotID": "snap-1",
            "names": ["v1"],
            "backend": "cubestor",
            "remoteStatus": "ready",
        })
        assert info.backend == "cubestor"
        assert info.remote_status == "ready"
        assert info.is_remote_ready is True

        pending = SnapshotInfo.from_dict({"snapshotID": "snap-2", "remoteStatus": "uploading"})
        assert pending.is_remote_ready is False

    def test_wait_snapshot_remote_ready_polls_until_ready(self):
        cfg = make_config()
        get_responses = [
            mock_response([{"snapshotID": "snap-1", "backend": "cubestor", "remoteStatus": "uploading"}]),
            mock_response([{"snapshotID": "snap-1", "backend": "cubestor", "remoteStatus": "ready"}]),
        ]
        with patch("requests.Session.get", side_effect=get_responses):
            info = Sandbox.wait_snapshot_remote_ready("snap-1", timeout=5.0, poll_interval=0.01, config=cfg)
        assert info.snapshot_id == "snap-1"
        assert info.remote_status == "ready"
        assert info.is_remote_ready is True

    def test_get_snapshot_and_missing_remote_status(self):
        cfg = make_config()
        with patch(
            "requests.Session.get",
            return_value=mock_response([{"snapshotID": "snap-local", "backend": "xfs"}]),
        ):
            snap = Sandbox.get_snapshot("snap-local", config=cfg)
            assert snap is not None
            assert snap.backend == "xfs"
            assert snap.is_remote_ready is False
            with pytest.raises(RuntimeError, match="no remoteStatus"):
                Sandbox.wait_snapshot_remote_ready("snap-local", timeout=5.0, poll_interval=0.01, config=cfg)

    def test_wait_snapshot_remote_ready_raises_on_failed(self):
        cfg = make_config()
        with patch(
            "requests.Session.get",
            return_value=mock_response([{"snapshotID": "snap-fail", "backend": "cubestor", "remoteStatus": "failed"}]),
        ):
            with pytest.raises(RuntimeError, match="remote upload failed"):
                Sandbox.wait_snapshot_remote_ready("snap-fail", timeout=5.0, poll_interval=0.01, config=cfg)

    def test_sandbox_info_parses_pause_remote_status(self):
        info = SandboxInfo.from_dict({
            **SANDBOX_DATA,
            "state": "paused",
            "backend": "cubestor",
            "pauseSnapshotID": "snap-pause-1",
            "pauseRemoteStatus": "ready",
        })
        assert info.backend == "cubestor"
        assert info.pause_snapshot_id == "snap-pause-1"
        assert info.pause_remote_status == "ready"
        assert info.is_pause_remote_ready is True

    def test_wait_pause_remote_ready_polls_until_ready(self):
        cfg = make_config()
        sb = Sandbox(SANDBOX_DATA, config=cfg)
        get_responses = [
            mock_response({**SANDBOX_DATA, "state": "pausing"}),
            mock_response({**SANDBOX_DATA, "state": "paused", "backend": "cubestor", "pauseSnapshotID": "snap-p1", "pauseRemoteStatus": "uploading"}),
            mock_response({**SANDBOX_DATA, "state": "paused", "backend": "cubestor", "pauseSnapshotID": "snap-p1", "pauseRemoteStatus": "ready"}),
        ]
        with patch("requests.Session.get", side_effect=get_responses):
            info = sb.wait_pause_remote_ready(timeout=5.0, interval=0.01)
        assert info.is_pause_remote_ready is True
        assert info.pause_snapshot_id == "snap-p1"

    def test_wait_pause_remote_ready_raises_without_remote_status(self):
        cfg = make_config()
        sb = Sandbox(SANDBOX_DATA, config=cfg)
        with patch(
            "requests.Session.get",
            return_value=mock_response({**SANDBOX_DATA, "state": "paused", "backend": "xfs"}),
        ):
            with pytest.raises(RuntimeError, match="without pauseRemoteStatus"):
                sb.wait_pause_remote_ready(timeout=5.0, interval=0.01)

    def test_wait_pause_remote_ready_raises_on_failed(self):
        cfg = make_config()
        sb = Sandbox(SANDBOX_DATA, config=cfg)
        with patch(
            "requests.Session.get",
            return_value=mock_response({
                **SANDBOX_DATA,
                "state": "paused",
                "backend": "cubestor",
                "pauseSnapshotID": "snap-p-fail",
                "pauseRemoteStatus": "failed",
            }),
        ):
            with pytest.raises(RuntimeError, match="pause remote upload failed"):
                sb.wait_pause_remote_ready(timeout=5.0, interval=0.01)

    def test_get_snapshot_blank_id_skips_http_request(self):
        cfg = make_config()
        with patch("requests.Session.get") as mock_get:
            assert Sandbox.get_snapshot("", config=cfg) is None
            assert Sandbox.get_snapshot("   ", config=cfg) is None
            mock_get.assert_not_called()

    def test_wait_pause_remote_ready_normalizes_state_and_reports_pausing_on_timeout(
        self, advance_clock
    ):
        cfg = make_config()
        sb = Sandbox(SANDBOX_DATA, config=cfg)
        with patch(
            "requests.Session.get",
            return_value=mock_response({
                **SANDBOX_DATA,
                "state": "PAUSED",
                "backend": "cubestor",
                "pauseSnapshotID": "snap-up",
                "pauseRemoteStatus": "ready",
            }),
        ):
            info = sb.wait_pause_remote_ready(timeout=-1, interval=-1)
            assert info.is_pause_remote_ready is True

        with patch(
            "requests.Session.get",
            return_value=mock_response({**SANDBOX_DATA, "state": "pausing"}),
        ):
            with pytest.raises(TimeoutError, match="last status: 'pausing'"):
                sb.wait_pause_remote_ready(timeout=0.02, interval=0.01)


@pytest.mark.parametrize("kind", ["snapshot", "pause"])
class TestRemoteReadyDeadline:
    @staticmethod
    def _wait(kind, cfg, timeout=1.0, interval=0.25):
        if kind == "snapshot":
            return Sandbox.wait_snapshot_remote_ready(
                "snap-1", timeout=timeout, poll_interval=interval, config=cfg
            )
        sb = Sandbox(SANDBOX_DATA, config=cfg)
        try:
            return sb.wait_pause_remote_ready(timeout=timeout, interval=interval)
        finally:
            sb.close()

    @staticmethod
    def _response(kind, status):
        if kind == "snapshot":
            return mock_response([{"snapshotID": "snap-1", "remoteStatus": status}])
        return mock_response({**SANDBOX_DATA, "state": "paused", "pauseRemoteStatus": status})

    def test_no_poll_when_sleep_uses_remaining_budget(self, kind, advance_clock):
        responses = [self._response(kind, status) for status in ("uploading", "ready")]
        with patch("requests.Session.get", side_effect=responses) as get:
            with pytest.raises(TimeoutError, match="last status: 'uploading'"):
                self._wait(kind, make_config(), timeout=0.1, interval=1.0)
        get.assert_called_once()
        assert time.monotonic() == 0.1

    @pytest.mark.parametrize("delay", [1.0, 1.25])
    def test_rejects_ready_at_or_after_deadline(self, kind, advance_clock, delay):
        def slow_get(*args, **kwargs):
            advance_clock(delay)
            return self._response(kind, "ready")

        with patch("requests.Session.get", side_effect=slow_get) as get:
            with pytest.raises(TimeoutError):
                self._wait(kind, make_config())
        get.assert_called_once()
        assert get.call_args.kwargs["timeout"] == 1.0

    def test_caps_each_get_without_changing_config(self, kind, advance_clock):
        cfg = make_config(request_timeout=0.75)
        statuses = iter(["uploading", "ready"])

        def get_status(*args, **kwargs):
            assert cfg.request_timeout == 0.75
            advance_clock(0.25)
            return self._response(kind, next(statuses))

        with patch("requests.Session.get", side_effect=get_status) as get:
            info = self._wait(kind, cfg)
        assert [call.kwargs["timeout"] for call in get.call_args_list] == [0.75, 0.5]
        assert cfg.request_timeout == 0.75
        assert info.is_remote_ready if kind == "snapshot" else info.is_pause_remote_ready

    @pytest.mark.parametrize("body", [False, True])
    def test_request_exhausts_wait_budget(self, kind, advance_clock, body):
        def slow_get(*args, **kwargs):
            advance_clock(1.0)
            if body:
                raise requests.ConnectionError(ReadTimeoutError(None, "/", "slow body"))
            raise requests.ReadTimeout("slow headers")

        with patch("requests.Session.get", side_effect=slow_get):
            with pytest.raises(TimeoutError):
                self._wait(kind, make_config())

    def test_preserves_shorter_request_timeout(self, kind, advance_clock):
        def slow_get(*args, **kwargs):
            advance_clock(0.125)
            raise requests.ReadTimeout("short request timeout")

        with patch("requests.Session.get", side_effect=slow_get):
            with pytest.raises(requests.ReadTimeout, match="short request timeout"):
                self._wait(kind, make_config(request_timeout=0.125))

    def test_preserves_connection_failure_even_at_deadline(self, kind, advance_clock):
        def disconnected(*args, **kwargs):
            advance_clock(1.0)
            raise requests.ConnectionError("connection reset")

        with patch("requests.Session.get", side_effect=disconnected):
            with pytest.raises(requests.ConnectionError, match="connection reset"):
                self._wait(kind, make_config())

    def test_non_positive_values_use_defaults(self, kind, advance_clock):
        responses = [self._response(kind, status) for status in ("uploading", "ready")]
        with patch("requests.Session.get", side_effect=responses) as get:
            self._wait(kind, make_config(request_timeout=400.0), timeout=0, interval=-1)
        assert [call.kwargs["timeout"] for call in get.call_args_list] == [300.0, 299.0]

    def test_preserves_api_error(self, kind, advance_clock):
        with patch("requests.Session.get", return_value=mock_response({"message": "denied"}, 403)):
            with pytest.raises(AuthenticationError, match="denied"):
                self._wait(kind, make_config())
