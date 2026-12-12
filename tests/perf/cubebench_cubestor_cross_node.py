#!/usr/bin/env python3
# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0
"""Measure Cubestor snapshot cold start and pause/resume across Cube nodes.

Run this script directly on CUBE_CONTROL_NODE (for example c1). It uses the
local control-node Docker MySQL container and cubeopscli; it does not connect
to compute nodes over SSH.
"""

from cubebench_cubestor_local import main


if __name__ == "__main__":
    raise SystemExit(main("cross"))
