"""HTTP entrypoint for a single private MCP Unix socket."""

from contextlib import asynccontextmanager
import os
from pathlib import Path
import re
from secrets import compare_digest

import httpx
from starlette.applications import Starlette
from starlette.background import BackgroundTask
from starlette.requests import Request
from starlette.responses import PlainTextResponse, StreamingResponse
from starlette.routing import Route

MAX_REQUEST_BYTES = 64 * 1024
FORWARDED_HEADERS = ("accept", "content-type", "mcp-protocol-version")


@asynccontextmanager
async def lifespan(app):
    token = Path(os.environ["PERSONAL_MCP_ORIGIN_TOKEN_FILE"]).read_text().strip()
    if not re.fullmatch(r"[0-9a-f]{64}", token):
        raise ValueError("Invalid personal MCP origin credential")
    socket = Path(os.environ["PERSONAL_MCP_SOCKET"])
    if not socket.is_absolute():
        raise ValueError("The personal MCP socket path must be absolute")
    async with httpx.AsyncClient(
        base_url="http://127.0.0.1:8782",
        transport=httpx.AsyncHTTPTransport(uds=str(socket)),
        follow_redirects=False,
    ) as upstream:
        app.state.expected_authorization = b"Bearer " + token.encode("ascii")
        app.state.upstream = upstream
        yield


async def mcp(request: Request):
    authorization = request.headers.getlist("authorization")
    if len(authorization) != 1 or not compare_digest(
        authorization[0].encode("latin-1"), request.app.state.expected_authorization
    ):
        return PlainTextResponse("Unauthorized", status_code=401)

    body = bytearray()
    async for part in request.stream():
        if len(body) + len(part) > MAX_REQUEST_BYTES:
            return PlainTextResponse("Request too large", status_code=413)
        body.extend(part)

    headers = {name: request.headers[name] for name in FORWARDED_HEADERS if name in request.headers}
    upstream = request.app.state.upstream
    try:
        upstream_request = upstream.build_request("POST", "/mcp", headers=headers, content=bytes(body))
        response = await upstream.send(upstream_request, stream=True)
    except httpx.HTTPError:
        return PlainTextResponse("MCP endpoint unavailable", status_code=502)

    if response.is_redirect:
        await response.aclose()
        return PlainTextResponse("Unexpected MCP endpoint redirect", status_code=502)

    result_headers = {"Cache-Control": "no-store"}
    if "content-type" in response.headers:
        result_headers["Content-Type"] = response.headers["content-type"]
    return StreamingResponse(
        response.aiter_bytes(), status_code=response.status_code, headers=result_headers,
        background=BackgroundTask(response.aclose),
    )


app = Starlette(routes=[Route("/mcp", mcp, methods=["POST"])], lifespan=lifespan)
