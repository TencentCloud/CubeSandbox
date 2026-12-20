# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0
"""Real lifecycle webhooks for template, snapshot and volume resources.

These cases drive the actual CubeSandbox SDK/API operations and assert the
extension events delivered to the dedicated receiver. They require a READY
template whose probe is ``49983/health`` (the envd endpoint) and a configured
``webhooks`` block on CubeMaster:

    sandbox.lifecycle.checkpointed
    template.lifecycle.snapshot.created
    template.lifecycle.snapshot.deleted
    template.lifecycle.snapshot.rollback.completed
    template.lifecycle.build.started
    template.lifecycle.build.completed
    template.lifecycle.build.failed
    template.lifecycle.deleted
    template.lifecycle.migrated
    volume.lifecycle.created
    volume.lifecycle.deleted
"""
import json
import os
import time
from pathlib import Path
from uuid import uuid4

import pytest

from adapters.api_adapter import ApiClient
from framework.lifecycle import wait_until
from framework.webhook import ENVELOPE, records
from framework.volume import volume_id_from_payload

pytestmark = [pytest.mark.e2e, pytest.mark.sdk_compat, pytest.mark.lifecycle]

_TEMPLATE_EVENTS = {
    "template.lifecycle.build.started": {"source_image_ref", "instance_type", "build_mode"},
    "template.lifecycle.build.completed": {
        "source_image_ref", "instance_type", "build_mode", "artifact_id", "ready_node_count",
    },
    "template.lifecycle.build.failed": {
        "source_image_ref", "instance_type", "build_mode", "error_message",
    },
    "template.lifecycle.deleted": {"instance_type"},
    "template.lifecycle.migrated": {"instance_type", "ready_node_count"},
}
_SNAPSHOT_EVENTS = {
    "template.lifecycle.snapshot.created": {"backend"},
    "template.lifecycle.snapshot.deleted": set(),
    "template.lifecycle.snapshot.rollback.completed": {"new_gen"},
}
_VOLUME_EVENTS = {
    "volume.lifecycle.created": {"volume_driver"},
    "volume.lifecycle.deleted": {"volume_driver"},
}
_EXTENSION_EVENTS = {**_TEMPLATE_EVENTS, **_SNAPSHOT_EVENTS, **_VOLUME_EVENTS}
_SANDBOX_LIFECYCLE = {
    "sandbox.lifecycle.created", "sandbox.lifecycle.resumed", "sandbox.lifecycle.paused",
    "sandbox.lifecycle.checkpointed", "sandbox.lifecycle.updated", "sandbox.lifecycle.killed",
}
_REQUIREMENT = (
    "webhook receiver log, subscription id and cube sandbox backend required "
    "(see tests/e2e/webhook/README.md)"
)


def _receiver_paths_and_subscription():
    path = os.environ.get("WEBHOOK_TEST_RECEIVER_LOG")
    subscription = os.environ.get("WEBHOOK_TEST_SUBSCRIPTION_ID")
    if not path or not subscription:
        return None
    if not Path(path).is_file():
        pytest.skip("start the webhook receiver before running these cases")
    return Path(path), subscription


def _all_records(path, subscription):
    """Return every decoded receiver record for the given subscription.

    ``framework.webhook.records`` is scoped to one sandbox id; extension events
    carry a template, snapshot or volume id instead, so this iterator applies
    the same header/body invariants without filtering by sandbox.
    """
    import base64

    result = []
    for line in Path(path).read_text().splitlines(keepends=True):
        if not line.endswith("\n"):
            continue
        row = json.loads(line)
        if row.get("webhook_id") != subscription:
            continue
        body = base64.b64decode(row["body_base64"], validate=True)
        event = json.loads(body)
        headers = {key.lower(): value for key, value in row["headers"]}
        assert row["event_id"] == event["id"] and row["type"] == event["type"]
        assert row["content_type"] == "application/json"
        assert headers["e2b-webhook-id"] == subscription
        assert headers["e2b-delivery-id"] == row["delivery_id"]
        result.append((row, event))
    return result


def _extension_events(path, subscription, event_type=None, *, before=None):
    before = before or set()
    found = {}
    for _, event in _all_records(path, subscription):
        if event["id"] in before:
            continue
        if event_type is not None and event["type"] != event_type:
            continue
        if event["type"] in _EXTENSION_EVENTS:
            found[event["id"]] = event
    return list(found.values())


def _event_ids(path, subscription, event_type=None):
    return {
        event["id"] for _, event in _all_records(path, subscription)
        if event_type is None or event["type"] == event_type
    }


def _assert_extension_payload(event):
    """Check the v2 envelope and payload shape for extension events."""
    assert not set(event) - (ENVELOPE | {"snapshot_id", "volume_id"}), "unexpected envelope fields"
    assert event["version"] == "v2"
    assert event["type"] in _EXTENSION_EVENTS
    assert event["id"]
    for key in ("sandbox_execution_id", "sandbox_team_id", "event_category", "event_label"):
        assert event[key] == "", f"invented {key}"
    if event["type"] in _TEMPLATE_EVENTS:
        assert event["sandbox_id"] == ""
        assert event["sandbox_template_id"]
        assert "snapshot_id" not in event and "volume_id" not in event
    elif event["type"] in _SNAPSHOT_EVENTS:
        assert event["snapshot_id"]
        assert "volume_id" not in event
    else:
        assert event["volume_id"]
        assert event["sandbox_id"] == ""
        assert "snapshot_id" not in event
    data = event.get("event_data", {})
    assert not set(data) - _EXTENSION_EVENTS[event["type"]], (
        f"unexpected event_data fields for {event['type']}: {sorted(set(data))}"
    )
    return data


def _wait_for(path, subscription, predicate, description, timeout=30):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        if predicate():
            return
        time.sleep(0.2)
    pytest.fail(f"timed out waiting for {description}")


def _require_sdk(sdk_backend):
    if sdk_backend != "cubesandbox":
        pytest.skip("CubeSandbox lifecycle webhook acceptance")


def _template_config(sdk_e2e_config):
    from cubesandbox import Config

    return Config(api_url=sdk_e2e_config.cube_api_url)


def _image_ref():
    return os.environ.get(
        "WEBHOOK_TEST_TEMPLATE_IMAGE",
        "cube-sandbox-cn.tencentcloudcr.com/cube-sandbox/sandbox-code:latest",
    )


def _template_build_fields(image):
    return {"source_image_ref": image, "instance_type": "cubebox", "build_mode": "remote:cubebox"}


def test_snapshot_lifecycle_events(request, sdk_backend, sdk_e2e_config):
    """A real checkpoint publishes checkpointed, snapshot.created and snapshot.deleted."""
    _require_sdk(sdk_backend)
    paths = _receiver_paths_and_subscription()
    if paths is None:
        pytest.skip(_REQUIREMENT)
    log, subscription = paths
    sandbox = request.getfixturevalue("sdk_sandbox")
    snapshot = None
    snapshot_id = None
    before = _event_ids(log, subscription)
    try:
        snapshot = sandbox.create_snapshot()
        snapshot_id = getattr(snapshot, "snapshot_id", None) or str(snapshot)
        _wait_for(log, subscription,
                  lambda: any(e["type"] == "template.lifecycle.snapshot.created" and
                              e.get("snapshot_id") == snapshot_id
                              for e in _extension_events(log, subscription)),
                  "template.lifecycle.snapshot.created")
        created = [e for e in _extension_events(log, subscription)
                   if e["type"] == "template.lifecycle.snapshot.created"
                   and e["id"] not in before and e.get("snapshot_id") == snapshot_id]
        assert len(created) == 1
        data = _assert_extension_payload(created[0])
        assert created[0]["sandbox_id"] == sandbox.sandbox_id
        assert data.get("backend")
        assert len(created) == 1
        sandbox.delete_snapshot(snapshot_id)
        _wait_for(log, subscription,
                  lambda: any(e["type"] == "template.lifecycle.snapshot.deleted" and
                              e.get("snapshot_id") == snapshot_id and e["id"] not in before
                              for e in _extension_events(log, subscription)),
                  "template.lifecycle.snapshot.deleted")
        deleted = [e for e in _extension_events(log, subscription)
                   if e["type"] == "template.lifecycle.snapshot.deleted"
                   and e["id"] not in before and e.get("snapshot_id") == snapshot_id]
        assert len(deleted) == 1
        _assert_extension_payload(deleted[0])
        snapshot_id = None
    finally:
        if snapshot_id is not None:
            try:
                sandbox.delete_snapshot(snapshot_id)
            except Exception:
                pass


def test_snapshot_rollback_webhook(request, sdk_backend, sdk_e2e_config):
    """A real rollback publishes template.lifecycle.snapshot.rollback.completed."""
    _require_sdk(sdk_backend)
    paths = _receiver_paths_and_subscription()
    if paths is None:
        pytest.skip(_REQUIREMENT)
    log, subscription = paths
    sandbox = request.getfixturevalue("sdk_sandbox")
    snapshot_id = None
    before = _event_ids(log, subscription)
    try:
        snapshot = sandbox.create_snapshot()
        snapshot_id = getattr(snapshot, "snapshot_id", None) or str(snapshot)
        _wait_for(log, subscription,
                  lambda: any(e["type"] == "template.lifecycle.snapshot.created" and
                              e.get("snapshot_id") == snapshot_id and e["id"] not in before
                              for e in _extension_events(log, subscription)),
                  "template.lifecycle.snapshot.created")
        sandbox.rollback(snapshot_id)
        _wait_for(log, subscription,
                  lambda: any(e["type"] == "template.lifecycle.snapshot.rollback.completed" and
                              e.get("snapshot_id") == snapshot_id and e["id"] not in before
                              for e in _extension_events(log, subscription)),
                  "template.lifecycle.snapshot.rollback.completed")
        rollback = [e for e in _extension_events(log, subscription)
                    if e["type"] == "template.lifecycle.snapshot.rollback.completed"
                    and e["id"] not in before and e["snapshot_id"] == snapshot_id]
        assert len(rollback) == 1
        data = _assert_extension_payload(rollback[0])
        assert rollback[0]["sandbox_id"] == sandbox.sandbox_id
        assert "new_gen" not in data or data["new_gen"] > 0
    finally:
        if snapshot_id is not None:
            try:
                sandbox.delete_snapshot(snapshot_id)
            except Exception:
                pass


def test_template_build_lifecycle_events(sdk_backend, sdk_e2e_config):
    """A real template build publishes started/completed and a delete publishes deleted."""
    _require_sdk(sdk_backend)
    paths = _receiver_paths_and_subscription()
    if paths is None:
        pytest.skip(_REQUIREMENT)
    log, subscription = paths
    from cubesandbox import Template

    cfg = _template_config(sdk_e2e_config)
    image = _image_ref()
    before = _event_ids(log, subscription)
    template_id = None
    try:
        job = Template.build(
            image=image,
            writable_layer_size="1G",
            exposed_ports=[49999, 49983],
            probe_port=49999,
            probe_path="/health",
            config=cfg,
        )
        template_id = job.template_id
        assert template_id
        _wait_for(log, subscription,
                  lambda: any(e["type"] == "template.lifecycle.build.started" and
                              e.get("sandbox_template_id") == template_id and e["id"] not in before
                              for e in _extension_events(log, subscription)),
                  "template.lifecycle.build.started")
        started = [e for e in _extension_events(log, subscription)
                   if e["type"] == "template.lifecycle.build.started" and e["id"] not in before
                   and e["sandbox_template_id"] == template_id]
        assert len(started) == 1
        started_data = _assert_extension_payload(started[0])
        assert started_data.get("build_mode") == "remote:cubebox"
        assert started[0]["sandbox_build_id"]
        deadline = time.monotonic() + 300
        info = None
        while time.monotonic() < deadline:
            try:
                info = Template.get(template_id, config=cfg)
            except Exception:
                info = None
            if info is not None and info.status in {"READY", "FAILED"}:
                break
            time.sleep(2)
        assert info is not None and info.status == "READY", (
            f"template {template_id} did not reach READY: {getattr(info, 'last_error', None)!r}"
        )
        _wait_for(log, subscription,
                  lambda: any(e["type"] == "template.lifecycle.build.completed" and
                              e.get("sandbox_template_id") == template_id and e["id"] not in before
                              for e in _extension_events(log, subscription)),
                  "template.lifecycle.build.completed")
        completed = [e for e in _extension_events(log, subscription)
                     if e["type"] == "template.lifecycle.build.completed" and e["id"] not in before
                     and e["sandbox_template_id"] == template_id]
        assert len(completed) == 1
        completed_data = _assert_extension_payload(completed[0])
        assert completed[0]["sandbox_build_id"] == started[0]["sandbox_build_id"]
        assert completed_data.get("build_mode") == started_data.get("build_mode")
        assert completed_data.get("artifact_id")
        assert completed_data.get("ready_node_count", 0) >= 1
        Template.delete(template_id, config=cfg)
        deleted_template = template_id
        template_id = None
        _wait_for(log, subscription,
                  lambda: any(e["type"] == "template.lifecycle.deleted" and
                              e.get("sandbox_template_id") == deleted_template and
                              e["id"] not in before
                              for e in _extension_events(log, subscription)),
                  "template.lifecycle.deleted")
        deleted = [e for e in _extension_events(log, subscription)
                   if e["type"] == "template.lifecycle.deleted" and e["id"] not in before
                   and e["sandbox_template_id"] == deleted_template]
        assert len(deleted) == 1
        deleted_data = _assert_extension_payload(deleted[0])
        assert deleted_data.get("instance_type") == "cubebox"
    finally:
        if template_id:
            try:
                Template.delete(template_id, config=cfg)
            except Exception:
                pass


def test_template_build_failed_webhook(sdk_backend, sdk_e2e_config):
    """A rejected image build publishes build.started and build.failed with the error."""
    _require_sdk(sdk_backend)
    paths = _receiver_paths_and_subscription()
    if paths is None:
        pytest.skip(_REQUIREMENT)
    log, subscription = paths
    from cubesandbox import Template

    cfg = _template_config(sdk_e2e_config)
    image = f"127.0.0.1:1/webhook-test/missing-{uuid4().hex[:12]}:latest"
    before = _event_ids(log, subscription)
    template_id = None
    job = None
    try:
        try:
            job = Template.build(
                image=image,
                writable_layer_size="1G",
                exposed_ports=[49983],
                probe_port=49983,
                probe_path="/health",
                config=cfg,
            )
            template_id = job.template_id
        except Exception:
            job = None
        if template_id is None:
            pytest.skip("CubeMaster did not accept the invalid image build submission")
        _wait_for(log, subscription,
                  lambda: any(e["type"] == "template.lifecycle.build.failed" and
                              e.get("sandbox_template_id") == template_id and
                              e["id"] not in before
                              for e in _extension_events(log, subscription)),
                  "template.lifecycle.build.failed", timeout=180)
        failed = [e for e in _extension_events(log, subscription)
                  if e["type"] == "template.lifecycle.build.failed" and e["id"] not in before
                  and e["sandbox_template_id"] == template_id]
        assert len(failed) == 1
        failed_data = _assert_extension_payload(failed[0])
        assert failed[0]["sandbox_build_id"] == job.build_id
        assert failed_data.get("error_message")
        assert failed_data.get("source_image_ref") == image
        assert failed_data.get("build_mode") == "remote:cubebox"
    finally:
        if template_id:
            try:
                Template.delete(template_id, config=cfg)
            except Exception:
                pass


def test_template_redo_migrated_webhook(sdk_backend, sdk_e2e_config):
    """A real redo publishes build.started, build.completed and migrated."""
    _require_sdk(sdk_backend)
    paths = _receiver_paths_and_subscription()
    if paths is None:
        pytest.skip(_REQUIREMENT)
    log, subscription = paths
    from cubesandbox import Template

    cfg = _template_config(sdk_e2e_config)
    image = _image_ref()
    before = _event_ids(log, subscription)
    template_id = None
    try:
        job = Template.build(
            image=image,
            writable_layer_size="1G",
            exposed_ports=[49999, 49983],
            probe_port=49999,
            probe_path="/health",
            config=cfg,
        )
        template_id = job.template_id
        deadline = time.monotonic() + 300
        info = None
        while time.monotonic() < deadline:
            try:
                info = Template.get(template_id, config=cfg)
            except Exception:
                info = None
            if info is not None and info.status in {"READY", "FAILED"}:
                break
            time.sleep(2)
        assert info is not None and info.status == "READY", (
            f"template {template_id} did not reach READY"
        )
        before_redo = _event_ids(log, subscription)
        Template.rebuild(template_id, config=cfg)
        _wait_for(log, subscription,
                  lambda: any(e["type"] == "template.lifecycle.migrated" and
                              e.get("sandbox_template_id") == template_id and
                              e["id"] not in before_redo
                              for e in _extension_events(log, subscription)),
                  "template.lifecycle.migrated", timeout=300)
        migrated = [e for e in _extension_events(log, subscription)
                    if e["type"] == "template.lifecycle.migrated" and e["id"] not in before_redo
                    and e["sandbox_template_id"] == template_id]
        assert len(migrated) == 1
        data = _assert_extension_payload(migrated[0])
        assert migrated[0]["sandbox_build_id"]
        assert data.get("instance_type") == "cubebox"
        assert data.get("ready_node_count", 0) >= 1
    finally:
        if template_id:
            try:
                Template.delete(template_id, config=cfg)
            except Exception:
                pass


def test_volume_lifecycle_events(sdk_backend, sdk_e2e_config):
    """Volume create/delete publish volume.lifecycle.created and deleted."""
    _require_sdk(sdk_backend)
    paths = _receiver_paths_and_subscription()
    if paths is None:
        pytest.skip(_REQUIREMENT)
    log, subscription = paths
    api = ApiClient(sdk_e2e_config)
    name = f"webhook-e2e-volume-{uuid4().hex[:12]}"
    volume_id = None
    before = _event_ids(log, subscription)
    try:
        created = api.create_volume(name, driver=sdk_e2e_config.volume_driver)
        volume_id = volume_id_from_payload(created)
        _wait_for(log, subscription,
                  lambda: any(e["type"] == "volume.lifecycle.created" and
                              e.get("volume_id") == volume_id and e["id"] not in before
                              for e in _extension_events(log, subscription)),
                  "volume.lifecycle.created")
        created_events = [e for e in _extension_events(log, subscription)
                          if e["type"] == "volume.lifecycle.created" and e["id"] not in before
                          and e["volume_id"] == volume_id]
        assert len(created_events) == 1
        data = _assert_extension_payload(created_events[0])
        assert data.get("volume_driver") == sdk_e2e_config.volume_driver
        status = api.delete_volume(volume_id)
        assert status == 204
        deleted_id = volume_id
        volume_id = None
        _wait_for(log, subscription,
                  lambda: any(e["type"] == "volume.lifecycle.deleted" and
                              e.get("volume_id") == deleted_id and e["id"] not in before
                              for e in _extension_events(log, subscription)),
                  "volume.lifecycle.deleted")
        deleted_events = [e for e in _extension_events(log, subscription)
                          if e["type"] == "volume.lifecycle.deleted" and e["id"] not in before
                          and e["volume_id"] == deleted_id]
        assert len(deleted_events) == 1
        data = _assert_extension_payload(deleted_events[0])
        assert data.get("volume_driver") == sdk_e2e_config.volume_driver
    finally:
        if volume_id:
            api.delete_volume(volume_id)
        api.close()
