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
                    CREATE TABLE messages (id TEXT, chat_jid TEXT, sender TEXT, content TEXT,
                                           timestamp TEXT, is_from_me INTEGER, media_type TEXT);
                    INSERT INTO chats VALUES ('5500000000000@s.whatsapp.net',
                                              'Synthetic chat', '2026-12-07T12:00:00');
                    INSERT INTO chats VALUES ('5500000000001@s.whatsapp.net',
                                              'Excluded chat', '2026-12-07T12:00:00');
                    INSERT INTO messages VALUES
                        ('shared-id', '5500000000000@s.whatsapp.net', '', 'synthetic allowed',
                         '2026-12-07T12:00:00', 0, ''),
                        ('shared-id', '5500000000001@s.whatsapp.net', '', 'synthetic excluded',
                         '2026-12-07T12:00:00', 0, '');
                """)
            server = StdioServerParameters(
                command=sys.executable,
                args=[str(SERVER / "main.py")],
                cwd=SERVER,
                env={
                    "MCP_TRANSPORT": "stdio",
                    "WHATSAPP_MCP_TOOL_PROFILE": "read-only",
                    "WHATSAPP_STORE_DIR": store,
                    "WHATSAPP_ALLOWED_CHAT_JIDS": "5500000000000@s.whatsapp.net",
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
                    self.assertNotIn("Excluded chat", str(result.content))
                    hidden_chat = await session.call_tool("get_chat", {
                        "chat_jid": "5500000000001@s.whatsapp.net",
                        "include_last_message": False,
                    })
                    self.assertNotIn("Excluded chat", str(hidden_chat.content))
                    pages = await session.call_tool("list_messages", {"include_context": False})
                    self.assertFalse(pages.isError)
                    self.assertIn("synthetic allowed", str(pages.content))
                    self.assertNotIn("synthetic excluded", str(pages.content))
                    context = await session.call_tool("get_message_context", {"message_id": "shared-id"})
                    self.assertFalse(context.isError)
                    self.assertIn("synthetic allowed", str(context.content))
                    self.assertNotIn("synthetic excluded", str(context.content))
                    denied = await session.call_tool(
                        "send_message", {"recipient": "5500000000000", "message": "synthetic"}
                    )
                    self.assertTrue(denied.isError)
                    self.assertIn("Unknown tool", denied.content[0].text)

            server.env = {**server.env, "WHATSAPP_ALLOWED_CHAT_JIDS": ""}
            async with stdio_client(server) as (read, write):
                async with ClientSession(read, write) as session:
                    await session.initialize()
                    result = await session.call_tool("list_chats", {"include_last_message": False})
                    self.assertFalse(result.isError)
                    self.assertNotIn("Synthetic chat", str(result.content))
                    self.assertNotIn("Excluded chat", str(result.content))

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
