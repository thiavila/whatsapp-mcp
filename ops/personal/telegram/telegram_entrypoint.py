"""Restricted Unix-socket entrypoint for the pinned upstream Telegram MCP."""

import asyncio
import os

import uvicorn

# Upstream reads credentials when its runtime module is imported.
from telegram_mcp import runner, runtime, tools  # noqa: F401

ALLOWED_TOOLS = {"list_chats", "get_chat", "get_messages"}


def prepare_catalog():
    if not runtime.is_chat_allowlist_enabled():
        raise ValueError("Set TELEGRAM_ALLOWED_CHAT_IDS before starting Telegram MCP")
    for tool in asyncio.run(runtime.mcp.list_tools()):
        if tool.name not in ALLOWED_TOOLS:
            runtime.mcp.remove_tool(tool.name)

    registered = asyncio.run(runtime.mcp.list_tools())
    if {tool.name for tool in registered} != ALLOWED_TOOLS or any(
        tool.annotations is None or tool.annotations.readOnlyHint is not True for tool in registered
    ):
        raise ValueError("Unexpected Telegram tool catalog")


async def serve(_transport):
    config = uvicorn.Config(
        runtime.mcp.streamable_http_app(),
        uds=os.environ["PERSONAL_MCP_SOCKET"],
        access_log=False,
    )
    await uvicorn.Server(config).serve()


if __name__ == "__main__":
    prepare_catalog()
    runner._serve = serve
    runner.main()
