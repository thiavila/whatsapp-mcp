"""Restricted Unix-socket entrypoint for the pinned upstream Telegram MCP."""

import asyncio
import os
import re

import uvicorn

# Upstream reads credentials when its runtime module is imported.
from telegram_mcp import runner, runtime
from telegram_mcp.tools import chats, messages
from telethon import utils

ALLOWED_TOOLS = {"list_chats", "get_chat", "get_messages"}


def configure_chat_allowlist():
    configured = os.environ.get("TELEGRAM_ALLOWED_CHAT_IDS", "")
    tokens = [value.strip() for value in configured.split(",")]
    if any(re.fullmatch(r"-?[1-9][0-9]{0,17}", token) is None for token in tokens):
        raise ValueError("Set TELEGRAM_ALLOWED_CHAT_IDS to exact Telegram peer IDs")
    allowed = frozenset(map(int, tokens))

    def is_chat_allowed(identifier, entity=None):
        if entity is not None:
            try:
                return utils.get_peer_id(entity) in allowed
            except (TypeError, ValueError, AttributeError):
                return False
        if type(identifier) is int:
            return identifier in allowed
        if isinstance(identifier, str) and re.fullmatch(r"-?[1-9][0-9]{0,17}", identifier):
            return int(identifier) in allowed
        return False

    # The decorator looks up runtime dynamically. The tools imported the
    # original predicate by name, so replace those references as well.
    runtime.get_effective_allowed_chat_ids = lambda: allowed
    runtime.is_chat_allowed = is_chat_allowed
    chats.is_chat_allowed = is_chat_allowed
    messages.is_chat_allowed = is_chat_allowed


def prepare_catalog():
    configure_chat_allowlist()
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
