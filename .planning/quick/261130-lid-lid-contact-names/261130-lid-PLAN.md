---
quick_id: 261130-lid
status: complete
---
# Resolve contact names for direct chats delivered under a LID

Symptom (2026-11-30, personal Mac bridge): `search_contacts` returns nothing for any name and `list_chats` shows direct chats as numbers; many different `@lid` chats share the name `185602716745983`, which is the account's own LID.

Root cause (not the whatsmeow version):
- `GetChatName` (whatsapp-bridge/main.go) named a direct chat from `Contacts.GetContact(chatJID).FullName` and otherwise from the message sender's user id, then kept that name forever. Address-book names are stored under the phone-number JID (2,258 rows with `full_name` under `@s.whatsapp.net`, none under `@lid`), while chats now arrive under the LID. So a LID chat got the peer's LID as name, or our own LID when the first message was outgoing.
- The MCP server read only `chats.name` in messages.db; `search_contacts` never looked at `whatsmeow_contacts`.
- The data is there: 6,753 contacts and 13,971 `whatsmeow_lid_map` pairs. In November 2026, 165 of 165 direct chats had a numeric name.

1. Bridge: resolve a direct chat's name across its PN and LID identities (`client.Store.LIDs`), address-book name first, never from the sender; a stored numeric placeholder is no longer sticky, so chats heal on their next message.
2. MCP server: resolve placeholder names at read time in every chat and message reader; `search_contacts` also searches `whatsmeow_contacts` and returns the canonical phone JID; `list_chats(query)` matches chats by contact name.
3. Tests for both sides; acceptance on a read-only copy of the real stores. No production restart, merge, deploy or message.

Acceptance: `search_contacts("Michel")` returns the Michel the user talks to; `list_chats` shows names for direct chats.
