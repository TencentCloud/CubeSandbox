# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0
"""E2E tests for online rootfs scale-up resize on sandbox creation.

Verifies the full control-plane, data-plane, and Python SDK contract for
``rootfs_size`` (CubeAPI ``rootfsSize``) on ``Sandbox.create``:

* Client-side SDK validation rejects empty/blank and non-string ``rootfs_size``.
* Server-side validation rejects malformed quantities, non-positive values, and
  shrink requests below template/snapshot baseline.
* Baseline creates inherit the 2 GiB template rootfs while ``rootfs_size="4Gi"``
  exposes an expanded virtio-blk device (``lsblk``), an online-expanded ext4
  filesystem (``df``), updated ``disk_size_mb`` from ``get_info()``, and real
  writability beyond the 2 GiB baseline before any user command runs — without
  mutating the template.
* Equal-size requests (``rootfs_size="2Gi"`` on a 2 GiB template) behave as
  idempotent no-ops.
* Resized rootfs capacity survives normal pause/resume (``pause()`` +
  ``Sandbox.connect()``), full memory snapshots (including secondary scale-up
  via ``Sandbox.create(template=snap_id, rootfs_size=...)`` and scale-down
  rejection), concurrent ``Sandbox.create`` fan-out from a snapshot (with CoW
  isolation and unmodified source sandbox), and cold-boot ``Restart``;
  ``fs-only`` snapshot scale-up is explicitly rejected at create time.
* Combined CPU, memory, and rootfs scale-up work together on x86_64 clusters.

Set ``CUBE_ROOTFS_RESIZE_E2E_TEMPLATE_ID`` to reuse a prebuilt 2 GiB template.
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
from framework.restart_policy import CRASH_COMMAND, restart_status

pytestmark = [
    pytest.mark.e2e,
    pytest.mark.sdk_compat,
    pytest.mark.templates,
    pytest.mark.self_managed_template,
    pytest.mark.p1,
    pytest.mark.slow,
]

GIB = 1024 * 1024 * 1024
MIB = 1024 * 1024

BASELINE_GIB = 2
BASELINE_SIZE = "2Gi"
BASELINE_DISK_MB = BASELINE_GIB * 1024

RESIZE_4GI_GIB = 4
RESIZE_4GI = "4Gi"
RESIZE_4GI_DISK_MB = RESIZE_4GI_GIB * 1024

RESIZE_6GI_GIB = 6
RESIZE_6GI = "6Gi"
RESIZE_6GI_DISK_MB = RESIZE_6GI_GIB * 1024

# Exceeds BASELINE_GIB (2 GiB = 2048 MiB) so writing non-sparse blocks proves
# the guest ext4 filesystem truly expanded beyond the template baseline.
OVER_BASELINE_WRITE_MB = 2250

_MEMTOTAL_RE = re.compile(r"^MemTotal:\s+(\d+)\s+kB$", re.MULTILINE)


def _require_cubesandbox(sdk_backend: str) -> None:
    if sdk_backend != "cubesandbox":
        pytest.skip("rootfs resize E2E tests only support cubesandbox backend")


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


def _wait_guest_ready(sb: Sandbox, *, timeout: float = 60, command_timeout: int = 15) -> None:
    """Wait until envd answers a trivial command after cold boot or resume."""
    deadline = time.monotonic() + timeout
    last_err: BaseException | None = None
    while time.monotonic() < deadline:
        try:
            res = sb.commands.run("true", timeout=min(command_timeout, 15))
            if res.exit_code == 0:
                return
            last_err = RuntimeError(f"exit={res.exit_code} stderr={res.stderr!r}")
        except Exception as exc:
            last_err = exc
        time.sleep(1)
    pytest.fail(
        f"sandbox {sb.sandbox_id} data plane did not become ready within {timeout}s: {last_err!r}"
    )


def _guest_rootfs_stats(sb: Sandbox, *, timeout: int = 30) -> tuple[str, int, int, int]:
    """Return ``(mount_source, block_device_bytes, df_total_bytes, df_avail_bytes)`` for ``/``."""
    cmd = (
        "SRC=$(findmnt -n -o SOURCE / 2>/dev/null || df -P / | awk 'NR==2{print $1}'); "
        "DEV_PATH=\"$SRC\"; "
        "DEV_NAME=$(basename \"$SRC\"); "
        "if [ \"$SRC\" = \"overlay2\" ] || [ \"$SRC\" = \"overlay\" ]; then "
        "  OPTS=$(findmnt -n -o OPTIONS / 2>/dev/null || awk '$5==\"/\"{print $NF; exit}' /proc/self/mountinfo 2>/dev/null); "
        "  BLK_DEV=$(printf '%s\\n' \"$OPTS\" | sed -n 's/.*upperdir=\\/run\\/blk-cube\\/\\(vd[a-z][a-z]*\\).*/\\1/p'); "
        "  if [ -n \"$BLK_DEV\" ]; then DEV_NAME=\"$BLK_DEV\"; else DEV_NAME=\"vda\"; fi; "
        "  DEV_PATH=\"/dev/$DEV_NAME\"; "
        "  SRC=\"${SRC}->${DEV_PATH}\"; "
        "fi; "
        "BLK=$(lsblk -bno SIZE \"$DEV_PATH\" 2>/dev/null | head -n1); "
        "if { [ -z \"$BLK\" ] || [ \"$BLK\" = \"0\" ]; } && [ -r \"/sys/class/block/$DEV_NAME/size\" ]; then "
        "  BLK=$(( $(cat \"/sys/class/block/$DEV_NAME/size\") * 512 )); "
        "fi; "
        "if [ -z \"$BLK\" ] || [ \"$BLK\" = \"0\" ]; then "
        "  BLK=$(awk -v d=\"$DEV_NAME\" '$4==d{print $3*1024; exit}' /proc/partitions 2>/dev/null); "
        "fi; "
        "if [ -z \"$BLK\" ] || [ \"$BLK\" = \"0\" ]; then "
        "  BLK=$(blockdev --getsize64 \"$DEV_PATH\" 2>/dev/null || echo 0); "
        "fi; "
        "DF_LINE=$(df -B1 -P / | awk 'NR==2{print $2, $4}'); "
        "printf 'src=%s\\nblk=%s\\ndf=%s\\n' \"$SRC\" \"${BLK:-0}\" \"$DF_LINE\""
    )
    out = _run_ok(sb, cmd, timeout=timeout)
    kv = dict(line.split("=", 1) for line in out.strip().splitlines() if "=" in line)
    src = kv.get("src", "").strip()
    blk_bytes = int(kv.get("blk", "0").strip() or "0")
    df_parts = kv.get("df", "").split()
    assert len(df_parts) == 2, f"unexpected df output: {out!r}"
    df_total_bytes = int(df_parts[0])
    df_avail_bytes = int(df_parts[1])
    return src, blk_bytes, df_total_bytes, df_avail_bytes


def _assert_rootfs_capacity(
    sb: Sandbox,
    *,
    expected_gib: int,
    expected_disk_size_mb: int,
    baseline_df_total_bytes: int | None = None,
    timeout: int = 30,
) -> tuple[str, int, int, int]:
    """Verify API ``disk_size_mb``, guest block device size, and guest ext4 size."""
    info = sb.get_info()
    assert info.disk_size_mb == expected_disk_size_mb, (
        f"sandbox {sb.sandbox_id} disk_size_mb={info.disk_size_mb!r}, "
        f"expected {expected_disk_size_mb}"
    )
    src, blk_bytes, df_total_bytes, df_avail_bytes = _guest_rootfs_stats(
        sb, timeout=timeout
    )
    expected_bytes = expected_gib * GIB
    assert blk_bytes >= expected_bytes, (
        f"sandbox {sb.sandbox_id} ({src}) lsblk/block size={blk_bytes} bytes "
        f"({blk_bytes / GIB:.2f} GiB), expected >= {expected_bytes} ({expected_gib} GiB)"
    )
    # Allow ~12% margin for ext4 metadata/superblocks/inodes.
    min_df_bytes = int(expected_bytes * 0.88)
    assert df_total_bytes >= min_df_bytes, (
        f"sandbox {sb.sandbox_id} ({src}) df total={df_total_bytes} bytes "
        f"({df_total_bytes / GIB:.2f} GiB), expected >= {min_df_bytes} bytes "
        f"(>= 88% of {expected_gib} GiB)"
    )
    if baseline_df_total_bytes is not None and expected_gib > BASELINE_GIB:
        min_growth = int((expected_gib - BASELINE_GIB) * GIB * 0.80)
        assert df_total_bytes >= baseline_df_total_bytes + min_growth, (
            f"sandbox {sb.sandbox_id} df total={df_total_bytes} did not grow by at least "
            f"{min_growth} bytes over baseline {baseline_df_total_bytes}"
        )
    return src, blk_bytes, df_total_bytes, df_avail_bytes


def _write_and_verify_over_baseline(
    sb: Sandbox,
    *,
    size_mb: int = OVER_BASELINE_WRITE_MB,
    timeout: int = 120,
) -> None:
    """Write ``size_mb`` MiB of non-sparse blocks to ``/`` and verify allocation + readback."""
    script = (
        "import hashlib, os, sys\n"
        f"size_mb = {size_mb}\n"
        "path = '/root/.e2e-rootfs-fill.bin'\n"
        "chunk = (b'CubeRootfsResize' * (4 * 1024 * 1024 // 16))\n"
        "chunks = size_mb // 4\n"
        "rem = (size_mb % 4) * 1024 * 1024\n"
        "try:\n"
        "    with open(path, 'wb') as fh:\n"
        "        for i in range(chunks):\n"
        "            fh.write(chunk)\n"
        "        if rem:\n"
        "            fh.write(chunk[:rem])\n"
        "        fh.flush()\n"
        "        os.fsync(fh.fileno())\n"
        "    st = os.stat(path)\n"
        "    expected_bytes = size_mb * 1024 * 1024\n"
        "    assert st.st_size == expected_bytes, (st.st_size, expected_bytes)\n"
        "    assert st.st_blocks * 512 >= expected_bytes, (st.st_blocks * 512, expected_bytes)\n"
        "    with open(path, 'rb') as fh:\n"
        "        first = fh.read(64)\n"
        "        fh.seek(expected_bytes - 64)\n"
        "        last = fh.read(64)\n"
        "    assert first == chunk[:64], 'first block mismatch'\n"
        "    expected_last = chunk[:rem][-64:] if rem else chunk[-64:]\n"
        "    assert last == expected_last, 'last block mismatch'\n"
        "    print(f'ok:{st.st_size}:{st.st_blocks * 512}')\n"
        "finally:\n"
        "    try:\n"
        "        os.unlink(path)\n"
        "    except FileNotFoundError:\n"
        "        pass\n"
    )
    out = _run_ok(sb, f"python3 - <<'PY'\n{script}PY", timeout=timeout)
    assert out.strip().startswith(f"ok:{size_mb * MIB}:"), (
        f"unexpected over-baseline write result: {out!r}"
    )


def _start_marker_process(sb: Sandbox, *, pid_path: str, timeout: int = 30) -> int:
    """Start a detached sleep process so full-memory snapshot restore can prove process survival."""
    out = _run_ok(
        sb,
        "nohup sh -c 'while :; do sleep 1; done' e2e-rootfs-marker >/dev/null 2>&1 </dev/null & "
        f"pid=$!; read -r -a stat < /proc/$pid/stat || exit 1; "
        f"printf '%s %s\\n' \"$pid\" \"${{stat[21]}}\" >{pid_path}; printf '%s\\n' \"$pid\"",
        timeout=timeout,
    )
    return int(out.strip())


def _assert_marker_process_alive(sb: Sandbox, *, pid_path: str, timeout: int = 30) -> None:
    _run_ok(
        sb,
        f'read -r pid start < {pid_path} && '
        f'[ -n "$pid" ] && [ -n "$start" ] && kill -0 "$pid" 2>/dev/null && '
        f'read -r -a stat < /proc/"$pid"/stat && '
        f'[ "${{stat[2]:-}}" != "Z" ] && [ "${{stat[21]:-}}" = "$start" ]',
        timeout=timeout,
    )


def _trigger_crash_and_wait_restart(
    sb: Sandbox,
    *,
    timeout: float,
    command_timeout: int,
) -> None:
    """Crash the guest via sysrq and wait until cold Restart completes and envd answers."""
    try:
        sb.commands.run(CRASH_COMMAND, timeout=min(command_timeout, 15))
    except Exception:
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


@pytest.fixture(scope="module")
def rootfs_resize_template_id(request, sdk_e2e_config):
    """Build (or reuse) a 2 GiB template for the rootfs resize E2E suite."""
    if not request.config.getoption("--run-e2e"):
        pytest.skip("live SDK E2E disabled; pass --run-e2e to run")
    if "cubesandbox" not in sdk_e2e_config.backends:
        pytest.skip("rootfs resize E2E tests only support cubesandbox backend")

    reused = os.environ.get("CUBE_ROOTFS_RESIZE_E2E_TEMPLATE_ID")
    cfg = _sdk_config(sdk_e2e_config)
    if reused:
        _wait_template_ready(reused, cfg)
        yield reused
        return

    image = os.environ.get("CUBE_TEMPLATE_E2E_IMAGE") or DEFAULT_IMAGE
    backend = os.environ.get("CUBE_ROOTFS_RESIZE_E2E_BACKEND") or None
    name = f"e2e-rootfs-resize-{uuid.uuid4().hex[:8]}"
    created_id = None
    try:
        with template_build_slot(label="rootfs_resize_template"):
            build_kwargs = {
                "name": name,
                "image": image,
                "writable_layer_size": BASELINE_SIZE,
                "exposed_ports": [49983, 49999],
                "probe_port": 49999,
                "probe_path": "/health",
                "config": cfg,
            }
            if backend:
                build_kwargs["backend"] = backend
            job = Template.build(**build_kwargs)
            created_id = job.template_id
            _wait_template_ready(created_id, cfg)
        yield created_id
    finally:
        if created_id:
            _delete_template_with_retry(created_id, cfg)


def test_rootfs_size_sdk_client_validation(
    sdk_backend,
    sdk_e2e_config,
):
    """Python SDK rejects blank or non-string rootfs_size locally on Sandbox.create."""
    _require_cubesandbox(sdk_backend)
    tpl_id = sdk_e2e_config.cube_template_id or "tpl-client-validation-only"
    cfg = _sdk_config(sdk_e2e_config, template_id=tpl_id)
    for bad in ("", "   "):
        with pytest.raises(ValueError, match="must not be empty"):
            Sandbox.create(template=tpl_id, rootfs_size=bad, config=cfg)

    with pytest.raises(ValueError, match="must be a string"):
        Sandbox.create(
            template=tpl_id,
            rootfs_size=20,  # type: ignore[arg-type]
            config=cfg,
        )


@pytest.mark.parametrize(
    ("case_name", "rootfs_size"),
    [
        ("malformed", "not-a-quantity"),
        ("zero", "0"),
        ("negative", "-1Gi"),
        ("shrink_below_baseline", "1Gi"),
        ("unaligned_mib", "2100Mi"),
        ("unaligned_kib", "2097664Ki"),
        ("unaligned_decimal_gb", "4G"),
        ("exceeds_max_1pi", "2Pi"),
    ],
)
def test_create_rejects_invalid_and_shrink_rootfs_size(
    sdk_backend,
    sdk_e2e_config,
    rootfs_resize_template_id,
    case_name,
    rootfs_size,
):
    """CubeAPI/CubeMaster reject malformed, non-positive, and shrink rootfsSize requests."""
    _require_cubesandbox(sdk_backend)
    cfg = _sdk_config(sdk_e2e_config, template_id=rootfs_resize_template_id)
    with pytest.raises(ApiError) as exc_info:
        Sandbox.create(
            template=rootfs_resize_template_id,
            timeout=sdk_e2e_config.create_timeout,
            rootfs_size=rootfs_size,
            config=cfg,
        )
    assert exc_info.value.status_code == 400, (
        f"expected HTTP 400 for {case_name} ({rootfs_size!r}), got {exc_info.value}"
    )


def test_create_baseline_equal_and_resized_rootfs(
    sdk_backend,
    sdk_e2e_config,
    rootfs_resize_template_id,
):
    """Baseline stays 2 GiB, equal 2Gi is idempotent, 4Gi expands lsblk/df/writable space, and template stays untouched."""
    _require_cubesandbox(sdk_backend)
    cfg = _sdk_config(sdk_e2e_config, template_id=rootfs_resize_template_id)
    sandboxes: list[Sandbox] = []
    try:
        # 1. Default baseline create (no rootfs_size).
        baseline = Sandbox.create(
            template=rootfs_resize_template_id,
            timeout=sdk_e2e_config.create_timeout,
            config=cfg,
        )
        sandboxes.append(baseline)
        _, _, base_df_total, _ = _assert_rootfs_capacity(
            baseline,
            expected_gib=BASELINE_GIB,
            expected_disk_size_mb=BASELINE_DISK_MB,
            timeout=sdk_e2e_config.command_timeout,
        )
        assert base_df_total < (BASELINE_GIB + 1) * GIB, (
            f"baseline df total unexpectedly large: {base_df_total}"
        )

        # 2. Equal-size request (2Gi on 2Gi template) is an idempotent no-op.
        equal_sb = Sandbox.create(
            template=rootfs_resize_template_id,
            timeout=sdk_e2e_config.create_timeout,
            rootfs_size=BASELINE_SIZE,
            config=cfg,
        )
        sandboxes.append(equal_sb)
        _, _, equal_df_total, _ = _assert_rootfs_capacity(
            equal_sb,
            expected_gib=BASELINE_GIB,
            expected_disk_size_mb=BASELINE_DISK_MB,
            timeout=sdk_e2e_config.command_timeout,
        )
        assert equal_df_total < (BASELINE_GIB + 1) * GIB

        # 3. Resized create (4Gi) exposes expanded device + ext4 immediately before user commands.
        resized = Sandbox.create(
            template=rootfs_resize_template_id,
            timeout=max(sdk_e2e_config.create_timeout, 300),
            rootfs_size=f" {RESIZE_4GI} ",
            config=cfg,
        )
        sandboxes.append(resized)
        _assert_rootfs_capacity(
            resized,
            expected_gib=RESIZE_4GI_GIB,
            expected_disk_size_mb=RESIZE_4GI_DISK_MB,
            baseline_df_total_bytes=base_df_total,
            timeout=sdk_e2e_config.command_timeout,
        )
        _write_and_verify_over_baseline(resized, timeout=120)

        # 4. Subsequent default create proves the template itself was not mutated.
        after_baseline = Sandbox.create(
            template=rootfs_resize_template_id,
            timeout=sdk_e2e_config.create_timeout,
            config=cfg,
        )
        sandboxes.append(after_baseline)
        _, _, after_df_total, _ = _assert_rootfs_capacity(
            after_baseline,
            expected_gib=BASELINE_GIB,
            expected_disk_size_mb=BASELINE_DISK_MB,
            timeout=sdk_e2e_config.command_timeout,
        )
        assert after_df_total < (BASELINE_GIB + 1) * GIB
    finally:
        for sb in reversed(sandboxes):
            _safe_kill_sandbox(sb)


def test_resized_rootfs_preserved_across_pause_and_resume(
    sdk_backend,
    sdk_e2e_config,
    rootfs_resize_template_id,
):
    """A sandbox created with rootfs_size=4Gi keeps its expanded rootfs across pause and resume."""
    _require_cubesandbox(sdk_backend)
    cfg = _sdk_config(sdk_e2e_config, template_id=rootfs_resize_template_id)
    sandboxes: list[Sandbox] = []
    try:
        sb = Sandbox.create(
            template=rootfs_resize_template_id,
            timeout=max(sdk_e2e_config.create_timeout, 300),
            rootfs_size=RESIZE_4GI,
            config=cfg,
        )
        sandboxes.append(sb)
        _assert_rootfs_capacity(
            sb,
            expected_gib=RESIZE_4GI_GIB,
            expected_disk_size_mb=RESIZE_4GI_DISK_MB,
            timeout=sdk_e2e_config.command_timeout,
        )
        sb.files.write("/root/pause-preserve-marker.txt", "before-pause")
        pid_path = "/tmp/e2e-pause-preserve.pid"
        _start_marker_process(sb, pid_path=pid_path, timeout=sdk_e2e_config.command_timeout)

        sb.pause(timeout=sdk_e2e_config.default_timeout)
        resumed = Sandbox.connect(
            sb.sandbox_id,
            timeout=max(sdk_e2e_config.default_timeout, 300),
            config=cfg,
        )
        sandboxes.append(resumed)
        assert resumed.sandbox_id == sb.sandbox_id
        _assert_rootfs_capacity(
            resumed,
            expected_gib=RESIZE_4GI_GIB,
            expected_disk_size_mb=RESIZE_4GI_DISK_MB,
            timeout=sdk_e2e_config.command_timeout,
        )
        assert resumed.files.read("/root/pause-preserve-marker.txt") == "before-pause"
        _assert_marker_process_alive(
            resumed, pid_path=pid_path, timeout=sdk_e2e_config.command_timeout
        )
        _write_and_verify_over_baseline(resumed, timeout=120)
    finally:
        seen: set[str] = set()
        for item in reversed(sandboxes):
            if item.sandbox_id not in seen:
                seen.add(item.sandbox_id)
                _safe_kill_sandbox(item)
            else:
                item.close()


def test_rootfs_resize_across_memory_snapshot_and_secondary_scale_up(
    sdk_backend,
    sdk_e2e_config,
    rootfs_resize_template_id,
):
    """Full memory snapshot supports primary 2Gi->4Gi, secondary 4Gi->6Gi, scrubs transient annotations, and rejects shrink."""
    _require_cubesandbox(sdk_backend)
    cfg = _sdk_config(sdk_e2e_config, template_id=rootfs_resize_template_id)
    sandboxes: list[Sandbox] = []
    snapshots: list[str] = []
    try:
        src = Sandbox.create(
            template=rootfs_resize_template_id,
            timeout=max(sdk_e2e_config.create_timeout, 300),
            config=cfg,
        )
        sandboxes.append(src)
        _, _, base_df_total, _ = _assert_rootfs_capacity(
            src,
            expected_gib=BASELINE_GIB,
            expected_disk_size_mb=BASELINE_DISK_MB,
            timeout=sdk_e2e_config.command_timeout,
        )
        src.files.write("/root/snap-seed.txt", "v1-from-2gi")
        pid_path = "/tmp/e2e-snap-resize.pid"
        _start_marker_process(src, pid_path=pid_path, timeout=sdk_e2e_config.command_timeout)

        snap_2gi = src.create_snapshot().snapshot_id
        snapshots.append(snap_2gi)

        # 1. Restore from 2 GiB full snapshot with rootfs_size=4Gi.
        sb_4gi = Sandbox.create(
            template=snap_2gi,
            timeout=max(sdk_e2e_config.create_timeout, 300),
            rootfs_size=RESIZE_4GI,
            config=cfg,
        )
        sandboxes.append(sb_4gi)
        _assert_rootfs_capacity(
            sb_4gi,
            expected_gib=RESIZE_4GI_GIB,
            expected_disk_size_mb=RESIZE_4GI_DISK_MB,
            baseline_df_total_bytes=base_df_total,
            timeout=sdk_e2e_config.command_timeout,
        )
        assert sb_4gi.files.read("/root/snap-seed.txt") == "v1-from-2gi"
        _assert_marker_process_alive(
            sb_4gi, pid_path=pid_path, timeout=sdk_e2e_config.command_timeout
        )

        # 2. Snapshot the 4 GiB sandbox and verify stored rootfs baseline metadata was promoted to 4 GiB.
        sb_4gi.files.write("/root/snap-seed.txt", "v2-from-4gi")
        snap_4gi = sb_4gi.create_snapshot().snapshot_id
        snapshots.append(snap_4gi)
        snap_detail = Template.get(snap_4gi, config=cfg)
        snap_ann = ((snap_detail.create_request or {}).get("annotations")) or {}
        assert snap_ann.get("cube.master.rootfs.writable_layer_size") == RESIZE_4GI, snap_ann
        assert snap_ann.get("cube.master.system_disk_size") == str(RESIZE_4GI_GIB), snap_ann

        # 3. Default create from 4 GiB snapshot preserves 4 GiB.
        inherited_4gi = Sandbox.create(
            template=snap_4gi,
            timeout=sdk_e2e_config.create_timeout,
            config=cfg,
        )
        sandboxes.append(inherited_4gi)
        _assert_rootfs_capacity(
            inherited_4gi,
            expected_gib=RESIZE_4GI_GIB,
            expected_disk_size_mb=RESIZE_4GI_DISK_MB,
            baseline_df_total_bytes=base_df_total,
            timeout=sdk_e2e_config.command_timeout,
        )
        assert inherited_4gi.files.read("/root/snap-seed.txt") == "v2-from-4gi"

        # 4. Secondary scale-up (4 GiB -> 6 GiB) succeeds; scale-down (4 GiB -> 2 GiB) is rejected.
        sb_6gi = Sandbox.create(
            template=snap_4gi,
            timeout=max(sdk_e2e_config.create_timeout, 300),
            rootfs_size=RESIZE_6GI,
            config=cfg,
        )
        sandboxes.append(sb_6gi)
        _assert_rootfs_capacity(
            sb_6gi,
            expected_gib=RESIZE_6GI_GIB,
            expected_disk_size_mb=RESIZE_6GI_DISK_MB,
            baseline_df_total_bytes=base_df_total,
            timeout=sdk_e2e_config.command_timeout,
        )
        assert sb_6gi.files.read("/root/snap-seed.txt") == "v2-from-4gi"
        _assert_marker_process_alive(
            sb_6gi, pid_path=pid_path, timeout=sdk_e2e_config.command_timeout
        )

        with pytest.raises(ApiError) as shrink_exc:
            Sandbox.create(
                template=snap_4gi,
                timeout=sdk_e2e_config.create_timeout,
                rootfs_size=BASELINE_SIZE,
                config=cfg,
            )
        assert shrink_exc.value.status_code == 400
    finally:
        for sb in reversed(sandboxes):
            _safe_kill_sandbox(sb)
        for snap_id in reversed(snapshots):
            _delete_snapshot_with_retry(snap_id, cfg)


def test_rootfs_resize_rejected_for_fs_only_snapshot(
    sdk_backend,
    sdk_e2e_config,
    rootfs_resize_template_id,
):
    """Creating with rootfs_size scale-up from an fs-only snapshot is rejected with HTTP 400, while default/equal creates still work."""
    _require_cubesandbox(sdk_backend)
    cfg = _sdk_config(sdk_e2e_config, template_id=rootfs_resize_template_id)
    sandboxes: list[Sandbox] = []
    snapshots: list[str] = []
    try:
        src = Sandbox.create(
            template=rootfs_resize_template_id,
            timeout=max(sdk_e2e_config.create_timeout, 300),
            config=cfg,
        )
        sandboxes.append(src)
        _assert_rootfs_capacity(
            src,
            expected_gib=BASELINE_GIB,
            expected_disk_size_mb=BASELINE_DISK_MB,
            timeout=sdk_e2e_config.command_timeout,
        )
        src.files.write("/root/fs-only-resize.txt", "fs-only-payload")
        _run_ok(src, "sync", timeout=sdk_e2e_config.command_timeout)

        snap = src.create_snapshot(mode="fs-only")
        snapshots.append(snap.snapshot_id)
        assert snap.mode == "fs-only"

        with pytest.raises(ApiError) as exc_info:
            Sandbox.create(
                template=snap.snapshot_id,
                timeout=max(sdk_e2e_config.create_timeout, 300),
                rootfs_size=RESIZE_4GI,
                config=cfg,
            )
        assert exc_info.value.status_code == 400

        # Idempotent baseline request on an fs-only snapshot still succeeds.
        cold = Sandbox.create(
            template=snap.snapshot_id,
            timeout=max(sdk_e2e_config.create_timeout, 300),
            rootfs_size=BASELINE_SIZE,
            config=cfg,
        )
        sandboxes.append(cold)
        _wait_guest_ready(
            cold,
            timeout=sdk_e2e_config.default_timeout,
            command_timeout=sdk_e2e_config.command_timeout,
        )
        _assert_rootfs_capacity(
            cold,
            expected_gib=BASELINE_GIB,
            expected_disk_size_mb=BASELINE_DISK_MB,
            timeout=sdk_e2e_config.command_timeout,
        )
        assert cold.files.read("/root/fs-only-resize.txt") == "fs-only-payload"
    finally:
        for sb in reversed(sandboxes):
            _safe_kill_sandbox(sb)
        for snap_id in reversed(snapshots):
            _delete_snapshot_with_retry(snap_id, cfg)


def test_rootfs_resize_concurrent_create_from_snapshot(
    sdk_backend,
    sdk_e2e_config,
    rootfs_resize_template_id,
):
    """Concurrent Sandbox.create(..., rootfs_size=...) from a snapshot derives isolated resized copies without mutating source."""
    _require_cubesandbox(sdk_backend)
    from concurrent.futures import ThreadPoolExecutor

    cfg = _sdk_config(sdk_e2e_config, template_id=rootfs_resize_template_id)
    sandboxes: list[Sandbox] = []
    snapshots: list[str] = []
    try:
        src = Sandbox.create(
            template=rootfs_resize_template_id,
            timeout=max(sdk_e2e_config.create_timeout, 300),
            config=cfg,
        )
        sandboxes.append(src)
        _, _, base_df_total, _ = _assert_rootfs_capacity(
            src,
            expected_gib=BASELINE_GIB,
            expected_disk_size_mb=BASELINE_DISK_MB,
            timeout=sdk_e2e_config.command_timeout,
        )
        src.files.write("/root/concurrent-seed.txt", "source-state")

        snap_id = src.create_snapshot().snapshot_id
        snapshots.append(snap_id)

        def _create_resized() -> Sandbox:
            return Sandbox.create(
                template=snap_id,
                timeout=max(sdk_e2e_config.create_timeout, 300),
                rootfs_size=RESIZE_4GI,
                config=cfg,
            )

        with ThreadPoolExecutor(max_workers=2) as pool:
            derived = list(pool.map(lambda _: _create_resized(), range(2)))
        sandboxes.extend(derived)

        for idx, child in enumerate(derived):
            _assert_rootfs_capacity(
                child,
                expected_gib=RESIZE_4GI_GIB,
                expected_disk_size_mb=RESIZE_4GI_DISK_MB,
                baseline_df_total_bytes=base_df_total,
                timeout=sdk_e2e_config.command_timeout,
            )
            assert child.files.read("/root/concurrent-seed.txt") == "source-state"
            child.files.write("/root/concurrent-seed.txt", f"child-{idx}")

        assert derived[0].files.read("/root/concurrent-seed.txt") == "child-0"
        assert derived[1].files.read("/root/concurrent-seed.txt") == "child-1"

        # Source sandbox remains unaffected at 2 GiB.
        assert src.files.read("/root/concurrent-seed.txt") == "source-state"
        _assert_rootfs_capacity(
            src,
            expected_gib=BASELINE_GIB,
            expected_disk_size_mb=BASELINE_DISK_MB,
            timeout=sdk_e2e_config.command_timeout,
        )
    finally:
        for sb in reversed(sandboxes):
            _safe_kill_sandbox(sb)
        for snap_id in reversed(snapshots):
            _delete_snapshot_with_retry(snap_id, cfg)


def test_rootfs_resize_preserved_across_cold_restart(
    sdk_backend,
    sdk_e2e_config,
    rootfs_resize_template_id,
):
    """Cold-boot Restart preserves expanded rootfs size and files across crash recovery and subsequent pause/resume."""
    _require_cubesandbox(sdk_backend)
    cfg = _sdk_config(sdk_e2e_config, template_id=rootfs_resize_template_id)
    sandboxes: list[Sandbox] = []
    try:
        sb = Sandbox.create(
            template=rootfs_resize_template_id,
            timeout=max(sdk_e2e_config.create_timeout, 300),
            rootfs_size=RESIZE_4GI,
            restartPolicy="Always",
            restartBackoff={
                "initialIntervalSecond": 1,
                "multiplier": 1,
                "maxRestarts": 3,
            },
            config=cfg,
        )
        sandboxes.append(sb)
        _assert_rootfs_capacity(
            sb,
            expected_gib=RESIZE_4GI_GIB,
            expected_disk_size_mb=RESIZE_4GI_DISK_MB,
            timeout=sdk_e2e_config.command_timeout,
        )
        sb.files.write("/root/post-restart-rootfs.txt", "survives-cold-restart")
        _run_ok(sb, "sync", timeout=sdk_e2e_config.command_timeout)

        _trigger_crash_and_wait_restart(
            sb,
            timeout=scale_timeout_for_xdist(180),
            command_timeout=sdk_e2e_config.command_timeout,
        )

        _assert_rootfs_capacity(
            sb,
            expected_gib=RESIZE_4GI_GIB,
            expected_disk_size_mb=RESIZE_4GI_DISK_MB,
            timeout=sdk_e2e_config.command_timeout,
        )
        assert sb.files.read("/root/post-restart-rootfs.txt") == "survives-cold-restart"

        # Pause -> Connect after Restart still retains 4 GiB.
        sb.pause(timeout=sdk_e2e_config.default_timeout)
        resumed = Sandbox.connect(
            sb.sandbox_id,
            timeout=sdk_e2e_config.default_timeout,
            config=cfg,
        )
        sandboxes.append(resumed)
        _assert_rootfs_capacity(
            resumed,
            expected_gib=RESIZE_4GI_GIB,
            expected_disk_size_mb=RESIZE_4GI_DISK_MB,
            timeout=sdk_e2e_config.command_timeout,
        )
        assert resumed.files.read("/root/post-restart-rootfs.txt") == "survives-cold-restart"
    finally:
        seen: set[str] = set()
        for item in reversed(sandboxes):
            if item.sandbox_id not in seen:
                seen.add(item.sandbox_id)
                _safe_kill_sandbox(item)
            else:
                item.close()


def test_combined_cpu_memory_and_rootfs_resize(
    sdk_backend,
    sdk_e2e_config,
):
    """Simultaneous cpu_count, memory_mb, and rootfs_size overrides apply together on x86_64."""
    _require_cubesandbox(sdk_backend)
    cfg = _sdk_config(sdk_e2e_config)
    image = os.environ.get("CUBE_TEMPLATE_E2E_IMAGE") or DEFAULT_IMAGE
    tpl_id = None
    sb = None
    try:
        with template_build_slot(label="rootfs_combined_resize_template"):
            try:
                job = Template.build(
                    name=f"e2e-rootfs-combo-{uuid.uuid4().hex[:8]}",
                    image=image,
                    writable_layer_size=BASELINE_SIZE,
                    exposed_ports=[49983, 49999],
                    probe_port=49999,
                    probe_path="/health",
                    cpu_count=2000,
                    memory_mb=1024,
                    max_cpu_count=8000,
                    max_memory_mb=4096,
                    config=cfg,
                )
            except ApiError as exc:
                if _is_unsupported_arch_error(str(exc)):
                    pytest.skip(f"cluster does not support x86_64 CPU/memory hotplug: {exc}")
                raise
            tpl_id = job.template_id
            _wait_template_ready(tpl_id, cfg)

        sb = Sandbox.create(
            template=tpl_id,
            timeout=max(sdk_e2e_config.create_timeout, 300),
            cpu_count=4000,
            memory_mb=2048,
            rootfs_size=RESIZE_4GI,
            config=cfg,
        )
        info = sb.get_info()
        assert info.cpu_count == 4
        assert info.memory_mb == 2048
        _assert_rootfs_capacity(
            sb,
            expected_gib=RESIZE_4GI_GIB,
            expected_disk_size_mb=RESIZE_4GI_DISK_MB,
            timeout=sdk_e2e_config.command_timeout,
        )
        out = _run_ok(sb, "nproc && grep '^MemTotal:' /proc/meminfo", timeout=sdk_e2e_config.command_timeout)
        vcpus = int(out.strip().splitlines()[0].strip())
        match = _MEMTOTAL_RE.search(out)
        assert match is not None, f"MemTotal missing: {out!r}"
        mem_mb = int(match.group(1)) // 1024
        assert vcpus == 4
        assert mem_mb >= 2048 - 320, f"expected MemTotal near 2048 MiB, got {mem_mb} MiB"
    finally:
        if sb is not None:
            _safe_kill_sandbox(sb)
        if tpl_id is not None:
            _delete_template_with_retry(tpl_id, cfg)
