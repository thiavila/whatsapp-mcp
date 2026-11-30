---
quick_id: 261130-lid
status: pending-rollout
---
# LID contact names summary

- Bridge (`whatsapp-bridge/chatname.go`, `GetChatName`): a one-to-one chat is named from the contact resolved across its phone-number JID and LID (`client.Store.LIDs`), address-book name first, then business, push and first name. The message sender is never used, and a stored numeric placeholder no longer sticks, so affected chats heal on their next message. Groups, newsletters and broadcasts are unchanged.
- MCP server (`whatsapp-mcp-server/whatsapp.py`): `chat_display_name` resolves placeholder names at read time in `list_chats`, `get_chat`, `get_direct_chat_by_contact`, `get_contact_chats`, `get_unread_messages`, `list_messages`, `get_message_context` and `get_last_interaction`; a chat with no known name shows `+<phone>` instead of the LID. `search_contacts` also searches `whatsmeow_contacts`, returns one entry per person under the canonical phone JID, and ranks by the latest message across both identities before cutting to 50. `list_chats(query)` matches chats by contact name through a temp table.
- Contact names are read only for the store's single account (`whatsmeow_device`); with zero or several accounts no contact name is used.
- No data migration: existing rows in `chats.name` are left as they are and resolved on read.

Verification:
- `go vet ./...` and `go test ./...` in whatsapp-bridge: pass.
- `uv run --frozen python -m unittest discover -s tests` in whatsapp-mcp-server: 45 tests pass (9 new).
- Acceptance on a read-only `.backup` copy of the personal Mac stores (2026-11-30): `search_contacts("Michel")` returns 12 people in about 40 ms, the one with a recent chat first; `list_chats(limit=200)` shows 126 of 132 direct chats with a name and the other 6 with their phone number, none with a bare LID (before: every direct chat of November was numeric).
- `python3 scripts/ci/check.py` on macOS stops in `tests/maintenance` with `renameat2 is required for Hermes publication`: Linux-only tests, untouched by this change. The official CI must confirm.

Cross-family review (OpenAI Codex, model reported as GPT-6, exact build not exposed; read-only, four rounds on the working tree):
- Round 1 NO-GO: contact queries not scoped to the account (`our_jid`); a 100-row cut before ranking. Both fixed with regression tests.
- Round 2 NO-GO: `search_contacts` ranked on one alias and limited chat rows before per-person deduplication. Function rewritten.
- Round 3 NO-GO: ranking compared timestamp text across UTC offsets. Now ranks on `julianday()`.
- Round 4 GO, no remaining findings. Codex did not rerun the suites (read-only sandbox); the author ran them.

Not done (needs Thiago): push, PR, merge, restart of `com.thiago.whatsapp-mcp` and `com.thiago.whatsapp-bridge` on the Mac, bridge rebuild, VM rollout (`wa-bridges-update`). The whatsmeow pin (2026-10-17) is 44 days behind upstream; unrelated to this defect and left for a separate update.

CI follow-up (2026-11-30, PR #27):
- The full GitHub CI failed on `test_official_assembler_builds_root_payload_and_internalizes_venv_links`: it runs the assembler from `INCIDENT_CANDIDATE_ROOT` (`/home/thiago/worktrees/hermes-stable-20261106`), a checkout that exists only on the Hermes VM. PRs #24 to #26 carried the `local-ci` attestation, so the `checks` job was skipped and the failure never showed on GitHub.
- The test is now skipped when that checkout is absent and still runs on the VM. No maintenance code changed.
- Still open: on macOS `scripts/ci/local-ci.sh` cannot attest, because other Hermes maintenance tests need `renameat2` (Linux only).
