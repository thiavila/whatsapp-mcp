import os
import sqlite3
import sys
import tempfile
import unittest

sys.path.insert(0, os.path.dirname(os.path.dirname(__file__)))

import whatsapp


PHONE = "5511949662222"
PHONE_JID = f"{PHONE}@s.whatsapp.net"
LID = "280092081172570"
LID_JID = f"{LID}@lid"


class ChatIdentityTests(unittest.TestCase):
    def setUp(self):
        self.temp_dir = tempfile.TemporaryDirectory()
        self.messages_db = os.path.join(self.temp_dir.name, "messages.db")
        self.whatsapp_db = os.path.join(self.temp_dir.name, "whatsapp.db")

        messages = sqlite3.connect(self.messages_db)
        messages.executescript("""
            CREATE TABLE chats (
                jid TEXT PRIMARY KEY,
                name TEXT,
                last_message_time TIMESTAMP,
                unread_count INTEGER DEFAULT 0
            );
            CREATE TABLE messages (
                id TEXT,
                chat_jid TEXT,
                sender TEXT,
                content TEXT,
                timestamp TIMESTAMP,
                is_from_me BOOLEAN,
                media_type TEXT,
                PRIMARY KEY (id, chat_jid)
            );
        """)
        messages.executemany(
            "INSERT INTO chats (jid, name, last_message_time, unread_count) VALUES (?, ?, ?, ?)",
            [
                (PHONE_JID, "8 Ball Shop", "2026-07-14T18:59:32-03:00", 0),
                (LID_JID, "8 Ball Shop LTDA", "2026-07-14T19:00:27-03:00", 4),
            ],
        )
        messages.executemany(
            """INSERT INTO messages
               (id, chat_jid, sender, content, timestamp, is_from_me, media_type)
               VALUES (?, ?, ?, ?, ?, ?, ?)""",
            [
                ("sent-1", PHONE_JID, "me", "tem menthol v250?", "2026-07-14T18:59:32-03:00", 1, ""),
                ("reply-1", LID_JID, LID, "Conseguimos sim", "2026-07-14T19:00:18-03:00", 0, ""),
                ("reply-2", LID_JID, LID, "A entrega fica 15, total 175", "2026-07-14T19:00:27-03:00", 0, ""),
            ],
        )
        messages.commit()
        messages.close()

        store = sqlite3.connect(self.whatsapp_db)
        store.execute("CREATE TABLE whatsmeow_lid_map (lid TEXT PRIMARY KEY, pn TEXT UNIQUE)")
        store.execute("INSERT INTO whatsmeow_lid_map (lid, pn) VALUES (?, ?)", (LID, PHONE))
        store.execute("CREATE TABLE whatsmeow_device (jid TEXT PRIMARY KEY)")
        store.execute("INSERT INTO whatsmeow_device (jid) VALUES ('me@s.whatsapp.net')")
        store.execute("""
            CREATE TABLE whatsmeow_contacts (
                our_jid TEXT,
                their_jid TEXT,
                first_name TEXT,
                full_name TEXT,
                push_name TEXT,
                business_name TEXT,
                redacted_phone TEXT
            )
        """)
        store.execute(
            """INSERT INTO whatsmeow_contacts
               (our_jid, their_jid, first_name, full_name, push_name, business_name)
               VALUES (?, ?, ?, ?, ?, ?)""",
            ("me@s.whatsapp.net", LID_JID, "", "", "8 Ball Shop", "8 Ball Shop"),
        )
        store.commit()
        store.close()

        self.old_messages_path = whatsapp.MESSAGES_DB_PATH
        self.old_whatsapp_path = whatsapp.WHATSAPP_DB_PATH
        whatsapp.MESSAGES_DB_PATH = self.messages_db
        whatsapp.WHATSAPP_DB_PATH = self.whatsapp_db

    def tearDown(self):
        whatsapp.MESSAGES_DB_PATH = self.old_messages_path
        whatsapp.WHATSAPP_DB_PATH = self.old_whatsapp_path
        self.temp_dir.cleanup()

    def test_resolves_phone_and_lid_to_same_identity(self):
        from_phone = whatsapp.resolve_chat_identity(PHONE)
        from_lid = whatsapp.resolve_chat_identity(LID_JID)

        self.assertEqual(from_phone, from_lid)
        self.assertEqual(from_phone.canonical_jid, PHONE_JID)
        self.assertEqual(from_phone.aliases, (PHONE_JID, LID_JID))

    def test_list_chats_without_last_message(self):
        with_last = whatsapp.list_chats(limit=10)
        without_last = whatsapp.list_chats(limit=10, include_last_message=False)

        self.assertEqual([c.jid for c in without_last], [c.jid for c in with_last])
        self.assertEqual([c.jid for c in without_last], [LID_JID, PHONE_JID])
        self.assertEqual(with_last[0].last_message, "A entrega fica 15, total 175")
        self.assertTrue(all(c.last_message is None for c in without_last))

    def test_list_messages_by_phone_includes_lid_replies(self):
        output = whatsapp.list_messages(
            chat_jid=PHONE,
            include_context=False,
            limit=10,
        )

        self.assertIn("Conseguimos sim", output)
        self.assertIn("A entrega fica 15, total 175", output)
        self.assertIn("From: 8 Ball Shop", output)

    def test_sender_filter_expands_phone_to_lid_sender(self):
        output = whatsapp.list_messages(
            sender_phone_number=PHONE,
            include_context=False,
            limit=10,
        )

        self.assertIn("Conseguimos sim", output)
        self.assertNotIn("tem menthol", output)

    def test_direct_chat_uses_most_recent_alias(self):
        chat = whatsapp.get_direct_chat_by_contact(PHONE)

        self.assertEqual(chat.jid, LID_JID)
        self.assertEqual(chat.last_message, "A entrega fica 15, total 175")

    def test_last_interaction_searches_all_aliases(self):
        output = whatsapp.get_last_interaction(PHONE_JID)

        self.assertIn("A entrega fica 15, total 175", output)

    def test_context_crosses_phone_and_lid_aliases(self):
        context = whatsapp.get_message_context("sent-1", after=5, chat_jid=PHONE_JID)

        self.assertEqual([message.id for message in context.after], ["reply-1", "reply-2"])

    def test_contact_search_returns_one_canonical_contact(self):
        contacts = whatsapp.search_contacts(PHONE)

        self.assertEqual(len(contacts), 1)
        self.assertEqual(contacts[0].phone_number, PHONE)
        self.assertEqual(contacts[0].jid, PHONE_JID)


OWN_LID = "185602716745983"
FRIEND_PHONE = "5511900000001"
FRIEND_PHONE_JID = f"{FRIEND_PHONE}@s.whatsapp.net"
FRIEND_LID = "139376151527560"
FRIEND_LID_JID = f"{FRIEND_LID}@lid"
STRANGER_LID_JID = "13520624177227@lid"
STRANGER_PHONE = "5511900000002"
NO_CHAT_PHONE_JID = "5511900000003@s.whatsapp.net"


class LidContactNameTests(unittest.TestCase):
    """Direct chats stored under a bare identifier still show and match names."""

    tearDown = ChatIdentityTests.tearDown

    def setUp(self):
        ChatIdentityTests.setUp(self)
        messages = sqlite3.connect(self.messages_db)
        messages.executemany(
            "INSERT INTO chats (jid, name, last_message_time, unread_count) VALUES (?, ?, ?, ?)",
            [
                # Named after our own LID: the first message was outgoing.
                (FRIEND_LID_JID, OWN_LID, "2026-11-28T10:00:00-03:00", 2),
                (STRANGER_LID_JID, "13520624177227", "2026-11-27T10:00:00-03:00", 0),
                ("120363000000000000@g.us", "Grupo Michel", "2026-11-29T10:00:00-03:00", 0),
            ],
        )
        messages.execute(
            """INSERT INTO messages (id, chat_jid, sender, content, timestamp, is_from_me, media_type)
               VALUES (?, ?, ?, ?, ?, ?, ?)""",
            ("pc-1", FRIEND_LID_JID, FRIEND_LID, "o computador chegou", "2026-11-28T10:00:00-03:00", 0, ""),
        )
        messages.commit()
        messages.close()

        store = sqlite3.connect(self.whatsapp_db)
        store.executemany(
            "INSERT INTO whatsmeow_lid_map (lid, pn) VALUES (?, ?)",
            [(FRIEND_LID, FRIEND_PHONE), ("13520624177227", STRANGER_PHONE)],
        )
        store.executemany(
            """INSERT INTO whatsmeow_contacts
               (our_jid, their_jid, first_name, full_name, push_name, business_name)
               VALUES (?, ?, ?, ?, ?, ?)""",
            [
                # Address-book name lives under the phone JID, push name under the LID.
                ("me@s.whatsapp.net", FRIEND_PHONE_JID, "", "Michel Sobrenome", "Mich", ""),
                ("me@s.whatsapp.net", FRIEND_LID_JID, "", "", "Mich", ""),
                ("me@s.whatsapp.net", NO_CHAT_PHONE_JID, "", "Michele Sem Conversa", "", ""),
            ],
        )
        store.commit()
        store.close()

    def test_search_contacts_by_name_finds_lid_chat(self):
        contacts = whatsapp.search_contacts("Michel")

        self.assertEqual(
            [(c.name, c.jid, c.phone_number) for c in contacts],
            [
                ("Michel Sobrenome", FRIEND_PHONE_JID, FRIEND_PHONE),
                ("Michele Sem Conversa", NO_CHAT_PHONE_JID, "5511900000003"),
            ],
        )

    def test_list_chats_shows_contact_name_for_lid_chat(self):
        names = {chat.jid: chat.name for chat in whatsapp.list_chats(limit=50)}

        self.assertEqual(names[FRIEND_LID_JID], "Michel Sobrenome")
        self.assertEqual(names[STRANGER_LID_JID], f"+{STRANGER_PHONE}")
        self.assertEqual(names[LID_JID], "8 Ball Shop LTDA")
        self.assertEqual(names["120363000000000000@g.us"], "Grupo Michel")

    def test_list_chats_query_matches_contact_name(self):
        jids = [chat.jid for chat in whatsapp.list_chats(query="michel sobre")]

        self.assertEqual(jids, [FRIEND_LID_JID])

    def test_other_chat_readers_resolve_the_name(self):
        self.assertEqual(whatsapp.get_chat(FRIEND_PHONE).name, "Michel Sobrenome")
        self.assertEqual(whatsapp.get_direct_chat_by_contact(FRIEND_PHONE).name, "Michel Sobrenome")
        self.assertEqual(whatsapp.get_contact_chats(FRIEND_LID_JID)[0].name, "Michel Sobrenome")
        unread = {row["jid"]: row["name"] for row in whatsapp.get_unread_messages(limit=50)}
        self.assertEqual(unread[FRIEND_LID_JID], "Michel Sobrenome")
        self.assertIn("Michel Sobrenome", whatsapp.get_last_interaction(FRIEND_PHONE))

    def test_names_saved_by_another_account_are_never_used(self):
        store = sqlite3.connect(self.whatsapp_db)
        store.execute(
            """INSERT INTO whatsmeow_contacts
               (our_jid, their_jid, first_name, full_name, push_name, business_name)
               VALUES (?, ?, ?, ?, ?, ?)""",
            ("other@s.whatsapp.net", f"{STRANGER_PHONE}@s.whatsapp.net", "", "Alice De Outra Conta", "", ""),
        )
        store.commit()

        self.assertEqual(whatsapp.search_contacts("Alice"), [])
        self.assertEqual(whatsapp.list_chats(query="Alice"), [])
        names = {chat.jid: chat.name for chat in whatsapp.list_chats(limit=50)}
        self.assertEqual(names[STRANGER_LID_JID], f"+{STRANGER_PHONE}")

        # Two accounts in the store: ambiguous, so no contact name is used at all.
        store.execute("INSERT INTO whatsmeow_device (jid) VALUES ('other@s.whatsapp.net')")
        store.commit()
        store.close()
        self.assertEqual(whatsapp.search_contacts("Michel"), [])
        names = {chat.jid: chat.name for chat in whatsapp.list_chats(limit=50)}
        self.assertEqual(names[FRIEND_LID_JID], f"+{FRIEND_PHONE}")

    def test_many_matches_do_not_hide_the_contact_with_a_chat(self):
        store = sqlite3.connect(self.whatsapp_db)
        rows = []
        for n in range(150):
            phone = f"55119100{n:05d}"
            rows.append(("me@s.whatsapp.net", f"{phone}@s.whatsapp.net", "", f"Aaa Michel {n}", "", ""))
            rows.append(("me@s.whatsapp.net", f"9{n:014d}@lid", "", "", f"Michel {n}", ""))
        store.executemany(
            """INSERT INTO whatsmeow_contacts
               (our_jid, their_jid, first_name, full_name, push_name, business_name)
               VALUES (?, ?, ?, ?, ?, ?)""",
            rows,
        )
        store.executemany(
            "INSERT INTO whatsmeow_lid_map (lid, pn) VALUES (?, ?)",
            [(f"9{n:014d}", f"55119100{n:05d}") for n in range(150)],
        )
        store.commit()
        store.close()

        contacts = whatsapp.search_contacts("Michel")
        self.assertEqual(len(contacts), 50)
        self.assertEqual(len({c.jid for c in contacts}), 50)
        self.assertEqual(contacts[0].jid, FRIEND_PHONE_JID)
        self.assertEqual([c.jid for c in whatsapp.list_chats(query="Michel")],
                         ["120363000000000000@g.us", FRIEND_LID_JID])

    def test_ranking_uses_latest_message_across_both_identities(self):
        messages = sqlite3.connect(self.messages_db)
        rows = [
            # Old named phone chat; the recent messages are in the LID chat of setUp.
            (FRIEND_PHONE_JID, "Michel Antigo", "2026-01-01T10:00:00-03:00", 0),
        ]
        for n in range(30):
            # 30 people, each with a named phone chat and a named LID chat: 60 rows.
            rows.append((f"55119200{n:05d}@s.whatsapp.net", f"Michel Par {n}", "2026-06-01T10:00:00-03:00", 0))
            rows.append((f"8{n:014d}@lid", f"Michel Par {n}", "2026-06-02T10:00:00-03:00", 0))
        messages.executemany(
            "INSERT INTO chats (jid, name, last_message_time, unread_count) VALUES (?, ?, ?, ?)", rows)
        messages.commit()
        messages.close()
        store = sqlite3.connect(self.whatsapp_db)
        store.executemany(
            "INSERT INTO whatsmeow_lid_map (lid, pn) VALUES (?, ?)",
            [(f"8{n:014d}", f"55119200{n:05d}") for n in range(30)],
        )
        store.commit()
        store.close()

        contacts = whatsapp.search_contacts("Michel")

        # 30 pairs + friend + the chat-less contact, one entry per person.
        self.assertEqual(len(contacts), 32)
        self.assertEqual(len({c.jid for c in contacts}), 32)
        self.assertEqual(contacts[0].jid, FRIEND_PHONE_JID)
        self.assertEqual(contacts[0].name, "Michel Sobrenome")
        self.assertEqual(contacts[-1].jid, NO_CHAT_PHONE_JID)

    def test_ranking_compares_instants_not_timestamp_text(self):
        messages = sqlite3.connect(self.messages_db)
        messages.executemany(
            "INSERT INTO chats (jid, name, last_message_time, unread_count) VALUES (?, ?, ?, ?)",
            [
                # 10:00-03:00 is 13:00 UTC: later than 12:30+00:00 although it sorts first as text.
                ("5511930000001@s.whatsapp.net", "Fuso Ana", "2026-12-01 10:00:00-03:00", 0),
                ("5511930000002@s.whatsapp.net", "Fuso Bia", "2026-12-01 12:30:00+00:00", 0),
                ("5511930000003@s.whatsapp.net", "Fuso Sem Data", None, 0),
            ],
        )
        messages.commit()
        messages.close()

        self.assertEqual(
            [c.name for c in whatsapp.search_contacts("Fuso")],
            ["Fuso Ana", "Fuso Bia", "Fuso Sem Data"],
        )

    def test_placeholder_detection(self):
        self.assertTrue(whatsapp._is_placeholder_name(OWN_LID, FRIEND_LID_JID))
        self.assertTrue(whatsapp._is_placeholder_name("", FRIEND_LID_JID))
        self.assertTrue(whatsapp._is_placeholder_name("+5511900000001"))
        self.assertFalse(whatsapp._is_placeholder_name("8 Ball Shop", LID_JID))


if __name__ == "__main__":
    unittest.main()
