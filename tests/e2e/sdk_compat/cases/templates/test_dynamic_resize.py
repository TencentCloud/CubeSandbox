# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0
"""E2E tests for dynamic post-restore sandbox CPU and memory hotplug resize.

Verifies the full control-plane, data-plane, and lifecycle contract for
templates built with ``max_cpu_count`` / ``max_memory_mb`` and sandboxes
created with ``cpu_count`` / ``memory_mb``:

* Template build validation rejects invalid hotplug ceilings and persists
  ``maxCpu`` / ``maxMemory`` in ``create_request``.
* Sandbox create validation rejects out-of-range or unaligned overrides.
* Baseline sandboxes inherit template boot resources while resized sandboxes
  expose hotplugged vCPUs and memory inside the guest (verified by allocating
  more anonymous RAM than the template's boot memory).
* Resized sandboxes preserve hotplugged CPU, memory, and live in-memory
  workload state across snapshot, rollback, clone, secondary scale-up (with
  scale-down rejection), and pause/resume.

Dynamic VM hotplug resize is x86_64-only; runs against non-x86_64 clusters skip
automatically if template creation reports an unsupported host architecture.
Set ``CUBE_RESIZE_E2E_TEMPLATE_ID`` to reuse a prebuilt 2C/1G->8C/4G template.
"""

from __future__ import annotations

import json
import os
import re
import time
import urllib.error
import urllib.request
import uuid

import pytest
from cubesandbox import Config, Sandbox, Template
from cubesandbox._exceptions import (
    ApiError,
    SandboxNotFoundError,
    TemplateNotFoundError,
)

from cases.templates.test_alias import DEFAULT_IMAGE
from framework.auth import auth_headers
from framework.build_throttle import template_build_slot
from framework.parallel import scale_timeout_for_xdist
from framework.restart_policy import CRASH_COMMAND, restart_status

pytestmark = [
    pytest.mark.e2e,
    pytest.mark.sdk_compat,
    pytest.mark.templates,
    pytest.mark.self_managed_template,
    pytest.mark.p1,
    pytest.mark.slow,
]

DEFAULT_WRITABLE_LAYER_SIZE = "1G"
BOOT_CPU_MCORES = 2000
BOOT_MEMORY_MB = 1024
MAX_CPU_MCORES = 8000
MAX_MEMORY_MB = 4096

RESIZE_CPU_MCORES = 4000
RESIZE_MEMORY_MB = 2048
SCALE_UP_CPU_MCORES = 6000
SCALE_UP_MEMORY_MB = 3072

# Exceeds BOOT_MEMORY_MB (1024 MiB) so resident allocation proves hotplugged RAM
# is genuinely usable by guest processes.
DAEMON_ALLOC_MB = 1200

_MEMTOTAL_RE = re.compile(r"^MemTotal:\s+(\d+)\s+kB$", re.MULTILINE)

_DAEMON_SCRIPT = """\
import hashlib
import os
import signal
import sys
import time

alloc_mb = int(sys.argv[1])
token = sys.argv[2].encode("ascii")
ready_file = sys.argv[3]
status_file = sys.argv[4]

chunk = (token * ((1024 * 1024) // len(token) + 1))[: 1024 * 1024]
blocks = [bytearray(chunk) for _ in range(alloc_mb)]

# Touch every page so the memory is genuinely resident in guest RAM.
digest = hashlib.sha256()
for idx, blk in enumerate(blocks):
    blk[0] = idx & 0xFF
    blk[-1] = (idx * 7) & 0xFF
    digest.update(blk[:64])

expected = digest.hexdigest()
with open(status_file, "w", encoding="ascii") as fh:
    fh.write(f"{os.getpid()}\\n{alloc_mb}\\n{expected}\\n")
with open(ready_file, "w", encoding="ascii") as fh:
    fh.write("ready\\n")

def _verify_and_stop(signum, _frame):
    check = hashlib.sha256()
    for blk in blocks:
        check.update(blk[:64])
    ok = "ok" if check.hexdigest() == expected else "corrupt"
    tmp_verify = status_file + ".verify.tmp"
    with open(tmp_verify, "w", encoding="ascii") as fh:
        fh.write(f"{ok}\\n")
    os.replace(tmp_verify, status_file + ".verify")
    if signum == signal.SIGTERM:
        sys.exit(0)

signal.signal(signal.SIGUSR1, _verify_and_stop)
signal.signal(signal.SIGTERM, _verify_and_stop)

while True:
    time.sleep(1)
"""


def _require_cubesandbox(sdk_backend: str) -> None:
    if sdk_backend != "cubesandbox":
        pytest.skip("dynamic resize template tests only support cubesandbox backend")


def _sdk_config(sdk_e2e_config, *, template_id: str | None = None) -> Config:
    return Config(
        api_url=sdk_e2e_config.cube_api_url,
        template_id=template_id,
        proxy_node_ip=sdk_e2e_config.cube_proxy_node_ip,
        proxy_port=sdk_e2e_config.cube_proxy_port_http,
        sandbox_domain=sdk_e2e_config.cube_sandbox_domain,
    )


def _is_unsupported_arch_error(message: str) -> bool:
    lower = message.lower()
    return ("x86_64" in lower or "amd64" in lower) and (
        "unsupported" in lower or "only supported" in lower
    )


def _wait_template_ready(template_id: str, cfg: Config, timeout: float | None = None):
    if timeout is None:
        timeout = scale_timeout_for_xdist(300)
    deadline = time.monotonic() + timeout
    last_info = None
    while time.monotonic() < deadline:
        try:
            last_info = Template.get(template_id, config=cfg)
            if last_info.status == "READY":
                return last_info
            if last_info.status == "FAILED":
                err = last_info.last_error or ""
                if _is_unsupported_arch_error(err):
                    pytest.skip(f"cluster does not support x86_64 hotplug resize: {err}")
                pytest.fail(
                    f"template {template_id} build failed; last_error={err!r}"
                )
        except TemplateNotFoundError:
            pass
        time.sleep(2)
    pytest.fail(
        f"template {template_id} did not reach READY within {timeout}s; "
        f"last_status={getattr(last_info, 'status', None)!r} "
        f"last_error={getattr(last_info, 'last_error', None)!r}"
    )


def _delete_template_with_retry(template_id: str, cfg: Config, timeout: float = 180) -> None:
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        try:
            Template.delete(template_id, config=cfg)
            return
        except TemplateNotFoundError:
            return
        except ApiError as exc:
            if "in progress" in str(exc).lower() or "in use" in str(exc).lower():
                time.sleep(3)
                continue
            raise


def _delete_snapshot_with_retry(snapshot_id: str, cfg: Config, timeout: float = 120) -> None:
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        try:
            Sandbox.delete_snapshot(snapshot_id, config=cfg)
            return
        except ApiError as exc:
            lower = str(exc).lower()
            if "not found" in lower or "does not exist" in lower:
                return
            if "in use" in lower or "reference" in lower or "referenced" in lower:
                time.sleep(2)
                continue
            raise


def _safe_kill_sandbox(sb: Sandbox) -> None:
    try:
        sb.kill()
    except SandboxNotFoundError:
        pass
    except ApiError as exc:
        if "not found" not in str(exc).lower():
            raise
    finally:
        sb.close()


def _run_ok(sb: Sandbox, cmd: str, *, timeout: int = 30) -> str:
    res = sb.commands.run(cmd, timeout=timeout)
    assert res.exit_code == 0, (
        f"command failed (exit={res.exit_code}): {cmd}\n"
        f"stdout={res.stdout!r}\nstderr={res.stderr!r}"
    )
    return res.stdout


def _guest_vcpus_and_mem_mb(sb: Sandbox, *, timeout: int = 30) -> tuple[int, int]:
    out = _run_ok(sb, "nproc && grep '^MemTotal:' /proc/meminfo", timeout=timeout)
    lines = [line.strip() for line in out.strip().splitlines() if line.strip()]
    vcpus = int(lines[0])
    match = _MEMTOTAL_RE.search(out)
    assert match is not None, f"MemTotal missing from /proc/meminfo output: {out!r}"
    mem_mb = int(match.group(1)) // 1024
    return vcpus, mem_mb


def _assert_guest_cgroup_limits(
    sb: Sandbox,
    *,
    expected_cpu_mcores: int,
    expected_mem_mb: int,
    timeout: int = 30,
) -> None:
    """Verify container and envd child cgroups already reflect the resized spec."""
    out = _run_ok(
        sb,
        "printf 'cpu.max=%s\\n' \"$(cat /sys/fs/cgroup/cpu.max 2>/dev/null || echo missing)\"; "
        "printf 'memory.max=%s\\n' \"$(cat /sys/fs/cgroup/memory.max 2>/dev/null || echo missing)\"; "
        "printf 'user.memory.max=%s\\n' \"$(cat /sys/fs/cgroup/user/memory.max 2>/dev/null || echo missing)\"",
        timeout=timeout,
    )
    kv = dict(line.split("=", 1) for line in out.strip().splitlines() if "=" in line)

    cpu_max = kv.get("cpu.max", "").strip()
    if cpu_max not in ("", "missing") and not cpu_max.startswith("max "):
        quota_str, period_str = cpu_max.split()[:2]
        quota, period = int(quota_str), int(period_str)
        expected_quota = (expected_cpu_mcores * period) // 1000
        assert quota == expected_quota, (
            f"container cgroup cpu.max={cpu_max!r}, expected quota {expected_quota}"
        )

    mem_max = kv.get("memory.max", "").strip()
    if mem_max not in ("", "missing", "max"):
        expected_bytes = expected_mem_mb * 1024 * 1024
        assert int(mem_max) == expected_bytes, (
            f"container cgroup memory.max={mem_max!r}, expected {expected_bytes}"
        )

    user_mem_max = kv.get("user.memory.max", "").strip()
    if user_mem_max not in ("", "missing", "max"):
        min_user_bytes = (expected_mem_mb - 320) * 1024 * 1024
        assert int(user_mem_max) >= min_user_bytes, (
            f"envd user cgroup memory.max={user_mem_max!r} stayed below {min_user_bytes}"
        )


def _trigger_crash_and_wait_restart(
    sb: Sandbox,
    *,
    timeout: float,
    command_timeout: int,
) -> None:
    """Crash the guest via sysrq and wait until Restart completes and envd answers."""
    try:
        sb.commands.run(CRASH_COMMAND, timeout=min(command_timeout, 15))
    except Exception:
        # Channel drop while the guest crashes is expected.
        pass

    deadline = time.monotonic() + timeout
    last_status = None
    while time.monotonic() < deadline:
        try:
            last_status = restart_status(sb.get_info())
        except Exception:
            last_status = None
        if (
            last_status
            and int(last_status.get("restartCount") or 0) >= 1
            and str(last_status.get("restartState") or "").lower() == "running"
        ):
            try:
                res = sb.commands.run("echo restarted", timeout=min(command_timeout, 15))
                if res.exit_code == 0 and res.stdout.strip() == "restarted":
                    return
            except Exception:
                pass
        time.sleep(2)
    pytest.fail(
        f"sandbox {sb.sandbox_id} did not finish restart within {timeout}s; "
        f"last_restart_status={last_status!r}"
    )


def _start_memory_daemon(sb: Sandbox, *, alloc_mb: int, token: str, timeout: int = 60) -> int:
    sb.files.write("/tmp/mem_daemon.py", _DAEMON_SCRIPT)
    _run_ok(
        sb,
        "rm -f /tmp/mem_daemon.ready /tmp/mem_daemon.status /tmp/mem_daemon.status.verify /tmp/mem_daemon.pid /tmp/mem_daemon.log; "
        f"nohup python3 -u /tmp/mem_daemon.py {alloc_mb} {token} "
        "/tmp/mem_daemon.ready /tmp/mem_daemon.status >/tmp/mem_daemon.log 2>&1 </dev/null & "
        "printf '%s\\n' $! >/tmp/mem_daemon.pid",
        timeout=timeout,
    )
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        check = sb.commands.run(
            "test -s /tmp/mem_daemon.ready && cat /tmp/mem_daemon.status",
            timeout=15,
        )
        if check.exit_code == 0 and check.stdout.strip():
            pid = int(check.stdout.strip().splitlines()[0])
            return pid
        alive = sb.commands.run(
            "P=$(cat /tmp/mem_daemon.pid 2>/dev/null); "
            "[ -n \"$P\" ] && kill -0 \"$P\" 2>/dev/null && "
            "! grep -q '^State:[[:space:]]*Z' \"/proc/$P/status\" 2>/dev/null",
            timeout=15,
        )
        if alive.exit_code != 0:
            break
        time.sleep(0.5)
    diag = sb.commands.run(
        "echo '---LS---'; ls -la /tmp/mem_daemon* 2>&1 || true; "
        "echo '---PID---'; cat /tmp/mem_daemon.pid 2>&1 || true; "
        "echo '---PROC---'; P=$(cat /tmp/mem_daemon.pid 2>/dev/null); "
        "[ -n \"$P\" ] && grep -E '^(Name|State|PPid|VmSize|VmRSS):' /proc/$P/status 2>&1 || true; "
        "echo '---CGROUP---'; cat /proc/self/cgroup 2>&1 || true; "
        "head -n 5 /sys/fs/cgroup/memory.max /sys/fs/cgroup/memory.high /sys/fs/cgroup/memory.events /sys/fs/cgroup/user/memory.max /sys/fs/cgroup/user/memory.events 2>&1 || true; "
        "echo '---DMESG---'; dmesg 2>&1 | grep -iE 'oom|kill|memory' | tail -n 10 || true; "
        "echo '---LOG---'; cat /tmp/mem_daemon.log 2>/dev/null || true; "
        "echo '---MEMINFO---'; head -n 5 /proc/meminfo || true",
        timeout=15,
    ).stdout
    pytest.fail(f"memory daemon did not become ready within {timeout}s;\n{diag}")


def _verify_memory_daemon(sb: Sandbox, expected_pid: int, *, timeout: int = 30) -> None:
    out = _run_ok(
        sb,
        f"rm -f /tmp/mem_daemon.status.verify /tmp/mem_daemon.status.verify.tmp && "
        f"kill -0 {expected_pid} && "
        f"kill -USR1 {expected_pid} && "
        f"for i in $(seq 1 30); do [ -s /tmp/mem_daemon.status.verify ] && break; sleep 0.2; done && "
        f"cat /tmp/mem_daemon.status.verify",
        timeout=timeout,
    )
    assert out.strip() == "ok", f"daemon checksum verification failed: {out!r}"


def _resize_fixture_identity(worker: str | None = None) -> tuple[str, dict[str, str]]:
    """Return a worker-scoped build name and env tag for module fixture isolation."""
    worker = worker or os.environ.get("PYTEST_XDIST_WORKER") or "serial"
    return (
        f"e2e-resize-{worker}-{uuid.uuid4().hex[:8]}",
        {"SDK_E2E_RESIZE_FIXTURE_WORKER": worker},
    )


@pytest.fixture(scope="module")
def resize_template_id(request, sdk_e2e_config):
    """Build (or reuse) a single 2C/1G -> 8C/4G template for the module."""
    if not request.config.getoption("--run-e2e"):
        pytest.skip("live SDK E2E disabled; pass --run-e2e to run")
    if "cubesandbox" not in sdk_e2e_config.backends:
        pytest.skip("dynamic resize template tests only support cubesandbox backend")

    reused = os.environ.get("CUBE_RESIZE_E2E_TEMPLATE_ID")
    cfg = _sdk_config(sdk_e2e_config)
    if reused:
        _wait_template_ready(reused, cfg)
        yield reused
        return

    image = os.environ.get("CUBE_TEMPLATE_E2E_IMAGE") or DEFAULT_IMAGE
    # A module-scoped fixture is instantiated once per xdist worker. Tag both
    # the template name and container env with the worker ID so each worker's
    # template definition and request stay distinct and traceable while keeping
    # module reuse within that worker (and sharing the base rootfs artifact).
    name, worker_env = _resize_fixture_identity()
    created_id = None
    try:
        with template_build_slot(label="dynamic_resize_template"):
            try:
                job = Template.build(
                    name=name,
                    image=image,
                    writable_layer_size=os.environ.get(
                        "CUBE_TEMPLATE_E2E_WRITABLE_LAYER_SIZE",
                        DEFAULT_WRITABLE_LAYER_SIZE,
                    ),
                    exposed_ports=[49983, 49999],
                    probe_port=49999,
                    probe_path="/health",
                    cpu_count=BOOT_CPU_MCORES,
                    memory_mb=BOOT_MEMORY_MB,
                    max_cpu_count=MAX_CPU_MCORES,
                    max_memory_mb=MAX_MEMORY_MB,
                    envs=worker_env,
                    config=cfg,
                )
            except ApiError as exc:
                if _is_unsupported_arch_error(str(exc)):
                    pytest.skip(f"cluster does not support x86_64 hotplug resize: {exc}")
                raise
            created_id = job.template_id
            detail = _wait_template_ready(created_id, cfg)

        req = detail.create_request or {}
        annotations = req.get("annotations") or {}
        assert annotations.get("cube.master.vm.max_cpu") == str(MAX_CPU_MCORES // 1000), annotations
        assert annotations.get("cube.master.vm.max_memory_mb") == str(MAX_MEMORY_MB), annotations
        yield created_id
    finally:
        if created_id:
            _delete_template_with_retry(created_id, cfg)


@pytest.mark.parametrize(
    ("case_name", "kwargs"),
    [
        ("max_cpu_below_boot", {"cpu_count": 2000, "memory_mb": 1024, "max_cpu_count": 1000}),
        ("max_cpu_fractional", {"cpu_count": 2000, "memory_mb": 1024, "max_cpu_count": 2500}),
        ("max_memory_below_boot", {"cpu_count": 2000, "memory_mb": 1024, "max_memory_mb": 512}),
        ("max_memory_unaligned_delta", {"cpu_count": 2000, "memory_mb": 1024, "max_memory_mb": 1100}),
    ],
)
def test_template_build_rejects_invalid_hotplug_limits(
    sdk_backend,
    sdk_e2e_config,
    case_name,
    kwargs,
):
    """CubeAPI rejects invalid maxCpu / maxMemory specifications before building."""
    _require_cubesandbox(sdk_backend)
    cfg = _sdk_config(sdk_e2e_config)
    image = os.environ.get("CUBE_TEMPLATE_E2E_IMAGE") or DEFAULT_IMAGE
    with pytest.raises(ApiError) as exc_info:
        Template.build(
            name=f"e2e-resize-bad-{case_name}-{uuid.uuid4().hex[:6]}",
            image=image,
            writable_layer_size=DEFAULT_WRITABLE_LAYER_SIZE,
            config=cfg,
            **kwargs,
        )
    assert exc_info.value.status_code == 400, (
        f"expected HTTP 400 for {case_name}, got {exc_info.value}"
    )


@pytest.mark.parametrize(
    ("case_name", "kwargs"),
    [
        ("cpu_below_boot", {"cpu_count": 1000}),
        ("cpu_above_max", {"cpu_count": MAX_CPU_MCORES + 1000}),
        ("cpu_fractional", {"cpu_count": 3500}),
        ("memory_below_boot", {"memory_mb": 512}),
        ("memory_above_max", {"memory_mb": MAX_MEMORY_MB + 1024}),
        ("memory_unaligned_delta", {"memory_mb": BOOT_MEMORY_MB + 64}),
    ],
)
def test_sandbox_create_rejects_invalid_resource_overrides(
    sdk_backend,
    sdk_e2e_config,
    resize_template_id,
    case_name,
    kwargs,
):
    """CubeAPI rejects out-of-range or unaligned per-sandbox CPU/memory requests."""
    _require_cubesandbox(sdk_backend)
    cfg = _sdk_config(sdk_e2e_config, template_id=resize_template_id)
    with pytest.raises(ApiError) as exc_info:
        Sandbox.create(
            template=resize_template_id,
            timeout=sdk_e2e_config.create_timeout,
            config=cfg,
            **kwargs,
        )
    assert exc_info.value.status_code == 400, (
        f"expected HTTP 400 for {case_name}, got {exc_info.value}"
    )


def test_baseline_and_resized_sandbox_resources(
    sdk_backend,
    sdk_e2e_config,
    resize_template_id,
):
    """Default create inherits boot resources; resized create exposes hotplugged vCPUs and RAM."""
    _require_cubesandbox(sdk_backend)
    cfg = _sdk_config(sdk_e2e_config, template_id=resize_template_id)
    baseline = None
    resized = None
    try:
        baseline = Sandbox.create(
            template=resize_template_id,
            timeout=sdk_e2e_config.create_timeout,
            config=cfg,
        )
        base_info = baseline.get_info()
        assert base_info.cpu_count == BOOT_CPU_MCORES // 1000
        assert base_info.memory_mb == BOOT_MEMORY_MB
        base_vcpus, base_mem_mb = _guest_vcpus_and_mem_mb(
            baseline, timeout=sdk_e2e_config.command_timeout
        )
        assert base_vcpus == BOOT_CPU_MCORES // 1000
        assert 700 <= base_mem_mb <= BOOT_MEMORY_MB + 64

        resized = Sandbox.create(
            template=resize_template_id,
            timeout=sdk_e2e_config.create_timeout,
            cpu_count=RESIZE_CPU_MCORES,
            memory_mb=RESIZE_MEMORY_MB,
            config=cfg,
        )
        # Immediately verify synchronous cgroup update before any follow-up calls
        # so a regressed async race or stale envd child limit fails deterministically.
        _assert_guest_cgroup_limits(
            resized,
            expected_cpu_mcores=RESIZE_CPU_MCORES,
            expected_mem_mb=RESIZE_MEMORY_MB,
            timeout=sdk_e2e_config.command_timeout,
        )
        resized_info = resized.get_info()
        assert resized_info.cpu_count == RESIZE_CPU_MCORES // 1000
        assert resized_info.memory_mb == RESIZE_MEMORY_MB
        vcpus, mem_mb = _guest_vcpus_and_mem_mb(
            resized, timeout=sdk_e2e_config.command_timeout
        )
        assert vcpus == RESIZE_CPU_MCORES // 1000
        assert mem_mb >= RESIZE_MEMORY_MB - 320, (
            f"expected hotplugged MemTotal near {RESIZE_MEMORY_MB} MiB, got {mem_mb} MiB"
        )

        # Allocate and touch more anonymous memory than BOOT_MEMORY_MB (1024 MiB).
        pid = _start_memory_daemon(resized, alloc_mb=DAEMON_ALLOC_MB, token="resize-smoke")
        _verify_memory_daemon(resized, pid, timeout=sdk_e2e_config.command_timeout)
    finally:
        for sb in (resized, baseline):
            if sb is not None:
                _safe_kill_sandbox(sb)


def test_single_dimension_cpu_only_and_memory_only_resize(
    sdk_backend,
    sdk_e2e_config,
    resize_template_id,
):
    """Memory-only (nb_cpus=0) and CPU-only (cpu_only=true) resizes each apply cleanly."""
    _require_cubesandbox(sdk_backend)
    cfg = _sdk_config(sdk_e2e_config, template_id=resize_template_id)
    mem_only = None
    cpu_only = None
    try:
        # 1. Memory-only resize (2C/1G -> 2C/2G): exercises online_memory without CPU hotplug.
        mem_only = Sandbox.create(
            template=resize_template_id,
            timeout=sdk_e2e_config.create_timeout,
            memory_mb=RESIZE_MEMORY_MB,
            config=cfg,
        )
        _assert_guest_cgroup_limits(
            mem_only,
            expected_cpu_mcores=BOOT_CPU_MCORES,
            expected_mem_mb=RESIZE_MEMORY_MB,
            timeout=sdk_e2e_config.command_timeout,
        )
        m_info = mem_only.get_info()
        assert m_info.cpu_count == BOOT_CPU_MCORES // 1000
        assert m_info.memory_mb == RESIZE_MEMORY_MB
        m_vcpus, m_mem_mb = _guest_vcpus_and_mem_mb(
            mem_only, timeout=sdk_e2e_config.command_timeout
        )
        assert m_vcpus == BOOT_CPU_MCORES // 1000
        assert m_mem_mb >= RESIZE_MEMORY_MB - 320, (
            f"memory-only resize MemTotal={m_mem_mb} MiB, expected near {RESIZE_MEMORY_MB} MiB"
        )
        pid = _start_memory_daemon(mem_only, alloc_mb=DAEMON_ALLOC_MB, token="mem-only")
        _verify_memory_daemon(mem_only, pid, timeout=sdk_e2e_config.command_timeout)

        # 2. CPU-only resize (2C/1G -> 4C/1G): exercises CPU hotplug without memory hotplug.
        cpu_only = Sandbox.create(
            template=resize_template_id,
            timeout=sdk_e2e_config.create_timeout,
            cpu_count=RESIZE_CPU_MCORES,
            config=cfg,
        )
        _assert_guest_cgroup_limits(
            cpu_only,
            expected_cpu_mcores=RESIZE_CPU_MCORES,
            expected_mem_mb=BOOT_MEMORY_MB,
            timeout=sdk_e2e_config.command_timeout,
        )
        c_info = cpu_only.get_info()
        assert c_info.cpu_count == RESIZE_CPU_MCORES // 1000
        assert c_info.memory_mb == BOOT_MEMORY_MB
        c_vcpus, c_mem_mb = _guest_vcpus_and_mem_mb(
            cpu_only, timeout=sdk_e2e_config.command_timeout
        )
        assert c_vcpus == RESIZE_CPU_MCORES // 1000
        assert 700 <= c_mem_mb <= BOOT_MEMORY_MB + 64
    finally:
        for sb in (cpu_only, mem_only):
            if sb is not None:
                _safe_kill_sandbox(sb)


def test_fractional_boot_cpu_without_max_cpu_rejects_cpu_increase(
    sdk_backend,
    sdk_e2e_config,
):
    """A fractional-CPU template without max_cpu must reject whole-vCPU increases."""
    _require_cubesandbox(sdk_backend)
    cfg = _sdk_config(sdk_e2e_config)
    image = os.environ.get("CUBE_TEMPLATE_E2E_IMAGE") or DEFAULT_IMAGE
    template_id = None
    sb = None
    try:
        with template_build_slot(label="dynamic_resize_fractional_boot_cpu"):
            job = Template.build(
                name=f"e2e-frac-cpu-{uuid.uuid4().hex[:8]}",
                image=image,
                writable_layer_size=os.environ.get(
                    "CUBE_TEMPLATE_E2E_WRITABLE_LAYER_SIZE",
                    DEFAULT_WRITABLE_LAYER_SIZE,
                ),
                exposed_ports=[49983, 49999],
                probe_port=49999,
                probe_path="/health",
                cpu_count=500,
                memory_mb=BOOT_MEMORY_MB,
                config=cfg,
            )
            template_id = job.template_id
            _wait_template_ready(template_id, cfg)

        tpl_cfg = _sdk_config(sdk_e2e_config, template_id=template_id)

        # Even though the VM boots with ceil(500m)=1 vCPU, max_cpu was not
        # configured so raising container CPU quota to 1000m must be rejected.
        with pytest.raises(ApiError) as exc_info:
            Sandbox.create(
                template=template_id,
                timeout=sdk_e2e_config.create_timeout,
                cpu_count=1000,
                config=tpl_cfg,
            )
        assert exc_info.value.status_code == 400, (
            f"expected HTTP 400 when raising 500m boot CPU without max_cpu, got {exc_info.value}"
        )

        # Baseline create without override still succeeds and preserves 500m quota.
        sb = Sandbox.create(
            template=template_id,
            timeout=sdk_e2e_config.create_timeout,
            config=tpl_cfg,
        )
        _assert_guest_cgroup_limits(
            sb,
            expected_cpu_mcores=500,
            expected_mem_mb=BOOT_MEMORY_MB,
            timeout=sdk_e2e_config.command_timeout,
        )
        vcpus, _ = _guest_vcpus_and_mem_mb(sb, timeout=sdk_e2e_config.command_timeout)
        assert vcpus == 1
    finally:
        if sb is not None:
            _safe_kill_sandbox(sb)
        if template_id is not None:
            _delete_template_with_retry(template_id, cfg)


def test_fractional_boot_cpu_with_max_cpu_1000m_allows_quota_raise(
    sdk_backend,
    sdk_e2e_config,
):
    """A 500m template with max_cpu=1000m persists max_cpu=1 and raises container quota synchronously."""
    _require_cubesandbox(sdk_backend)
    cfg = _sdk_config(sdk_e2e_config)
    image = os.environ.get("CUBE_TEMPLATE_E2E_IMAGE") or DEFAULT_IMAGE
    template_id = None
    sb = None
    try:
        with template_build_slot(label="dynamic_resize_fractional_boot_cpu_max_1000m"):
            job = Template.build(
                name=f"e2e-frac-max1-{uuid.uuid4().hex[:8]}",
                image=image,
                writable_layer_size=os.environ.get(
                    "CUBE_TEMPLATE_E2E_WRITABLE_LAYER_SIZE",
                    DEFAULT_WRITABLE_LAYER_SIZE,
                ),
                exposed_ports=[49983, 49999],
                probe_port=49999,
                probe_path="/health",
                cpu_count=500,
                memory_mb=BOOT_MEMORY_MB,
                max_cpu_count=1000,
                config=cfg,
            )
            template_id = job.template_id
            detail = _wait_template_ready(template_id, cfg)

        ann = (detail.create_request or {}).get("annotations") or {}
        assert ann.get("cube.master.vm.max_cpu") == "1", ann

        tpl_cfg = _sdk_config(sdk_e2e_config, template_id=template_id)

        # Raising 500m -> 1000m stays on 1 vCPU while updating container cpu.max synchronously.
        sb = Sandbox.create(
            template=template_id,
            timeout=sdk_e2e_config.create_timeout,
            cpu_count=1000,
            config=tpl_cfg,
        )
        _assert_guest_cgroup_limits(
            sb,
            expected_cpu_mcores=1000,
            expected_mem_mb=BOOT_MEMORY_MB,
            timeout=sdk_e2e_config.command_timeout,
        )
        vcpus, _ = _guest_vcpus_and_mem_mb(sb, timeout=sdk_e2e_config.command_timeout)
        assert vcpus == 1

        # Exceeding max_cpu=1000m is still rejected with HTTP 400.
        with pytest.raises(ApiError) as exc_info:
            Sandbox.create(
                template=template_id,
                timeout=sdk_e2e_config.create_timeout,
                cpu_count=2000,
                config=tpl_cfg,
            )
        assert exc_info.value.status_code == 400, (
            f"expected HTTP 400 when exceeding max_cpu=1000m, got {exc_info.value}"
        )
    finally:
        if sb is not None:
            _safe_kill_sandbox(sb)
        if template_id is not None:
            _delete_template_with_retry(template_id, cfg)


def test_resized_sandbox_lifecycle_snapshot_rollback_clone_scale_and_pause(
    sdk_backend,
    sdk_e2e_config,
    resize_template_id,
):
    """Verify snapshot, rollback, clone, secondary scale-up, scale-down rejection, and pause/resume."""
    _require_cubesandbox(sdk_backend)
    cfg = _sdk_config(sdk_e2e_config, template_id=resize_template_id)
    sandboxes: list[Sandbox] = []
    snapshots: list[str] = []
    try:
        src = Sandbox.create(
            template=resize_template_id,
            timeout=max(sdk_e2e_config.create_timeout, 300),
            cpu_count=RESIZE_CPU_MCORES,
            memory_mb=RESIZE_MEMORY_MB,
            config=cfg,
        )
        sandboxes.append(src)

        daemon_pid = _start_memory_daemon(src, alloc_mb=DAEMON_ALLOC_MB, token="lifecycle-v1")
        src.files.write("/tmp/resize-version.txt", "v1")

        # 1. Snapshot v1, verify scrubbed create_request, mutate filesystem, snapshot v2.
        snap_v1 = src.create_snapshot().snapshot_id
        snapshots.append(snap_v1)
        snap_detail = Template.get(snap_v1, config=cfg)
        snap_req = snap_detail.create_request or {}
        snap_ann = snap_req.get("annotations") or {}
        assert not snap_req.get("resources"), (
            f"snapshot create_request leaked top-level resources: {snap_req.get('resources')!r}"
        )
        assert "cube.master.vm.snapshot_cpu" not in snap_ann, snap_ann
        assert "cube.master.vm.snapshot_memory_mb" not in snap_ann, snap_ann
        assert snap_ann.get("cube.master.vm.max_cpu") == str(MAX_CPU_MCORES // 1000), snap_ann
        assert snap_ann.get("cube.master.vm.max_memory_mb") == str(MAX_MEMORY_MB), snap_ann

        src.files.write("/tmp/resize-version.txt", "v2")
        snap_v2 = src.create_snapshot().snapshot_id
        snapshots.append(snap_v2)

        # 2. Rollback to v1 preserves 4C/2G, reverts filesystem, and keeps daemon intact.
        src.rollback(snap_v1)
        vcpus, mem_mb = _guest_vcpus_and_mem_mb(src, timeout=sdk_e2e_config.command_timeout)
        assert vcpus == RESIZE_CPU_MCORES // 1000
        assert mem_mb >= RESIZE_MEMORY_MB - 320
        assert src.files.read("/tmp/resize-version.txt") == "v1"
        _verify_memory_daemon(src, daemon_pid, timeout=sdk_e2e_config.command_timeout)

        # 3. Clone from v1 inherits 4C/2G + live memory daemon with CoW isolation.
        clone = Sandbox.create(
            template=snap_v1,
            timeout=sdk_e2e_config.create_timeout,
            config=cfg,
        )
        sandboxes.append(clone)
        c_vcpus, c_mem_mb = _guest_vcpus_and_mem_mb(clone, timeout=sdk_e2e_config.command_timeout)
        assert c_vcpus == RESIZE_CPU_MCORES // 1000
        assert c_mem_mb >= RESIZE_MEMORY_MB - 320
        assert clone.files.read("/tmp/resize-version.txt") == "v1"
        _verify_memory_daemon(clone, daemon_pid, timeout=sdk_e2e_config.command_timeout)
        clone.files.write("/tmp/resize-version.txt", "clone-only")
        assert src.files.read("/tmp/resize-version.txt") == "v1"

        # 4. Secondary scale-up from v1 (4C/2G -> 6C/3G) succeeds; scale-down is rejected.
        scaled = Sandbox.create(
            template=snap_v1,
            timeout=sdk_e2e_config.create_timeout,
            cpu_count=SCALE_UP_CPU_MCORES,
            memory_mb=SCALE_UP_MEMORY_MB,
            config=cfg,
        )
        sandboxes.append(scaled)
        s_info = scaled.get_info()
        assert s_info.cpu_count == SCALE_UP_CPU_MCORES // 1000
        assert s_info.memory_mb == SCALE_UP_MEMORY_MB
        s_vcpus, s_mem_mb = _guest_vcpus_and_mem_mb(scaled, timeout=sdk_e2e_config.command_timeout)
        assert s_vcpus == SCALE_UP_CPU_MCORES // 1000
        assert s_mem_mb >= SCALE_UP_MEMORY_MB - 384
        _verify_memory_daemon(scaled, daemon_pid, timeout=sdk_e2e_config.command_timeout)

        with pytest.raises(ApiError) as scale_down_exc:
            Sandbox.create(
                template=snap_v1,
                timeout=sdk_e2e_config.create_timeout,
                cpu_count=BOOT_CPU_MCORES,
                memory_mb=BOOT_MEMORY_MB,
                config=cfg,
            )
        assert scale_down_exc.value.status_code == 400

        # 5. Direct Pause -> Resume keeps 4C/2G and live daemon memory intact.
        src.pause(timeout=sdk_e2e_config.default_timeout)
        resumed = Sandbox.connect(src.sandbox_id, timeout=sdk_e2e_config.default_timeout, config=cfg)
        sandboxes.append(resumed)
        r_vcpus, r_mem_mb = _guest_vcpus_and_mem_mb(resumed, timeout=sdk_e2e_config.command_timeout)
        assert r_vcpus == RESIZE_CPU_MCORES // 1000
        assert r_mem_mb >= RESIZE_MEMORY_MB - 320
        _verify_memory_daemon(resumed, daemon_pid, timeout=sdk_e2e_config.command_timeout)
    finally:
        seen: set[str] = set()
        for sb in reversed(sandboxes):
            if sb.sandbox_id not in seen:
                seen.add(sb.sandbox_id)
                _safe_kill_sandbox(sb)
            else:
                sb.close()
        for snap_id in reversed(snapshots):
            _delete_snapshot_with_retry(snap_id, cfg)


def test_resized_sandbox_restart_preserves_resources_for_pause_and_snapshot(
    sdk_backend,
    sdk_e2e_config,
    resize_template_id,
):
    """Cold-boot Restart of a resized sandbox must keep resized specs and valid pause/snapshot metadata."""
    _require_cubesandbox(sdk_backend)
    cfg = _sdk_config(sdk_e2e_config, template_id=resize_template_id)
    sandboxes: list[Sandbox] = []
    snapshots: list[str] = []
    try:
        sb = Sandbox.create(
            template=resize_template_id,
            timeout=max(sdk_e2e_config.create_timeout, 300),
            cpu_count=RESIZE_CPU_MCORES,
            memory_mb=RESIZE_MEMORY_MB,
            restartPolicy="Always",
            restartBackoff={
                "initialIntervalSecond": 1,
                "multiplier": 1,
                "maxRestarts": 3,
            },
            config=cfg,
        )
        sandboxes.append(sb)
        sb.files.write("/root/post-restart-check.txt", "survives-disk")
        _run_ok(sb, "sync", timeout=sdk_e2e_config.command_timeout)

        _trigger_crash_and_wait_restart(
            sb,
            timeout=scale_timeout_for_xdist(180),
            command_timeout=sdk_e2e_config.command_timeout,
        )

        # Cold-restarted VM must boot directly at the resized 4C/2G spec.
        vcpus, mem_mb = _guest_vcpus_and_mem_mb(sb, timeout=sdk_e2e_config.command_timeout)
        assert vcpus == RESIZE_CPU_MCORES // 1000
        assert mem_mb >= RESIZE_MEMORY_MB - 320
        _assert_guest_cgroup_limits(
            sb,
            expected_cpu_mcores=RESIZE_CPU_MCORES,
            expected_mem_mb=RESIZE_MEMORY_MB,
            timeout=sdk_e2e_config.command_timeout,
        )
        assert sb.files.read("/root/post-restart-check.txt") == "survives-disk"

        daemon_pid = _start_memory_daemon(sb, alloc_mb=DAEMON_ALLOC_MB, token="post-restart")
        _verify_memory_daemon(sb, daemon_pid, timeout=sdk_e2e_config.command_timeout)

        # Pause -> Resume must succeed (regresses stale snap_memory=1024 in metadata.json).
        sb.pause(timeout=sdk_e2e_config.default_timeout)
        resumed = Sandbox.connect(sb.sandbox_id, timeout=sdk_e2e_config.default_timeout, config=cfg)
        sandboxes.append(resumed)
        r_vcpus, r_mem_mb = _guest_vcpus_and_mem_mb(resumed, timeout=sdk_e2e_config.command_timeout)
        assert r_vcpus == RESIZE_CPU_MCORES // 1000
        assert r_mem_mb >= RESIZE_MEMORY_MB - 320
        _verify_memory_daemon(resumed, daemon_pid, timeout=sdk_e2e_config.command_timeout)

        # Snapshot after Restart -> Resume must still allow secondary scale-up (4C/2G -> 6C/3G).
        snap_id = resumed.create_snapshot().snapshot_id
        snapshots.append(snap_id)
        scaled = Sandbox.create(
            template=snap_id,
            timeout=sdk_e2e_config.create_timeout,
            cpu_count=SCALE_UP_CPU_MCORES,
            memory_mb=SCALE_UP_MEMORY_MB,
            config=cfg,
        )
        sandboxes.append(scaled)
        s_vcpus, s_mem_mb = _guest_vcpus_and_mem_mb(scaled, timeout=sdk_e2e_config.command_timeout)
        assert s_vcpus == SCALE_UP_CPU_MCORES // 1000
        assert s_mem_mb >= SCALE_UP_MEMORY_MB - 384
        _verify_memory_daemon(scaled, daemon_pid, timeout=sdk_e2e_config.command_timeout)
    finally:
        seen: set[str] = set()
        for item in reversed(sandboxes):
            if item.sandbox_id not in seen:
                seen.add(item.sandbox_id)
                _safe_kill_sandbox(item)
            else:
                item.close()
        for snap_id in reversed(snapshots):
            _delete_snapshot_with_retry(snap_id, cfg)


def test_resized_sandbox_poststart_hook_uses_resized_cgroup_limits(
    sdk_backend,
    sdk_e2e_config,
):
    """Parent container cgroup limits must be raised before postStart hooks run."""
    _require_cubesandbox(sdk_backend)
    cfg = _sdk_config(sdk_e2e_config)

    # Touch 1200 MiB (> 1024 MiB boot memory, < 2048 MiB resized memory) and
    # record the parent cgroup memory/cpu limits observed inside postStart.
    post_start_py = "\n".join(
        [
            "import os",
            "mem_path = '/sys/fs/cgroup/memory.max' if os.path.exists('/sys/fs/cgroup/memory.max') else '/sys/fs/cgroup/memory/memory.limit_in_bytes'",
            "cpu_path = '/sys/fs/cgroup/cpu.max' if os.path.exists('/sys/fs/cgroup/cpu.max') else '/sys/fs/cgroup/cpu/cpu.cfs_quota_us'",
            "mem_lim = open(mem_path).read().strip()",
            "cpu_lim = open(cpu_path).read().strip()",
            "buf = bytearray(1200 * 1024 * 1024)",
            "for i in range(0, len(buf), 4096): buf[i] = 1",
            "open('/tmp/poststart-resize-ok.txt', 'w').write(f'{mem_lim}\\n{cpu_lim}\\n')",
        ]
    )
    image = os.environ.get("CUBE_TEMPLATE_E2E_IMAGE") or DEFAULT_IMAGE
    writable_layer_size = os.environ.get(
        "CUBE_TEMPLATE_E2E_WRITABLE_LAYER_SIZE",
        DEFAULT_WRITABLE_LAYER_SIZE,
    )
    payload = {
        "image": image,
        "cpu": BOOT_CPU_MCORES,
        "memory": BOOT_MEMORY_MB,
        "maxCpu": RESIZE_CPU_MCORES,
        "maxMemory": RESIZE_MEMORY_MB,
        "writableLayerSize": writable_layer_size,
        "exposedPorts": [49983, 49999],
        "probePort": 49999,
        "probePath": "/health",
        "alias": f"e2e-resize-poststart-{uuid.uuid4().hex[:8]}",
        "lifecycle": {
            "postStart": {
                "exec": {
                    "command": ["python3", "-c", post_start_py],
                }
            }
        },
    }
    headers = {"Content-Type": "application/json", **auth_headers()}

    req = urllib.request.Request(
        f"{sdk_e2e_config.cube_api_url.rstrip('/')}/templates",
        data=json.dumps(payload).encode("utf-8"),
        headers=headers,
        method="POST",
    )
    tpl_id = None
    try:
        with template_build_slot(label="dynamic_resize_poststart_template"):
            try:
                with urllib.request.urlopen(req, timeout=60) as resp:
                    created = json.loads(resp.read().decode("utf-8"))
            except urllib.error.HTTPError as exc:
                err_body = exc.read().decode("utf-8", errors="replace")
                if _is_unsupported_arch_error(err_body):
                    pytest.skip(f"cluster does not support x86_64 hotplug resize: {err_body}")
                raise
            tpl_id = created["templateID"]
            _wait_template_ready(tpl_id, cfg)

        sb = None
        try:
            sb = Sandbox.create(
                template=tpl_id,
                timeout=sdk_e2e_config.create_timeout,
                cpu_count=RESIZE_CPU_MCORES,
                memory_mb=RESIZE_MEMORY_MB,
                config=cfg,
            )
            marker = sb.files.read("/tmp/poststart-resize-ok.txt").strip().splitlines()
            assert len(marker) == 2, f"unexpected postStart marker: {marker!r}"
            assert int(marker[0]) == RESIZE_MEMORY_MB * 1024 * 1024, (
                f"postStart saw stale memory limit {marker[0]!r}, "
                f"expected {RESIZE_MEMORY_MB * 1024 * 1024}"
            )
            expected_quota = RESIZE_CPU_MCORES * 100
            observed_quota = int(marker[1].split()[0])
            assert observed_quota == expected_quota, (
                f"postStart saw stale cpu quota {marker[1]!r}, expected {expected_quota}"
            )
        finally:
            if sb is not None:
                _safe_kill_sandbox(sb)
    finally:
        if tpl_id:
            _delete_template_with_retry(tpl_id, cfg)
