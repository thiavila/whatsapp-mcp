import os
import unittest
from unittest.mock import patch

from telethon.tl.types import PeerChannel, PeerChat, PeerUser

os.environ.update({
    "TELEGRAM_API_ID": "12345",
    "TELEGRAM_API_HASH": "0" * 32,
    "TELEGRAM_SESSION_NAME": ":memory:",
})

from telegram_entrypoint import configure_chat_allowlist, prepare_catalog
from telegram_mcp import runtime
from telegram_mcp.tools import chats, messages


class TelegramChatPolicyTests(unittest.TestCase):
    @patch.dict(os.environ, {"TELEGRAM_ALLOWED_CHAT_IDS": "42"})
    def test_user_id_does_not_allow_other_peer_types(self):
        prepare_catalog()
        self.assertTrue(runtime.is_chat_allowed("42"))
        self.assertTrue(chats.is_chat_allowed(None, PeerUser(42)))
        self.assertTrue(messages.is_chat_allowed("42", PeerUser(42)))
        for peer in (PeerChannel(42), PeerChat(42)):
            self.assertFalse(chats.is_chat_allowed("42", peer))
            self.assertFalse(messages.is_chat_allowed(42, peer))

    @patch.dict(os.environ, {"TELEGRAM_ALLOWED_CHAT_IDS": "-1000000000042"})
    def test_only_the_marked_channel_id_is_allowed(self):
        configure_chat_allowlist()
        self.assertTrue(runtime.is_chat_allowed("-1000000000042"))
        self.assertTrue(chats.is_chat_allowed(None, PeerChannel(42)))
        self.assertFalse(chats.is_chat_allowed(None, PeerUser(42)))
        self.assertFalse(chats.is_chat_allowed(None, PeerChat(42)))
        self.assertFalse(runtime.is_chat_allowed(42))

    def test_invalid_policy_fails_closed_at_startup(self):
        for value in ("", "@me", "42,", "0"):
            with self.subTest(value=value), patch.dict(os.environ, {"TELEGRAM_ALLOWED_CHAT_IDS": value}):
                with self.assertRaises(ValueError):
                    configure_chat_allowlist()


if __name__ == "__main__":
    unittest.main()
