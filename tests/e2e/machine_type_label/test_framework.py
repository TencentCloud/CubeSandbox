# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0

"""Hermetic checks for the label helpers.

These run in a plain ``pytest`` invocation (no cluster needed) and pin the
client-side parsing rules that the live tests rely on.
"""

from __future__ import annotations

from unittest.mock import patch

import pytest

from ops_client import MACHINE_TYPE_KEY, OpsClient

pytestmark = [pytest.mark.framework]


def test_internal_nodes_uses_only_control_plane_token(monkeypatch) -> None:
    client = OpsClient("http://ops", "user", "password")
    monkeypatch.setenv("CUBE_CONTROL_PLANE_TOKEN", " , new ,old")
    with patch("ops_client.urlopen") as send:
        response = send.return_value.__enter__.return_value
        response.status = 200
        response.read.return_value = b'{"accessToken":"jwt"}'
        client.login()
        response.read.return_value = b"[]"
        client.list_nodes()
        client.internal_nodes()
        monkeypatch.delenv("CUBE_CONTROL_PLANE_TOKEN")
        client.internal_nodes()
    headers = [call.args[0].get_header("Authorization") for call in send.call_args_list]
    assert headers == [None, "Bearer jwt", "Bearer new", None]


def test_machine_type_key_is_the_protocol_value() -> None:
    # Cross-module protocol constant: must match CubeOps
    # model.LabelMachineType and restoreplace.MachineTypeLabelKey.
    assert MACHINE_TYPE_KEY == "cube.cubesandbox.io/machine-type"


def test_label_url_encoding_keeps_slash_in_query() -> None:
    from urllib.parse import quote

    assert quote(MACHINE_TYPE_KEY, safe="") == "cube.cubesandbox.io%2Fmachine-type"
