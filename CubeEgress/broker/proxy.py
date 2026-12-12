"""Private Unix-socket upstream for the CubeEgress named location."""

import asyncio
import base64
import ipaddress
import tempfile

from aiohttp import ClientError, ClientSession, ClientTimeout, DummyCookieJar, web
from multidict import CIMultiDict
from yarl import URL

from . import git_http, rewrite
from .vault import HOST, LIMITS

HOP = {
    "connection",
    "keep-alive",
    "proxy-authenticate",
    "proxy-authorization",
    "proxy-connection",
    "te",
    "trailer",
    "transfer-encoding",
    "upgrade",
}
MAX_BODY = 8 << 20


def filtered(headers):
    omit = HOP | {
        v.strip().lower() for line in headers.getall("Connection", []) for v in line.split(",")
    }
    return [
        (k, v)
        for k, v in headers.items()
        if k.lower() not in omit
        and not k.lower().startswith(("x-cube-", "x-accel-", "x-forwarded-"))
    ]


def prepare(vault, session, host, method, target, headers, source, git):
    pairs = [
        (k, v)
        for k, v in filtered(headers)
        if k.lower() not in {"host", "content-length", "forwarded", "x-real-ip", "expect"}
    ]
    content_type = headers.get("Content-Type", "")
    source.seek(0)
    with vault.request(*session, host) as resolve:
        if git:
            record = resolve("git", "header")
            if not record:
                raise PermissionError
            operation = git_http.authorize(
                record["repo"],
                record.get("allowed_push_refs", []),
                method,
                target,
                content_type,
                source,
            )
            if "Content-Encoding" in headers and not (
                operation == "fetch"
                and method == "POST"
                and headers.getall("Content-Encoding") == ["gzip"]
            ):
                raise PermissionError
            pairs = [(k, v) for k, v in pairs if k.lower() not in {"authorization", "cookie"}]
            encoded = base64.b64encode(("x-access-token:" + record["value"]).encode()).decode()
            pairs.append(("Authorization", "Basic " + encoded))
            data = source
        else:
            pairs = rewrite.headers(pairs, lambda t: resolve(t, "header"))
            data = bytearray()
            chunks = iter(lambda: source.read(16384), b"")
            encoded = headers.get("Content-Encoding", "identity").lower() != "identity"
            for part in rewrite.body(
                chunks, "" if encoded else content_type, lambda t: resolve(t, "body")
            ):
                if len(data) + len(part) > MAX_BODY:
                    raise ValueError("request too large")
                data.extend(part)
            data = bytes(data)
    return CIMultiDict([("Host", host), *pairs]), data


def application(vault, *, tls=None, upstream_port=443):
    import ssl

    if tls is None:
        tls = ssl.create_default_context()
    if not tls.check_hostname or tls.verify_mode != ssl.CERT_REQUIRED:
        raise ValueError("upstream TLS verification required")

    async def forward(request):
        h = request.headers
        for key in ("Host", "X-Cube-Sandbox", "X-Cube-Generation", "X-Cube-Destination"):
            if len(h.getall(key, [])) != 1:
                raise PermissionError
        host = h["Host"].lower()
        target = request.raw_path
        if (
            not HOST.fullmatch(host)
            or not target.startswith("/")
            or target.startswith("//")
            or "#" in target
            or len(h.getall("Content-Type", [])) > 1
            or request.method in ("CONNECT", "TRACE")
        ):
            raise PermissionError
        ip = ipaddress.IPv4Address(h["X-Cube-Destination"])
        session = h["X-Cube-Sandbox"], h["X-Cube-Generation"]

        def is_git():
            with vault.transaction() as db:
                _, bindings = vault.session(db, *session)
                return host == "github.com" and "git" in bindings

        git = await asyncio.to_thread(is_git)
        limit = LIMITS["upload"] if git else MAX_BODY
        with tempfile.SpooledTemporaryFile(max_size=MAX_BODY) as source:
            async for part in request.content.iter_chunked(65536):
                if source.tell() + len(part) > limit:
                    raise web.HTTPRequestEntityTooLarge(
                        max_size=limit, actual_size=source.tell() + len(part)
                    )
                await asyncio.to_thread(source.write, part)
            headers, data = await asyncio.to_thread(
                prepare, vault, session, host, request.method, target, h, source, git
            )
            if git:
                size = source.seek(0, 2)
                source.seek(0)
                await asyncio.to_thread(vault.charge, *session, "upload", size)
                headers["Content-Length"] = str(size)
                if not size:
                    data = None
            elif not data and "Content-Length" not in h:
                data = None
            async with ClientSession(  # noqa: SIM117 - keep the transport context separate
                auto_decompress=False,
                cookie_jar=DummyCookieJar(),
                skip_auto_headers={"Accept", "Accept-Encoding", "User-Agent", "Content-Type"},
                timeout=ClientTimeout(total=7200, connect=10),
            ) as client:
                async with client.request(
                    request.method,
                    URL(f"https://{ip}:{upstream_port}{target}", encoded=True),
                    server_hostname=host,
                    ssl=tls,
                    headers=headers,
                    data=data,
                    allow_redirects=False,
                ) as result:
                    if git and 300 <= result.status < 400:
                        raise PermissionError
                    response = web.StreamResponse(
                        status=result.status, headers=CIMultiDict(filtered(result.headers))
                    )
                    known = result.content_length
                    if git and known is not None:
                        await asyncio.to_thread(vault.charge, *session, "download", known)
                    await response.prepare(request)
                    try:
                        async for part in result.content.iter_chunked(65536):
                            if git and known is None:
                                await asyncio.to_thread(
                                    vault.charge, *session, "download", len(part)
                                )
                            await response.write(part)
                    except Exception:
                        request.transport.close()
                        raise
                    return response

    async def handle(request):
        try:
            return await forward(request)
        except web.HTTPException:
            raise
        except ClientError:
            return web.Response(status=502)
        except (ValueError, PermissionError):
            return web.Response(status=403)
        except Exception:  # noqa: BLE001 - last boundary before network response
            # SDK and HTTP exceptions may contain headers or response bodies.
            return web.Response(status=502)

    app = web.Application(handler_args={"auto_decompress": False})
    app.router.add_route("*", "/{tail:.*}", handle)
    return app


def serve(vault, path="/run/cube-broker/egress.sock"):
    web.run_app(application(vault), path=path, access_log=None, print=None)
