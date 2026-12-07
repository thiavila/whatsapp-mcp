from datetime import datetime, timedelta, timezone
from pathlib import Path
from contextlib import closing
import tempfile
import unittest
import uuid

from store import MAX_DB_BYTES, connect, expire, query, record, setup


class AuditStoreTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.database = Path(self.temp.name) / "test.db"
        setup(self.database)
        self.now = datetime(2026, 12, 7, tzinfo=timezone.utc)
        self.client_a = "a" * 64
        self.client_b = "b" * 64

    def event(self, client=None, outcome="denied"):
        return dict(
            service="whatsapp", operation="tools/call", tool="list_messages", client=client,
            grant=str(uuid.uuid4()) if client else None, outcome=outcome,
            reason="ok" if outcome == "allowed" else "policy",
            correlation=str(uuid.uuid4()),
        )

    def search(self, **filters):
        return query(self.now-timedelta(days=100), self.now+timedelta(days=1), path=self.database, **filters)

    def test_filters_correlate_allow_and_deny_to_the_correct_client(self):
        approved = self.event(self.client_a, "allowed")
        denied = self.event(self.client_b)
        for event in (approved, denied, self.event()):
            record(event, self.database, now=self.now)
        record(approved, self.database, now=self.now)
        self.assertEqual([row["correlation"] for row in self.search(client=self.client_a)], [approved["correlation"]])
        self.assertEqual([row["correlation"] for row in self.search(client=self.client_b, outcome="denied")], [denied["correlation"]])
        self.assertEqual(len(self.search(outcome="denied")), 2)

    def test_unknown_fields_and_values_are_rejected(self):
        event = self.event(self.client_a)
        for override in ({"tool": "arbitrary input"}, {"client": "address@example.test"},
                         {"operation": "known argument"}, {"token": "fake-token"}, {"arguments": {"q": "content"}},
                         {"grant": str(uuid.uuid4()), "client": None}):
            with self.subTest(fields=list(override)), self.assertRaises(ValueError):
                record(event | override, self.database, now=self.now)
        self.assertEqual(self.search(), [])

    def test_duplicate_id_cannot_rewrite_history(self):
        event = self.event(self.client_a)
        record(event, self.database, now=self.now)
        with self.assertRaises(ValueError):
            record(event | {"client": self.client_b}, self.database, now=self.now)
        self.assertEqual(self.search()[0]["client"], self.client_a)

    def test_writer_caps_database_pages(self):
        with closing(connect(self.database)) as connection:
            pages = connection.execute("PRAGMA max_page_count").fetchone()[0]
            size = connection.execute("PRAGMA page_size").fetchone()[0]
        self.assertEqual(pages * size, MAX_DB_BYTES)

    def test_expiration_removes_only_events_older_than_90_days(self):
        old = self.event(self.client_a)
        recent = self.event(self.client_b)
        record(old, self.database, now=self.now - timedelta(days=91))
        record(recent, self.database, now=self.now - timedelta(days=90))
        self.assertEqual(expire(self.database, now=self.now), 1)
        self.assertEqual([row["correlation"] for row in self.search()], [recent["correlation"]])
