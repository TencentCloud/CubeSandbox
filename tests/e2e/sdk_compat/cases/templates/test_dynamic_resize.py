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

import os
import re
import time
import uuid

import pytest
from cubesandbox import Config, Sandbox, Template
from cubesandbox._exceptions import (
    ApiError,
    SandboxNotFoundError,
    TemplateNotFoundError,
)

from cases.templates.test_alias import DEFAULT_IMAGE
from framework.build_throttle import template_build_slot
from framework.parallel import scale_timeout_for_xdist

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
    with open(status_file + ".verify", "w", encoding="ascii") as fh:
        fh.write(f"{ok}\\n")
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
    return "x86_64" in lower and ("unsupported" in lower or "only supported" in lower)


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
        f"rm -f /tmp/mem_daemon.status.verify && "
        f"kill -0 {expected_pid} && "
        f"kill -USR1 {expected_pid} && "
        f"for i in $(seq 1 30); do [ -f /tmp/mem_daemon.status.verify ] && break; sleep 0.2; done && "
        f"cat /tmp/mem_daemon.status.verify",
        timeout=timeout,
    )
    assert out.strip() == "ok", f"daemon checksum verification failed: {out!r}"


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
    name = f"e2e-resize-{uuid.uuid4().hex[:8]}"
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

        # 1. Snapshot v1, mutate filesystem, snapshot v2.
        snap_v1 = src.create_snapshot().snapshot_id
        snapshots.append(snap_v1)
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
