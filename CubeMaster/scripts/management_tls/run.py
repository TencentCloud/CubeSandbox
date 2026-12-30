#!/usr/bin/env python3
# SPDX-License-Identifier: Apache-2.0
"""Run the volume admission tests over plaintext and mTLS loopback connections in a Linux builder."""

import argparse
import json
import os
from pathlib import Path
import subprocess
import tempfile


HERE = Path(__file__).resolve().parent
ROOT = HERE.parents[2]
TESTS = ("TestManagementVolumeWireRevocation", "TestManagementHotplugWireRevocation",
         "TestManagementResumeWireRevocation", "TestManagementPlaintextHandlerRejection")


def main():
    argparse.ArgumentParser(description=__doc__).parse_args()
    master = ROOT / "CubeMaster"
    config = master / "conf.yaml"
    package = master / "pkg/service/sandbox"
    gate = ROOT / "Cubelet/services/server/management/server.go"
    test = HERE / "testdata/management_wire_test.go"
    for path in (gate, test, master / "go.mod", config, package / "volume_admission_test.go"):
        if not path.is_file():
            raise SystemExit(f"missing file: {path}")

    # Use Master internals and the actual Cubelet gate without adding a
    # dependency between the two Go modules or writing into either checkout.
    files = {str(package / test.name): str(test), str(HERE / "server.go"): str(gate)}
    env = dict(os.environ, GOWORK="off", CUBE_MASTER_CONFIG_PATH=str(config), CI="true")
    with tempfile.TemporaryDirectory(prefix="management-tls-") as tmp:
        overlay = Path(tmp) / "overlay.json"
        overlay.write_text(json.dumps({"Replace": files}), encoding="utf-8")
        cmd = [
            "go", "-C", str(master), "test", f"-overlay={overlay}", "-race",
            "-short", "-p", "4", "-count=1", "-mod=readonly",
            "-gcflags=all=-l",
            "-v", "./pkg/service/sandbox", "-run", "^(" + "|".join(TESTS) + ")$",
        ]
        # Go also returns zero for skipped or unmatched tests.
        pending = set(TESTS)
        with subprocess.Popen(cmd, env=env, stdout=subprocess.PIPE, text=True) as proc:
            for line in proc.stdout:
                print(line, end="", flush=True)
                if line.startswith("--- PASS: "):
                    pending.discard(line.split()[2])
        if proc.returncode:
            raise SystemExit(proc.returncode)
        if pending:
            raise SystemExit("Missing test results: " + ", ".join(sorted(pending)))
    print(f"PASS management transport, {len(TESTS)} volume lifecycle checks")


if __name__ == "__main__":
    main()
