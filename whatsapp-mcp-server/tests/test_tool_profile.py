from pathlib import Path
import sqlite3
import sys
import tempfile
import unittest

from mcp import ClientSession, StdioServerParameters
from mcp.client.stdio import stdio_client


SERVER = Path(__file__).resolve().parents[1]


class ToolProfileTests(unittest.IsolatedAsyncioTestCase):
    async def test_read_only_profile_restricts_both_listing_and_dispatch(self):
        with tempfile.TemporaryDirectory() as store:
            database = Path(store) / "messages.db"
            with sqlite3.connect(database) as db:
                db.executescript("""
                    CREATE TABLE chats (jid TEXT, name TEXT, last_message_time TEXT);
                    INSERT INTO chats VALUES ('5500000000000@s.whatsapp.net',
                                              'Synthetic chat', '2026-12-07T12:00:00');
                """)
            server = StdioServerParameters(
                command=sys.executable,
                args=[str(SERVER / "main.py")],
                cwd=SERVER,
                env={
                    "MCP_TRANSPORT": "stdio",
                    "WHATSAPP_MCP_TOOL_PROFILE": "read-only",
                    "WHATSAPP_STORE_DIR": store,
                    "WHATSAPP_MESSAGES_DB_PATH": str(database),
                    "WHATSAPP_BRIDGE_PORT": "1",
                },
            )
            async with stdio_client(server) as (read, write):
                async with ClientSession(read, write) as session:
                    await session.initialize()
                    listing = await session.list_tools()
                    self.assertEqual(
                        {tool.name for tool in listing.tools},
                        {"list_chats", "get_chat", "list_messages", "get_message_context"},
                    )
                    result = await session.call_tool("list_chats", {"include_last_message": False})
                    self.assertFalse(result.isError)
                    self.assertIn("Synthetic chat", result.content[0].text)
                    denied = await session.call_tool(
                        "send_message", {"recipient": "5500000000000", "message": "synthetic"}
                    )
                    self.assertTrue(denied.isError)
                    self.assertIn("Unknown tool", denied.content[0].text)

    async def test_default_profile_keeps_write_tools(self):
        server = StdioServerParameters(
            command=sys.executable,
            args=[str(SERVER / "main.py")],
            cwd=SERVER,
            env={"MCP_TRANSPORT": "stdio"},
        )
        async with stdio_client(server) as (read, write):
            async with ClientSession(read, write) as session:
                await session.initialize()
                self.assertIn("send_message", {tool.name for tool in (await session.list_tools()).tools})
