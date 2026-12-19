"""Dual-address origin and guest for the isolated test-tproxy target."""

import asyncio
import os
import socket
import ssl
import struct
import sys

DEST = "198.51.100.2"
L7_ONLY = "198.51.100.130"
KEEP = "keep.example.test"
DROP = "drop.example.test"
CA = "/etc/cube/ca/"
HTTP_PORTS = range(18080, 18087)


async def respond(reader, writer):
    try:
        request = await reader.readuntil(b"\r\n\r\n")
        ip, port = writer.get_extra_info("sockname")
        injected = b"\r\nx-inspection: inspected\r\n" in request.lower()
        body = f"{ip}:{port}:{int(injected)}".encode()
        headers = f"HTTP/1.1 200 OK\r\nContent-Length: {len(body)}\r\nConnection: close\r\n\r\n"
        writer.write(headers.encode() + body)
        await writer.drain()
    except (asyncio.IncompleteReadError, ConnectionError):
        pass  # Revoked while idle.
    finally:
        writer.close()


async def origin():
    tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    tls.load_cert_chain(CA + "placeholder.crt", CA + "placeholder.key")
    servers = []
    for port in (19443, 19993, 19090, *HTTP_PORTS):
        servers.append(await asyncio.start_server(
            respond, "0.0.0.0", port, ssl=tls if port in (19443, 19993) else None,
        ))
    await asyncio.gather(*(server.serve_forever() for server in servers))


async def request(pair, host, *, inspected=False, path="/ok", status=200):
    reader, writer = pair
    # Compare the guest's TCP destination with the origin's accepted socket.
    target, port = writer.get_extra_info("peername")
    writer.write(f"GET {path} HTTP/1.1\r\nHost: {host}:{port}\r\nConnection: close\r\n\r\n".encode())
    data = await asyncio.wait_for(reader.read(), timeout=5)
    writer.close()
    assert data.startswith(f"HTTP/1.1 {status} ".encode()), (host, port, data[:150])
    if status == 200:
        body = data.partition(b"\r\n\r\n")[2]
        assert body == f"{target}:{port}:{int(inspected)}".encode(), (host, target, port, body)


async def guest(mode):
    passthrough = ssl.create_default_context(cafile=CA + "placeholder.crt")
    inspection = ssl.create_default_context(cafile=CA + "cube-root-ca.crt")

    async def connect(host, port=19443, tls=passthrough, source=None, *, target=DEST):
        return await asyncio.wait_for(asyncio.open_connection(
            target, port, ssl=tls, server_hostname=host if tls else None, local_addr=source,
        ), timeout=5)

    if mode == "fallback":
        await request(await connect(DROP, 18080, None, target=L7_ONLY), DROP)
        await request(await connect(DROP, target=L7_ONLY), DROP)
        await request(await connect("inspect.example.test", 18080, None), "inspect.example.test", status=403)
        kept = await connect(KEEP)
        revoked, writer = await connect(DROP, target=L7_ONLY)
        print("ready", flush=True)  # Only deny_out changes, not the steering ports.
        assert await asyncio.wait_for(revoked.read(1), timeout=5) == b""
        writer.close()
        await request(kept, KEEP)
        await request(await connect(DROP, 18080, None, target=L7_ONLY), DROP, status=403)
        print("sandbox deny revoked idle default HTTPS and blocked HTTP; explicit TCP grant retained")
        return

    # The same Host/SNI must reach either address. Only DEST has a direct
    # CIDR grant; an unsteered connection to L7_ONLY cannot pass these probes.
    name = "inspect.example.test"
    for target in (DEST, L7_ONLY):
        for port in HTTP_PORTS:
            await request(await connect(KEEP, port, None, target=target), KEEP)
        await request(await connect(KEEP, 19993, target=target), KEEP)
        await request(await connect(name, tls=inspection, target=target), name, inspected=True)
    await request(await connect(DROP, 18086, None, target=L7_ONLY), DROP, status=403)
    await request(await connect(KEEP, 19090, None), KEEP)  # Unsteered TCP uses SNAT.
    # Python suppresses SNI for IP literals. Only independent IP authorization
    # is available here. A rule on 19443 must block the same no-SNI request.
    await request(await connect(DEST, 19993), DEST)
    try:
        await connect(DEST)
    except ssl.SSLCertVerificationError:
        raise  # A certificate must not have been issued.
    except (ConnectionError, ssl.SSLEOFError):
        pass
    else:
        raise AssertionError("no-SNI stream escaped inspection")
    await request(await connect(name, tls=inspection), name, path="/blocked", status=403)
    await request(await connect(name, tls=inspection), KEEP, status=403)

    # A reset frees the guest's source port immediately, but the proxy's
    # identity tuple must remain reserved until CubeVS reaps the pair.
    async def abort_and_reuse(source):
        _, aborted = await connect(DROP, source=source)
        aborted.get_extra_info("socket").setsockopt(
            socket.SOL_SOCKET, socket.SO_LINGER, struct.pack("ii", 1, 0)
        )
        aborted.transport.abort()
        await aborted.wait_closed()
        try:
            await connect(DROP, tls=None, source=source)
        except ConnectionRefusedError:
            return
        raise AssertionError(f"closed L7 tuple was reused before cleanup: {source}")

    reused = [("169.254.68.6", port) for port in range(25000, 25016)]
    await asyncio.gather(*(abort_and_reuse(source) for source in reused))

    kept = await connect(KEEP)
    count = int(os.environ.get("CUBE_TEST_STREAMS") or 16)
    assert 1 <= count <= 4096
    idle = []
    # Keep the load connections separate from the tuple-reuse probes.
    for start in range(0, count, 64):
        try:
            batch = range(start, min(start + 64, count))
            idle.extend(await asyncio.gather(*(
                connect(DROP, source=("169.254.68.6", 20000 + i)) for i in batch
            )))
        except Exception:
            print(f"failed after {start} established connections", file=sys.stderr)
            raise
    assert not any(reader.at_eof() for reader, _ in idle)
    print("ready", flush=True)  # Cubelet removes the exact grant.
    results = await asyncio.wait_for(asyncio.gather(*(r.read(1) for r, _ in idle)), timeout=5)
    assert all(data == b"" for data in results)
    await request(kept, KEEP)
    await request(await connect(DROP, tls=inspection), DROP, inspected=True)
    print(f"{count} idle streams closed, unaffected stream retained, reconnect inspected")

    # CLOSE expires after 10 s and the production reaper runs every 5 s.
    # Retry only an explicit RST. A timeout or wrong certificate must fail.
    async def reconnect(source):
        while True:
            try:
                pair = await connect(DROP, tls=inspection, source=source)
            except ConnectionRefusedError:
                await asyncio.sleep(0.5)
                continue
            await request(pair, DROP, inspected=True)
            return

    await asyncio.wait_for(asyncio.gather(*(reconnect(s) for s in reused)), timeout=20)
    print(f"{len(reused)} reused tuples refused before cleanup, inspected after reaping")


if __name__ == "__main__":
    asyncio.run(origin() if sys.argv[1] == "origin" else guest(sys.argv[1]))
