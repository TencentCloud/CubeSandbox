# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0

"""Hermetic regression tests for data-plane readiness and port-scoped preflight."""

from __future__ import annotations

import errno
import inspect
import socket
import subprocess
from contextlib import contextmanager
from dataclasses import replace
from types import SimpleNamespace

import httpx
import pytest
from framework import lifecycle, network_probe
from framework.config import SdkE2EConfig
from framework.lifecycle import (
    MIN_DATA_PLANE_PROBE_TIMEOUT,
    is_transient_data_plane_error,
    wait_until_sandbox_data_plane_ready,
)
from framework.trace import TraceCollector

from cases.network import test_port_scoped_allow
from cases.templates import test_host_aliases

pytestmark = pytest.mark.framework


class _FakeClock:
    def __init__(self, start: float = 100.0) -> None:
        self.now = start
        self.sleeps: list[float] = []

    def monotonic(self) -> float:
        return self.now

    def sleep(self, seconds: float) -> None:
        self.sleeps.append(seconds)
        self.now += seconds


class _ScriptedSandbox:
    def __init__(self, outcomes: list[object], *, sandbox_id: str = "sbx-test") -> None:
        self.sandbox_id = sandbox_id
        self._outcomes = list(outcomes)
        self.calls: list[tuple[str, float]] = []
        self.commands = self

    def run(self, cmd: str, *, timeout: float) -> SimpleNamespace:
        self.calls.append((cmd, timeout))
        outcome = self._outcomes.pop(0)
        if isinstance(outcome, BaseException):
            raise outcome
        return outcome


def _install_clock(monkeypatch: pytest.MonkeyPatch, start: float = 100.0) -> _FakeClock:
    clock = _FakeClock(start=start)
    monkeypatch.setattr(lifecycle.time, "monotonic", clock.monotonic)
    monkeypatch.setattr(lifecycle.time, "sleep", clock.sleep)
    return clock


@pytest.mark.parametrize(
    "exc",
    [
        RuntimeError("command failed: HTTP 502: Bad Gateway"),
        RuntimeError("command failed: HTTP 503: Service Unavailable"),
        RuntimeError("command failed: HTTP 504: Gateway Timeout"),
        RuntimeError("unavailable: upstream connect error"),
        RuntimeError("dial tcp 10.0.0.1:49983: connect: connection refused"),
        RuntimeError("Connect stream ended with a partial message"),
        RuntimeError("process stream ended without EndEvent"),
        httpx.ConnectError("Connection refused"),
        httpx.ReadTimeout("timed out"),
        httpx.RemoteProtocolError("peer closed connection"),
    ],
)
def test_wait_until_sandbox_data_plane_ready_retries_transient_errors(
    monkeypatch: pytest.MonkeyPatch,
    exc: BaseException,
) -> None:
    clock = _install_clock(monkeypatch)
    sb = _ScriptedSandbox([exc, SimpleNamespace(exit_code=0, stdout="", stderr="")])

    wait_until_sandbox_data_plane_ready(sb, timeout=30.0, command_timeout=10.0)

    assert len(sb.calls) == 2
    assert [cmd for cmd, _ in sb.calls] == ["true", "true"]
    assert clock.sleeps == [0.25]


@pytest.mark.parametrize(
    "exc",
    [
        RuntimeError("command failed: HTTP 400: bad request"),
        RuntimeError("command failed: HTTP 401: unauthorized"),
        RuntimeError("command failed: HTTP 403: forbidden"),
        RuntimeError("command failed: HTTP 404: sandbox not found"),
    ],
)
def test_wait_until_sandbox_data_plane_ready_reraises_non_transient_errors(
    monkeypatch: pytest.MonkeyPatch,
    exc: RuntimeError,
) -> None:
    clock = _install_clock(monkeypatch)
    sb = _ScriptedSandbox([exc, SimpleNamespace(exit_code=0, stdout="", stderr="")])

    assert not is_transient_data_plane_error(exc)
    with pytest.raises(RuntimeError) as raised:
        wait_until_sandbox_data_plane_ready(sb, timeout=30.0, command_timeout=10.0)

    assert raised.value is exc
    assert len(sb.calls) == 1
    assert clock.sleeps == []


def test_wait_until_sandbox_data_plane_ready_clamps_timeout_and_backoff(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    clock = _install_clock(monkeypatch, start=0.0)

    class _SlowFailingSandbox:
        sandbox_id = "sbx-slow"

        def __init__(self) -> None:
            self.timeouts: list[float] = []
            self.commands = self

        def run(self, _cmd: str, *, timeout: float) -> SimpleNamespace:
            self.timeouts.append(timeout)
            clock.now += min(1.5, timeout)
            raise httpx.ConnectError("Connection refused")

    sb = _SlowFailingSandbox()

    with pytest.raises(AssertionError, match="sbx-slow data plane did not become ready"):
        wait_until_sandbox_data_plane_ready(sb, timeout=5.0, command_timeout=10.0)

    assert sb.timeouts, "expected at least one probe attempt"
    assert all(0.1 <= t <= 5.0 for t in sb.timeouts)
    assert clock.now <= 5.0 + 1e-6
    # Exponential backoff starts at 0.25s and grows without overshooting deadline.
    assert clock.sleeps[0] == 0.25
    assert all(s > 0 for s in clock.sleeps)


def test_read_etc_hosts_recovers_after_502_then_fails_fast_on_nonzero_exit(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    clock = _install_clock(monkeypatch)
    sb = _ScriptedSandbox(
        [
            RuntimeError("command failed: HTTP 502"),
            httpx.ConnectError("Connection refused"),
            SimpleNamespace(exit_code=0, stdout="", stderr=""),
            SimpleNamespace(exit_code=1, stdout="", stderr="No such file"),
        ]
    )

    with pytest.raises(AssertionError, match=r"reading /etc/hosts failed \(exit=1\)"):
        test_host_aliases._read_etc_hosts(sb)

    assert [cmd for cmd, _ in sb.calls] == ["true", "true", "true", "cat /etc/hosts"]
    assert clock.sleeps == [0.25, 0.5]


def test_read_etc_hosts_caps_readiness_timeout_below_sandbox_ttl(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    monkeypatch.setenv("PYTEST_XDIST_WORKER_COUNT", "8")
    observed: dict[str, float] = {}

    def _fake_wait(_sb, *, timeout: float, command_timeout: float) -> None:
        observed["timeout"] = timeout
        observed["command_timeout"] = command_timeout

    monkeypatch.setattr(
        test_host_aliases, "wait_until_sandbox_data_plane_ready", _fake_wait
    )
    sb = _ScriptedSandbox(
        [SimpleNamespace(exit_code=0, stdout="10.0.0.8 registry.internal\n", stderr="")]
    )

    content = test_host_aliases._read_etc_hosts(sb, sandbox_ttl=120)

    assert content == "10.0.0.8 registry.internal\n"
    assert observed["timeout"] == 86.25
    assert observed["command_timeout"] == 10.0
    assert sb.calls == [("cat /etc/hosts", 30.0)]


def test_port_target_does_not_depend_on_sdk_sandbox_and_probes_tcp_udp(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    sig = inspect.signature(test_port_scoped_allow.port_target.__wrapped__)
    assert "sdk_sandbox" not in sig.parameters

    monkeypatch.setattr(test_port_scoped_allow, "node_ipv4", lambda: "127.0.0.1")
    gen = test_port_scoped_allow.port_target.__wrapped__()
    host, port = next(gen)
    try:
        assert host == "127.0.0.1"
        assert port > 0
    finally:
        with pytest.raises(StopIteration):
            next(gen)


def _tcp_result(output: str, *, exit_code: int = 0) -> SimpleNamespace:
    return SimpleNamespace(exit_code=exit_code, stdout=output + "\n", stderr="")


def test_tcp_default_keeps_command_timeout_headroom() -> None:
    seen: list[tuple[str, float]] = []

    class _RecordingSandbox:
        def run_command(self, cmd: str, *, timeout: float) -> SimpleNamespace:
            seen.append((cmd, timeout))
            return _tcp_result("FAIL:11")

    cfg = SimpleNamespace(network_probe_timeout=5, command_timeout=30)
    result = test_port_scoped_allow._tcp(_RecordingSandbox(), cfg, "127.0.0.1", 43210)

    assert result.stdout.strip() == "FAIL:11"
    assert len(seen) == 1
    cmd, cmd_timeout = seen[0]
    assert "settimeout(5)" in cmd
    assert cmd_timeout == 30


def test_positive_tcp_probe_retries_refused_and_timed_out_only_while_listener_lives(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    results = iter([_tcp_result("FAIL:111"), _tcp_result("FAIL:110"), _tcp_result("OK")])
    events: list[str] = []
    now = [0.0]

    monkeypatch.setattr(
        test_port_scoped_allow, "_tcp", lambda *_args, **_kwargs: next(results)
    )
    monkeypatch.setattr(
        test_port_scoped_allow,
        "_assert_local_tcp_listener",
        lambda *_args: events.append("listener"),
    )
    monkeypatch.setattr(test_port_scoped_allow.time, "monotonic", lambda: now[0])

    def _sleep(seconds: float) -> None:
        events.append("sleep")
        now[0] += seconds

    monkeypatch.setattr(test_port_scoped_allow.time, "sleep", _sleep)

    test_port_scoped_allow._assert_tcp_reachable_with_retry(
        object(),
        SimpleNamespace(network_probe_timeout=5, command_timeout=30),
        "127.0.0.1",
        43210,
    )

    assert events == ["listener", "sleep", "listener", "sleep"]


@pytest.mark.parametrize(
    "output",
    ["FAIL:11", "ERROR:TimeoutError:timed out", "timeout", "", "garbage"],
)
def test_positive_tcp_probe_does_not_retry_other_outputs(
    monkeypatch: pytest.MonkeyPatch,
    output: str,
) -> None:
    listener_checks: list[bool] = []
    sleeps: list[float] = []
    monkeypatch.setattr(
        test_port_scoped_allow,
        "_tcp",
        lambda *_args, **_kwargs: _tcp_result(output),
    )
    monkeypatch.setattr(
        test_port_scoped_allow,
        "_assert_local_tcp_listener",
        lambda *_args: listener_checks.append(True),
    )
    monkeypatch.setattr(test_port_scoped_allow.time, "sleep", sleeps.append)

    with pytest.raises(AssertionError, match="should be reachable"):
        test_port_scoped_allow._assert_tcp_reachable_with_retry(
            object(),
            SimpleNamespace(network_probe_timeout=5, command_timeout=30),
            "127.0.0.1",
            43210,
        )

    assert listener_checks == []
    assert sleeps == []


def test_positive_tcp_probe_does_not_retry_command_failure(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    monkeypatch.setattr(
        test_port_scoped_allow,
        "_tcp",
        lambda *_args, **_kwargs: _tcp_result("FAIL:111", exit_code=1),
    )
    monkeypatch.setattr(
        test_port_scoped_allow,
        "_assert_local_tcp_listener",
        lambda *_args: pytest.fail("must not check listener after command failure"),
    )
    monkeypatch.setattr(
        test_port_scoped_allow.time,
        "sleep",
        lambda _seconds: pytest.fail("must not retry command failure"),
    )

    with pytest.raises(AssertionError, match="expected command exit 0"):
        test_port_scoped_allow._assert_tcp_reachable_with_retry(
            object(),
            SimpleNamespace(network_probe_timeout=5, command_timeout=30),
            "127.0.0.1",
            43210,
        )


def test_positive_tcp_probe_fails_immediately_when_local_listener_dies(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    calls = 0

    def _probe(*_args, **_kwargs):
        nonlocal calls
        calls += 1
        return _tcp_result("FAIL:111")

    monkeypatch.setattr(test_port_scoped_allow, "_tcp", _probe)
    monkeypatch.setattr(
        test_port_scoped_allow,
        "_assert_local_tcp_listener",
        lambda *_args: (_ for _ in ()).throw(AssertionError("listener died")),
    )
    monkeypatch.setattr(
        test_port_scoped_allow.time,
        "sleep",
        lambda _seconds: pytest.fail("must not sleep after listener death"),
    )

    with pytest.raises(AssertionError, match="listener died"):
        test_port_scoped_allow._assert_tcp_reachable_with_retry(
            object(),
            SimpleNamespace(network_probe_timeout=5, command_timeout=30),
            "127.0.0.1",
            43210,
        )
    assert calls == 1


def test_positive_tcp_probe_stops_at_bounded_deadline(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    now = [0.0]
    started_at: list[float] = []
    observed_timeouts: list[tuple[float, float]] = []

    def _probe(*_args, timeout: float, command_timeout: float, **_kwargs):
        started_at.append(now[0])
        observed_timeouts.append((timeout, command_timeout))
        now[0] += min(0.4, command_timeout)
        return _tcp_result("FAIL:110")

    monkeypatch.setattr(test_port_scoped_allow, "_tcp", _probe)
    monkeypatch.setattr(
        test_port_scoped_allow, "_assert_local_tcp_listener", lambda *_args: None
    )
    monkeypatch.setattr(test_port_scoped_allow.time, "monotonic", lambda: now[0])
    monkeypatch.setattr(
        test_port_scoped_allow.time,
        "sleep",
        lambda seconds: now.__setitem__(0, now[0] + seconds),
    )

    with pytest.raises(AssertionError, match="should be reachable"):
        test_port_scoped_allow._assert_tcp_reachable_with_retry(
            object(),
            SimpleNamespace(network_probe_timeout=5, command_timeout=30),
            "127.0.0.1",
            43210,
        )

    assert now[0] == pytest.approx(test_port_scoped_allow._POSITIVE_TCP_RETRY_SECONDS)
    assert len(started_at) >= 1
    assert all(
        started < test_port_scoped_allow._POSITIVE_TCP_RETRY_SECONDS
        for started in started_at
    )
    for sock_t, cmd_t in observed_timeouts:
        assert MIN_DATA_PLANE_PROBE_TIMEOUT <= sock_t <= cmd_t
    # First attempt has full 3s budget, so guest socket timeout stays below RPC timeout.
    assert observed_timeouts[0][0] < observed_timeouts[0][1]


def test_positive_tcp_probe_skips_dead_end_sleep_and_sub_floor_attempt(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    now = [0.0]
    sleeps: list[float] = []
    calls = 0

    def _probe(*_args, timeout: float, command_timeout: float, **_kwargs):
        nonlocal calls
        calls += 1
        assert MIN_DATA_PLANE_PROBE_TIMEOUT <= timeout <= command_timeout
        # Leave less than MIN_DATA_PLANE_PROBE_TIMEOUT before the 3s deadline.
        now[0] = (
            test_port_scoped_allow._POSITIVE_TCP_RETRY_SECONDS
            - (MIN_DATA_PLANE_PROBE_TIMEOUT / 2.0)
        )
        return _tcp_result("FAIL:111")

    monkeypatch.setattr(test_port_scoped_allow, "_tcp", _probe)
    monkeypatch.setattr(
        test_port_scoped_allow, "_assert_local_tcp_listener", lambda *_args: None
    )
    monkeypatch.setattr(test_port_scoped_allow.time, "monotonic", lambda: now[0])
    monkeypatch.setattr(test_port_scoped_allow.time, "sleep", sleeps.append)

    with pytest.raises(AssertionError, match="should be reachable"):
        test_port_scoped_allow._assert_tcp_reachable_with_retry(
            object(),
            SimpleNamespace(network_probe_timeout=5, command_timeout=30),
            "127.0.0.1",
            43210,
        )

    assert calls == 1
    assert sleeps == []


@pytest.mark.parametrize(
    "exc",
    [
        RuntimeError("command failed: HTTP 502: Bad Gateway"),
        httpx.ConnectError("Connection refused"),
    ],
)
def test_positive_tcp_probe_retries_transient_data_plane_errors_until_ok(
    monkeypatch: pytest.MonkeyPatch,
    exc: BaseException,
) -> None:
    outcomes: list[object] = [exc, _tcp_result("OK")]
    sleeps: list[float] = []
    now = [0.0]

    def _probe(*_args, **_kwargs):
        outcome = outcomes.pop(0)
        if isinstance(outcome, BaseException):
            raise outcome
        return outcome

    def _sleep(seconds: float) -> None:
        sleeps.append(seconds)
        now[0] += seconds

    monkeypatch.setattr(test_port_scoped_allow, "_tcp", _probe)
    monkeypatch.setattr(
        test_port_scoped_allow,
        "_assert_local_tcp_listener",
        lambda *_args: pytest.fail("must not check listener on transient data-plane RPC error"),
    )
    monkeypatch.setattr(test_port_scoped_allow.time, "monotonic", lambda: now[0])
    monkeypatch.setattr(test_port_scoped_allow.time, "sleep", _sleep)

    test_port_scoped_allow._assert_tcp_reachable_with_retry(
        object(),
        SimpleNamespace(network_probe_timeout=5, command_timeout=30),
        "127.0.0.1",
        43210,
    )

    assert sleeps == [test_port_scoped_allow._POSITIVE_TCP_RETRY_INTERVAL]


def test_positive_tcp_probe_reraises_last_transient_error_at_deadline(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    now = [0.0]
    calls = 0

    def _probe(*_args, command_timeout: float, **_kwargs):
        nonlocal calls
        calls += 1
        now[0] += min(1.0, command_timeout)
        raise RuntimeError(f"command failed: HTTP 503 attempt {calls}")

    monkeypatch.setattr(test_port_scoped_allow, "_tcp", _probe)
    monkeypatch.setattr(test_port_scoped_allow.time, "monotonic", lambda: now[0])
    monkeypatch.setattr(
        test_port_scoped_allow.time,
        "sleep",
        lambda seconds: now.__setitem__(0, now[0] + seconds),
    )

    with pytest.raises(RuntimeError, match=r"HTTP 503 attempt [23]"):
        test_port_scoped_allow._assert_tcp_reachable_with_retry(
            object(),
            SimpleNamespace(network_probe_timeout=5, command_timeout=30),
            "127.0.0.1",
            43210,
        )

    assert calls >= 2
    assert now[0] <= test_port_scoped_allow._POSITIVE_TCP_RETRY_SECONDS + 1e-6


def test_positive_tcp_probe_does_not_retry_non_transient_runtime_error(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    exc = RuntimeError("command failed: HTTP 404: sandbox not found")
    sleeps: list[float] = []

    monkeypatch.setattr(
        test_port_scoped_allow,
        "_tcp",
        lambda *_args, **_kwargs: (_ for _ in ()).throw(exc),
    )
    monkeypatch.setattr(test_port_scoped_allow.time, "sleep", sleeps.append)

    with pytest.raises(RuntimeError) as raised:
        test_port_scoped_allow._assert_tcp_reachable_with_retry(
            object(),
            SimpleNamespace(network_probe_timeout=5, command_timeout=30),
            "127.0.0.1",
            43210,
        )

    assert raised.value is exc
    assert sleeps == []


def test_verified_port_target_preflights_once_with_explicit_host_allow(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    created_targets: list[tuple[str, ...]] = []

    class _FakeControl:
        def run_command(self, cmd: str, *, timeout: int) -> SimpleNamespace:
            if "SOCK_RAW" in cmd:
                return SimpleNamespace(exit_code=0, stdout="OK\n", stderr="")
            if "SOCK_DGRAM" in cmd:
                return SimpleNamespace(exit_code=0, stdout="egress\n", stderr="")
            return SimpleNamespace(exit_code=0, stdout="OK\n", stderr="")

    @contextmanager
    def _fake_restricted(_backend, _config, *targets):
        created_targets.append(targets)
        yield _FakeControl()

    monkeypatch.setattr(test_port_scoped_allow, "_restricted", _fake_restricted)
    monkeypatch.setattr(test_port_scoped_allow, "node_answers_icmp", lambda _host: True)

    cache: dict[tuple[str, str, int], test_port_scoped_allow._PortTargetPreflight] = {}
    cfg = SdkE2EConfig.from_env(cube_template_id="tpl-123")

    first = test_port_scoped_allow.verified_port_target.__wrapped__(
        ("10.0.0.5", 45678), cache, "cubesandbox", cfg
    )
    second = test_port_scoped_allow.verified_port_target.__wrapped__(
        ("10.0.0.5", 45678), cache, "cubesandbox", cfg
    )

    assert first == ("10.0.0.5", 45678, True)
    assert second == ("10.0.0.5", 45678, True)
    assert created_targets == [
        (
            "10.0.0.5:45678:tcp",
            "10.0.0.5:45678:udp",
            "10.0.0.5:icmp",
        )
    ]


def test_verified_port_target_skips_icmp_preflight_when_host_drops_icmp(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    commands_seen: list[str] = []

    class _FakeControl:
        def run_command(self, cmd: str, *, timeout: int) -> SimpleNamespace:
            commands_seen.append(cmd)
            if "SOCK_DGRAM" in cmd:
                return SimpleNamespace(exit_code=0, stdout="egress\n", stderr="")
            return SimpleNamespace(exit_code=0, stdout="OK\n", stderr="")

    @contextmanager
    def _fake_restricted(_backend, _config, *_targets):
        yield _FakeControl()

    monkeypatch.setattr(test_port_scoped_allow, "_restricted", _fake_restricted)
    monkeypatch.setattr(test_port_scoped_allow, "node_answers_icmp", lambda _host: False)

    cache: dict[tuple[str, str, int], test_port_scoped_allow._PortTargetPreflight] = {}
    cfg = SdkE2EConfig.from_env(cube_template_id="tpl-123")

    result = test_port_scoped_allow.verified_port_target.__wrapped__(
        ("10.0.0.5", 45678), cache, "cubesandbox", cfg
    )

    assert result == ("10.0.0.5", 45678, False)
    assert not any("SOCK_RAW" in cmd for cmd in commands_seen)


def test_tcp_accept_server_drains_connections_and_stops() -> None:
    host = "127.0.0.1"
    with test_port_scoped_allow._tcp_accept_server(host) as port:
        for _ in range(256):
            with socket.create_connection((host, port), timeout=1):
                pass

    with pytest.raises(OSError), socket.create_connection((host, port), timeout=0.1):
        pass


def test_port_scoped_gate_skips_missing_capability_and_template() -> None:
    trace = TraceCollector("test_node", verbose=False)
    base_cfg = SdkE2EConfig.from_env(cube_template_id="tpl-123")

    with pytest.raises(pytest.skip.Exception):
        gen = test_port_scoped_allow._gate_port_scoped_case.__wrapped__(
            "unsupported-backend", base_cfg, trace
        )
        next(gen)

    with pytest.raises(pytest.skip.Exception):
        gen = test_port_scoped_allow._gate_port_scoped_case.__wrapped__(
            "cubesandbox", replace(base_cfg, cube_template_id=""), trace
        )
        next(gen)


def test_wait_until_sandbox_data_plane_ready_rejects_nonpositive_command_timeout() -> None:
    sb = _ScriptedSandbox([])
    with pytest.raises(ValueError, match="command_timeout must be > 0"):
        wait_until_sandbox_data_plane_ready(sb, timeout=5.0, command_timeout=0.0)
    assert sb.calls == []


def test_wait_until_sandbox_data_plane_ready_skips_dead_end_sleep_and_missing_exit_code(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    clock = _install_clock(monkeypatch, start=0.0)

    class _MissingExitSandbox:
        sandbox_id = "sbx-missing-exit"

        def __init__(self) -> None:
            self.commands = self
            self.calls = 0

        def run(self, _cmd: str, *, timeout: float) -> SimpleNamespace:
            self.calls += 1
            clock.now += timeout - (MIN_DATA_PLANE_PROBE_TIMEOUT / 2.0)
            return SimpleNamespace(stdout="", stderr="")

    sb = _MissingExitSandbox()
    with pytest.raises(AssertionError, match="exit_code=None"):
        wait_until_sandbox_data_plane_ready(sb, timeout=1.0, command_timeout=1.0)

    assert sb.calls == 1
    assert clock.sleeps == []


def test_read_etc_hosts_rejects_too_small_ttl_and_sub_min_remaining(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    sb = _ScriptedSandbox([])
    with pytest.raises(ValueError, match="sandbox_ttl must exceed 6 seconds"):
        test_host_aliases._read_etc_hosts(sb, sandbox_ttl=6)

    clock = _FakeClock(start=100.0)
    monkeypatch.setattr(test_host_aliases.time, "monotonic", clock.monotonic)

    def _consume_almost_all_budget(_sb, *, timeout: float, command_timeout: float) -> None:
        del timeout, command_timeout
        clock.now = 100.0 + 15.0 - (MIN_DATA_PLANE_PROBE_TIMEOUT / 2.0)

    monkeypatch.setattr(
        test_host_aliases, "wait_until_sandbox_data_plane_ready", _consume_almost_all_budget
    )
    with pytest.raises(AssertionError, match="sandbox TTL budget expired"):
        test_host_aliases._read_etc_hosts(sb, sandbox_ttl=20)
    assert sb.calls == []


def test_verified_port_target_caches_preflight_failure(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    attempts = 0

    @contextmanager
    def _failing_restricted(_backend, _config, *_targets):
        nonlocal attempts
        attempts += 1
        raise AssertionError("control probe failed")
        yield  # pragma: no cover

    monkeypatch.setattr(test_port_scoped_allow, "_restricted", _failing_restricted)
    monkeypatch.setattr(test_port_scoped_allow, "node_answers_icmp", lambda _host: False)

    cache: dict[tuple[str, str, int], test_port_scoped_allow._PortTargetPreflight] = {}
    cfg = SdkE2EConfig.from_env(cube_template_id="tpl-123")

    with pytest.raises(AssertionError, match="control probe failed"):
        test_port_scoped_allow.verified_port_target.__wrapped__(
            ("10.0.0.5", 45678), cache, "cubesandbox", cfg
        )
    with pytest.raises(RuntimeError, match="port_target sandbox preflight failed"):
        test_port_scoped_allow.verified_port_target.__wrapped__(
            ("10.0.0.5", 45678), cache, "cubesandbox", cfg
        )
    assert attempts == 1


def test_verified_port_target_isolates_icmp_preflight_failure_from_tcp_udp(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    attempts = 0

    class _IcmpFailingControl:
        def run_command(self, cmd: str, *, timeout: float) -> SimpleNamespace:
            del timeout
            if "SOCK_RAW" in cmd:
                return SimpleNamespace(exit_code=0, stdout="SETUP:PermissionError:denied\n", stderr="")
            if "SOCK_DGRAM" in cmd:
                return SimpleNamespace(exit_code=0, stdout="egress\n", stderr="")
            return SimpleNamespace(exit_code=0, stdout="OK\n", stderr="")

    @contextmanager
    def _fake_restricted(_backend, _config, *_targets):
        nonlocal attempts
        attempts += 1
        yield _IcmpFailingControl()

    monkeypatch.setattr(test_port_scoped_allow, "_restricted", _fake_restricted)
    monkeypatch.setattr(test_port_scoped_allow, "node_answers_icmp", lambda _host: True)

    cache: dict[tuple[str, str, int], test_port_scoped_allow._PortTargetPreflight] = {}
    cfg = SdkE2EConfig.from_env(cube_template_id="tpl-123")

    # UDP-only caller succeeds despite the ICMP preflight failure.
    assert test_port_scoped_allow.verified_tcp_udp_target.__wrapped__(
        ("10.0.0.5", 45678), cache, "cubesandbox", cfg
    ) == ("10.0.0.5", 45678)

    # ICMP-requiring caller still fails explicitly instead of skipping silently.
    with pytest.raises(RuntimeError, match="ICMP sandbox preflight failed"):
        test_port_scoped_allow.verified_port_target.__wrapped__(
            ("10.0.0.5", 45678), cache, "cubesandbox", cfg
        )

    # Both fixtures share the single cached preflight run.
    assert attempts == 1

    # Reverse order: ICMP failure first still leaves UDP-only caller usable.
    cache_rev: dict[tuple[str, str, int], test_port_scoped_allow._PortTargetPreflight] = {}
    with pytest.raises(RuntimeError, match="ICMP sandbox preflight failed"):
        test_port_scoped_allow.verified_port_target.__wrapped__(
            ("10.0.0.5", 45678), cache_rev, "cubesandbox", cfg
        )
    assert test_port_scoped_allow.verified_tcp_udp_target.__wrapped__(
        ("10.0.0.5", 45678), cache_rev, "cubesandbox", cfg
    ) == ("10.0.0.5", 45678)
    assert attempts == 2


def test_port_target_retries_when_udp_port_is_busy(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    real_udp = test_port_scoped_allow.udp_echo_server
    seen_ports: list[int] = []

    @contextmanager
    def _busy_first_udp(host: str, port: int, payload: str):
        seen_ports.append(port)
        if len(seen_ports) == 1:
            raise OSError(errno.EADDRINUSE, "Address already in use")
        with real_udp(host, port, payload) as bound:
            yield bound

    monkeypatch.setattr(test_port_scoped_allow, "node_ipv4", lambda: "127.0.0.1")
    monkeypatch.setattr(test_port_scoped_allow, "udp_echo_server", _busy_first_udp)

    gen = test_port_scoped_allow.port_target.__wrapped__()
    host, port = next(gen)
    try:
        assert host == "127.0.0.1"
        assert len(seen_ports) == 2
        assert port == seen_ports[1]
    finally:
        with pytest.raises(StopIteration):
            next(gen)


@pytest.mark.parametrize(
    ("outcome", "expected"),
    [
        (SimpleNamespace(returncode=0), True),
        (SimpleNamespace(returncode=1), False),
        (FileNotFoundError("ping missing"), False),
        (subprocess.TimeoutExpired(["ping"], 3), False),
    ],
)
def test_node_answers_icmp_handles_outcomes(
    monkeypatch: pytest.MonkeyPatch,
    outcome: object,
    expected: bool,
) -> None:
    def _fake_run(*_args, **_kwargs):
        if isinstance(outcome, BaseException):
            raise outcome
        return outcome

    monkeypatch.setattr(network_probe.subprocess, "run", _fake_run)
    assert network_probe.node_answers_icmp("10.0.0.5") is expected
