"""Private audit ingestion endpoint with per-service authentication."""

from contextlib import asynccontextmanager
import json
import os
from pathlib import Path
import re
import secrets

from starlette.applications import Starlette
from starlette.concurrency import run_in_threadpool
from starlette.responses import Response
from starlette.routing import Route

from store import SERVICES, record, setup

MAX_EVENT_BYTES = 2048


@asynccontextmanager
async def startup(app):
    credentials = Path(os.environ["CREDENTIALS_DIRECTORY"])
    tokens = {service: (credentials / service).read_text().strip() for service in SERVICES}
    if any(re.fullmatch(r"[a-f0-9]{64}", token) is None for token in tokens.values()):
        raise ValueError("Invalid audit origin credential")
    if len(set(tokens.values())) != len(SERVICES):
        raise ValueError("Audit origins require independent credentials")
    app.state.tokens = {service: b"Bearer " + token.encode("ascii") for service, token in tokens.items()}
    await run_in_threadpool(setup)
    yield


def authenticated(request):
    service = request.path_params["service"]
    expected = request.app.state.tokens.get(service)
    supplied = request.headers.getlist("Authorization")
    return (expected is not None and len(supplied) == 1 and
            secrets.compare_digest(expected, supplied[0].encode("latin-1")))


async def health(request):
    return Response(status_code=204 if authenticated(request) else 401)


async def ingest(request):
    service = request.path_params["service"]
    if not authenticated(request):
        return Response(status_code=401)
    body = bytearray()
    async for chunk in request.stream():
        if len(body) + len(chunk) > MAX_EVENT_BYTES:
            return Response(status_code=413)
        body.extend(chunk)
    try:
        event = json.loads(body)
        if not isinstance(event, dict) or event.get("service") != service:
            return Response(status_code=400)
        await run_in_threadpool(record, event)
    except (ValueError, UnicodeError, RecursionError):
        return Response(status_code=400)
    return Response(status_code=204)


app = Starlette(routes=[
    Route("/audit/{service}", ingest, methods=["POST"]),
    Route("/audit/{service}/health", health, methods=["GET"]),
], lifespan=startup)
