# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0
"""Volume reference counts across a Cubelet restart and a simulated reboot.

Both cases drive the node directly, so they only run on a single-node
deployment, as root, on the Cubelet host, and only when
``SDK_E2E_NODE_RESTART=true`` is set: they restart Cubelet, which disturbs any
other test running on the node.

- Cubelet restart: the holders of a shared volume must survive the restart, so
  removing one sandbox does not unmount the volume under the other.
- Host reboot: the reboot is simulated without restarting the machine. A fake
  ``boot_id`` is bind-mounted over both the kernel boot ID and Cubelet's task
  state marker in its mount namespace. Cubelet reads the new ID on restart, and
  the plugin mount is removed, as a reboot would. The next attach must ask the
  plugin to mount again (``--ref-count 0``) and must not add a second node
  reference in CubeMaster. The ref-count the plugin receives is recorded by a
  wrapper bind-mounted over the plugin binary in the same mount namespace.
"""

from __future__ import annotations

import os
import re
import shutil
import subprocess
import time
import uuid
from contextlib import ExitStack

import pytest
from adapters import create_adapter_with_capacity_retry
from framework.capabilities import VOLUME_PLUGIN
from framework.cleanup import safe_kill
from framework.lifecycle import wait_until
from framework.sandbox_logs import skip_unless_single_node_cubecli
from framework.volume import (
    VOLUME_MOUNT_PATH,
    managed_volume,
    wait_delete_volume_status,
)

pytestmark = [
    pytest.mark.e2e,
    pytest.mark.sdk_compat,
    pytest.mark.volume,
    pytest.mark.p2,
    pytest.mark.requires_capability(VOLUME_PLUGIN),
]

CUBELET_UNIT = os.environ.get("SDK_E2E_CUBELET_UNIT", "cube-sandbox-cubelet")
PLUGIN_BIN = os.environ.get(
    "SDK_E2E_VOLUME_PLUGIN_BIN",
    "/usr/local/services/cubetoolbox/Cubelet/plugin/cube-volume-s3",
)
VOLUME_BASE_DIR = os.environ.get("SDK_E2E_VOLUME_BASE_DIR", "/data/cube-shared/volume")
BOOT_ID_PATH = "/proc/sys/kernel/random/boot_id"
STATE_BOOT_ID_PATH = os.path.join(
    os.environ.get("SDK_E2E_CUBELET_STATE_DIR", "/data/cubelet/state"), ".boot_id"
)


@pytest.fixture
def node(sdk_backend, sdk_e2e_config):
    if os.environ.get("SDK_E2E_NODE_RESTART", "").lower() not in ("1", "true", "yes"):
        pytest.skip("set SDK_E2E_NODE_RESTART=true to run cases that restart Cubelet")
    if int(os.environ.get("PYTEST_XDIST_WORKER_COUNT", "1")) > 1:
        # Restarting Cubelet breaks whatever the other workers are running.
        pytest.skip("node restart cases restart Cubelet; run them with -n 0 or -n 1")
    if sdk_backend != "cubesandbox":
        pytest.skip(
            f"node restart cases run on the cubesandbox backend, got {sdk_backend!r}"
        )
    if not sdk_e2e_config.cube_template_id:
        pytest.skip(
            "CUBE_TEMPLATE_ID or --cube-template-id is required for volume bind"
        )
    if os.geteuid() != 0:
        pytest.skip("node restart cases must run as root on the Cubelet host")
    for tool in ("systemctl", "nsenter", "mountpoint", "umount", "mount"):
        if shutil.which(tool) is None:
            pytest.skip(f"{tool} is not available on this host")
    cubecli, address = skip_unless_single_node_cubecli()
    return Node(cubecli, address)


class Node:
    def __init__(self, cubecli: str, address: str) -> None:
        self.cubecli = cubecli
        self.address = address

    def cubelet_pid(self) -> int:
        out = subprocess.check_output(
            ["systemctl", "show", CUBELET_UNIT, "-p", "MainPID", "--value"], text=True
        )
        return int(out.strip() or 0)

    def in_cubelet_ns(
        self, *argv: str, check: bool = True
    ) -> subprocess.CompletedProcess:
        # Cubelet runs plugins in its own mount namespace; look there.
        pid = self.cubelet_pid()
        assert pid > 0, f"{CUBELET_UNIT} is not running"
        return subprocess.run(
            ["nsenter", f"--mount=/proc/{pid}/ns/mnt", *argv],
            capture_output=True,
            text=True,
            check=check,
            timeout=30,
        )

    def mount_dir(self, volume_id: str) -> str:
        return f"{VOLUME_BASE_DIR}/s3-{volume_id}"

    def mounted(self, volume_id: str) -> bool:
        return (
            self.in_cubelet_ns(
                "mountpoint", "-q", self.mount_dir(volume_id), check=False
            ).returncode
            == 0
        )

    def restart_cubelet(self) -> None:
        old = self.cubelet_pid()
        subprocess.run(["systemctl", "restart", CUBELET_UNIT], check=True, timeout=120)

        def _ready() -> bool:
            pid = self.cubelet_pid()
            if pid in (0, old):
                return False
            return (
                subprocess.run(
                    [self.cubecli, "--address", self.address, "cubebox", "ls"],
                    capture_output=True,
                    timeout=15,
                    check=False,
                ).returncode
                == 0
            )

        wait_until(_ready, timeout=120, interval=2, description=f"{CUBELET_UNIT} ready")

    def boot_id(self, path: str = BOOT_ID_PATH) -> str:
        return self.in_cubelet_ns("cat", path).stdout.strip()

    def restart_with_fake_boot_id(self, path: str, cleanup: ExitStack) -> None:
        # The shims are still alive. Keep syncStateBootID from deleting their
        # task bundles, but leave the volume store's previous boot ID untouched.
        real = self.boot_id()
        assert self.boot_id(STATE_BOOT_ID_PATH) == real
        cleanup.callback(self.restart_cubelet)
        for target in (STATE_BOOT_ID_PATH, BOOT_ID_PATH):
            self.in_cubelet_ns("mount", "--bind", path, target)
            cleanup.callback(self.in_cubelet_ns, "umount", target)
        self.restart_cubelet()
        assert self.boot_id() != real

    def lose_mount(self, volume_id: str) -> None:
        self.in_cubelet_ns("umount", "-l", self.mount_dir(volume_id))

    def spy_plugin(self, workdir) -> PluginSpy:
        """Record every plugin call Cubelet makes, without changing its result.

        Cubelet runs the plugin binary per operation, so a wrapper bind-mounted
        over it in the Cubelet mount namespace takes effect at once and is
        removed by a plain umount. The real binary is copied aside and gets its
        config through CUBE_S3_CONFIG, since it no longer sits next to it.
        """
        real = workdir / "plugin-real"
        shutil.copy2(PLUGIN_BIN, real)
        log = workdir / "plugin-calls.log"
        log.touch()
        wrapper = workdir / "plugin-spy"
        conf = os.path.join(os.path.dirname(PLUGIN_BIN), "volume-s3.conf")
        wrapper.write_text(
            "#!/bin/sh\n"
            f"printf '%s\\n' \"$*\" >> '{log}'\n"
            f'CUBE_S3_CONFIG="${{CUBE_S3_CONFIG:-{conf}}}" exec \'{real}\' "$@"\n'
        )
        wrapper.chmod(0o755)
        self.in_cubelet_ns("mount", "--bind", str(wrapper), PLUGIN_BIN)
        return PluginSpy(self, log)

    def wait_sandboxes_visible(self, *adapters) -> None:
        # Right after a Cubelet restart the API answers 404/500 for live
        # sandboxes until the node is reported again; safe_kill would take a
        # 404 as "already gone" and skip the delete.
        def _visible() -> bool:
            for adapter in adapters:
                try:
                    adapter.info()
                except Exception:  # noqa: BLE001 - still recovering
                    return False
            return True

        wait_until(
            _visible,
            timeout=180,
            interval=2,
            description="sandboxes visible after restart",
        )


class PluginSpy:
    def __init__(self, node: Node, log) -> None:
        self.node = node
        self.log = log

    def attach_refcounts(self, volume_id: str) -> list[int]:
        """--ref-count of every attach of volume_id seen so far."""
        found: list[int] = []
        for line in self.log.read_text().splitlines():
            if (
                " --op attach " not in f" {line} "
                or f" --volume-id {volume_id} " not in f" {line} "
            ):
                continue
            match = re.search(r"(?:^| )--ref-count (\d+)(?: |$)", line)
            found.append(int(match.group(1)) if match else 0)
        return found

    def remove(self) -> None:
        self.node.in_cubelet_ns("umount", PLUGIN_BIN, check=False)


def create_with_volume(
    sdk_backend, config, volume_id: str, role: str, *, after_restart=False
):
    def _create():
        return create_adapter_with_capacity_retry(
            sdk_backend,
            config,
            metadata={
                "test_suite": "sdk_compat",
                "test_role": role,
                "test_backend": sdk_backend,
            },
            create_options={
                "volumeMounts": [{"name": volume_id, "path": VOLUME_MOUNT_PATH}]
            },
        )

    if not after_restart:
        return _create()
    # The template replica on this node is reported ready again only some
    # time after Cubelet restarts.
    deadline = time.monotonic() + 180
    while True:
        try:
            return _create()
        except Exception as exc:
            if "no ready replica" not in str(exc) or time.monotonic() > deadline:
                raise
            time.sleep(3)


def read_ok(adapter, path: str, expect: str) -> None:
    result = adapter.run_command(f"cat {path}")
    assert result.exit_code == 0 and result.stdout.strip() == expect, (
        f"read {path} in {adapter.sandbox_id}: rc={result.exit_code} "
        f"stdout={result.stdout!r} stderr={result.stderr!r}"
    )


def test_cubelet_restart_keeps_volume_holders(sdk_backend, sdk_e2e_config, node):
    payload = f"restart-{uuid.uuid4().hex}"
    path = f"{VOLUME_MOUNT_PATH}/restart.txt"
    wait = sdk_e2e_config.volume_refcount_wait

    with managed_volume(sdk_e2e_config) as (volume_id, api):
        a = b = None
        try:
            a = create_with_volume(
                sdk_backend, sdk_e2e_config, volume_id, "volume_restart_a"
            )
            b = create_with_volume(
                sdk_backend, sdk_e2e_config, volume_id, "volume_restart_b"
            )
            a.write_file(path, payload)
            assert a.run_command("sync").exit_code == 0
            assert node.mounted(volume_id)

            node.restart_cubelet()
            node.wait_sandboxes_visible(a, b)

            # The holders survived, so removing A must leave the mount for B.
            assert not safe_kill(a, sdk_e2e_config)
            a = None
            assert node.mounted(volume_id), (
                "volume unmounted while sandbox B still uses it"
            )
            read_ok(b, path, payload)
            assert wait_delete_volume_status(api, volume_id, 409, timeout=wait) == 409

            assert not safe_kill(b, sdk_e2e_config)
            b = None
            wait_until(
                lambda: not node.mounted(volume_id),
                timeout=wait,
                description="last detach unmount",
            )
            assert wait_delete_volume_status(api, volume_id, 204, timeout=wait) == 204
        finally:
            for adapter in (a, b):
                if adapter is not None:
                    safe_kill(adapter, sdk_e2e_config)


def test_new_boot_remounts_volume_without_second_reference(
    sdk_backend, sdk_e2e_config, node, tmp_path
):
    payload = f"reboot-{uuid.uuid4().hex}"
    path = f"{VOLUME_MOUNT_PATH}/reboot.txt"
    wait = sdk_e2e_config.volume_refcount_wait
    fake = tmp_path / "boot_id"
    fake.write_text(f"{uuid.uuid4()}\n")
    fake.chmod(0o444)

    with managed_volume(sdk_e2e_config) as (volume_id, api), ExitStack() as cleanup:
        a = b = spy = None
        try:
            spy = node.spy_plugin(tmp_path)
            a = create_with_volume(
                sdk_backend, sdk_e2e_config, volume_id, "volume_reboot_a"
            )
            assert spy.attach_refcounts(volume_id) == [0]
            a.write_file(path, payload)
            assert a.run_command("sync").exit_code == 0
            assert node.mounted(volume_id)

            # "Reboot": new boot_id for Cubelet, and the host mount is gone.
            node.restart_with_fake_boot_id(str(fake), cleanup)
            node.wait_sandboxes_visible(a)
            node.lose_mount(volume_id)
            assert not node.mounted(volume_id)

            b = create_with_volume(
                sdk_backend,
                sdk_e2e_config,
                volume_id,
                "volume_reboot_b",
                after_restart=True,
            )
            assert spy.attach_refcounts(volume_id) == [0, 0], (
                "attach after a new boot must ask the plugin to mount again"
            )
            assert node.mounted(volume_id)
            read_ok(b, path, payload)

            # A still holds the volume; B's attach must not have added a second
            # node reference, or the volume could never be deleted below.
            assert not safe_kill(a, sdk_e2e_config)
            a = None
            assert node.mounted(volume_id)
            assert wait_delete_volume_status(api, volume_id, 409, timeout=wait) == 409

            assert not safe_kill(b, sdk_e2e_config)
            b = None
            wait_until(
                lambda: not node.mounted(volume_id),
                timeout=wait,
                description="last detach unmount",
            )
            assert wait_delete_volume_status(api, volume_id, 204, timeout=wait) == 204
        finally:
            for adapter in (a, b):
                if adapter is not None:
                    safe_kill(adapter, sdk_e2e_config)
            if spy is not None:
                spy.remove()
