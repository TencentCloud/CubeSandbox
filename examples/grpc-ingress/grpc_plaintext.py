#!/usr/bin/env python3
# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0
#
# Dial a sandbox service through CubeProxy plaintext gRPC ingress (port 9090).
#
# The Python SDK's commands/files APIs use HTTP/Connect on CubeProxy HTTP/HTTPS.
# This script shows the native gRPC client path:
#   dial  <CUBE_PROXY_NODE_IP>:9090
#   set   :authority to <container_port>-<sandbox_id>
#
# Run:
#     cp .env.example .env   # fill in values
#     pip install -r requirements.txt
#     python grpc_plaintext.py
#
# Optional: GRPC_VERIFY_RPC=1 also makes a real envd RPC round trip after
# the channel is ready. It only succeeds on templates built with the opt-in
# Rust envd (cube-envd), which serves gRPC over h2c; the default envd in
# standard template images only answers HTTP/1.1 and is not reachable
# through the gRPC ingress.

import os
import sys

import grpc
from cubesandbox import Sandbox

from env_utils import load_local_dotenv

load_local_dotenv()

PROXY_IP = os.environ.get("CUBE_PROXY_NODE_IP")
GRPC_PORT = int(os.environ.get("CUBE_PROXY_GRPC_PORT", "9090"))
ENVD_PORT = int(os.environ.get("ENVD_PORT", "49983"))
TEMPLATE_ID = os.environ.get("CUBE_TEMPLATE_ID")

if not PROXY_IP:
    sys.exit("CUBE_PROXY_NODE_IP is required (CubeProxy IP reachable from this host)")
if not TEMPLATE_ID:
    sys.exit("CUBE_TEMPLATE_ID is required")


def main() -> None:
    print(f"creating sandbox from template {TEMPLATE_ID}")
    with Sandbox.create(template=TEMPLATE_ID, timeout=300) as sandbox:
        authority = f"{ENVD_PORT}-{sandbox.sandbox_id}"
        target = f"{PROXY_IP}:{GRPC_PORT}"
        print(f"dialing {target} with :authority={authority}")

        channel = grpc.insecure_channel(
            target,
            options=(("grpc.default_authority", authority),),
        )
        try:
            grpc.channel_ready_future(channel).result(timeout=15)
            print("gRPC channel is READY (CubeProxy routed the connection)")

            # A ready channel only proves transport connectivity. Optionally
            # make a real envd RPC round trip with GRPC_VERIFY_RPC=1: it is
            # opt-in because the default envd in standard template images only
            # answers HTTP/1.1 and is not reachable through the gRPC ingress,
            # so this step only succeeds on templates built with the Rust envd
            # (cube-envd), which serves gRPC over h2c. Runs inside this try so
            # the channel is still open; sys.exit below raises SystemExit,
            # which the except clauses here cannot swallow, and the finally
            # still closes the channel on every path.
            if os.environ.get("GRPC_VERIFY_RPC", "") == "1":
                list_rpc = channel.unary_unary(
                    "/process.Process/List",
                    request_serializer=lambda message: message,
                    response_deserializer=lambda message: message,
                )
                try:
                    list_rpc(b"", timeout=30)
                    print("envd RPC round trip OK (process.Process/List returned grpc-status 0)")
                except grpc.RpcError as exc:
                    sys.exit(
                        "envd RPC failed through the gRPC ingress: "
                        f"{exc.code().name} {exc.details()} (the default envd in "
                        "standard template images only answers HTTP/1.1; use the "
                        "HTTP ingress for envd, or build the template with the "
                        "opt-in Rust envd (cube-envd), which serves gRPC over HTTP/2)"
                    )
        except grpc.FutureTimeoutError:
            sys.exit(
                f"timed out connecting to {target} "
                f"(is CubeProxy gRPC ingress listening on :{GRPC_PORT}?)"
            )
        except grpc.RpcError as exc:
            sys.exit(f"gRPC connection failed: {exc}")
        finally:
            channel.close()

    print("sandbox deleted")


if __name__ == "__main__":
    main()
