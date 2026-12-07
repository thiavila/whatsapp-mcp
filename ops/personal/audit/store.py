"""Store private MCP activity metadata on the server without message data."""

import argparse
from contextlib import closing
from datetime import datetime, timedelta, timezone
import json
from pathlib import Path
import re
import sqlite3
import uuid


DATABASE = Path("/var/lib/personal-mcp-audit/events.db")
RETENTION = timedelta(days=90)
MAX_DB_BYTES = 256 * 1024 * 1024
SERVICES = frozenset({"whatsapp", "telegram"})
OPERATIONS = frozenset({"authorize", "refresh", "initialize", "tools/list", "tools/call", "other"})
TOOLS = frozenset({
    "get_chat", "get_message_context", "list_chats", "list_messages", "get_messages", "other",
})
OUTCOMES = frozenset({"allowed", "denied", "failed"})
REASONS = frozenset({"ok", "identity", "unauthorized", "revoked", "policy", "malformed", "origin"})
FIELDS = frozenset({"service", "operation", "tool", "client", "grant", "outcome", "reason", "correlation"})


def is_uuid(value):
    if not isinstance(value, str):
        return False
    try:
        parsed = uuid.UUID(value)
        return parsed.version == 4 and str(parsed) == value
    except ValueError:
        return False


def valid_event(event):
    if not isinstance(event, dict) or event.keys() != FIELDS:
        return False
    allowed = (
        ("service", SERVICES), ("operation", OPERATIONS), ("tool", TOOLS),
        ("outcome", OUTCOMES), ("reason", REASONS),
    )
    for field, values in allowed:
        value = event[field]
        if field == "tool" and value is None and event["operation"] != "tools/call":
            continue
        if not isinstance(value, str) or value not in values:
            return False
    client = event["client"]
    if client is not None and (not isinstance(client, str) or re.fullmatch(r"[a-f0-9]{64}", client) is None):
        return False
    grant = event["grant"]
    if grant is not None and (client is None or not is_uuid(grant)):
        return False
    return is_uuid(event["correlation"])


def connect(path=DATABASE, *, read_only=False):
    location = path.absolute().as_uri() + ("?mode=ro" if read_only else "?mode=rwc")
    connection = sqlite3.connect(location, uri=True, timeout=5)
    connection.row_factory = sqlite3.Row
    if not read_only:
        connection.execute("PRAGMA secure_delete=ON")
        page_size = connection.execute("PRAGMA page_size").fetchone()[0]
        connection.execute(f"PRAGMA max_page_count={MAX_DB_BYTES // page_size}")
        connection.execute("PRAGMA journal_size_limit=8388608")
    return connection


def setup(path=DATABASE):
    with closing(connect(path)) as connection, connection:
        connection.executescript("""
            PRAGMA journal_mode=WAL;
            CREATE TABLE IF NOT EXISTS audit (
                recorded_at INTEGER NOT NULL,
                service TEXT NOT NULL,
                operation TEXT NOT NULL,
                tool TEXT,
                client TEXT,
                grant TEXT,
                outcome TEXT NOT NULL,
                reason TEXT NOT NULL,
                correlation TEXT NOT NULL,
                PRIMARY KEY (service, correlation)
            ) STRICT;
            CREATE INDEX IF NOT EXISTS audit_time ON audit(recorded_at);
            CREATE INDEX IF NOT EXISTS audit_client_time ON audit(client, recorded_at);
            CREATE INDEX IF NOT EXISTS audit_outcome_time ON audit(outcome, recorded_at);
        """)


def record(event, path=DATABASE, *, now=None):
    if not valid_event(event):
        raise ValueError("Invalid audit fields")
    row = dict(event, recorded_at=int((now or datetime.now(timezone.utc)).timestamp()))
    with closing(connect(path)) as connection, connection:
        connection.execute("""
            INSERT OR IGNORE INTO audit (
                recorded_at, service, operation, tool, client, grant, outcome, reason, correlation
            ) VALUES (
                :recorded_at, :service, :operation, :tool, :client, :grant, :outcome, :reason, :correlation
            )
        """, row)
        existing = connection.execute("""
            SELECT service, operation, tool, client, grant, outcome, reason, correlation
            FROM audit WHERE service = ? AND correlation = ?
        """, (event["service"], event["correlation"])).fetchone()
        if dict(existing) != event:
            raise ValueError("Correlation already used for a different event")


def expire(path=DATABASE, *, now=None):
    cutoff = int(((now or datetime.now(timezone.utc)) - RETENTION).timestamp())
    with closing(connect(path)) as connection:
        with connection:
            removed = connection.execute("DELETE FROM audit WHERE recorded_at < ?", (cutoff,)).rowcount
        connection.execute("PRAGMA wal_checkpoint(TRUNCATE)").fetchone()
    return removed


def query(start, end, *, client=None, outcome=None, limit=100, path=DATABASE):
    if not start < end or not 1 <= limit <= 10000:
        raise ValueError("Invalid time range or row limit")
    with closing(connect(path, read_only=True)) as connection:
        return [dict(row) for row in connection.execute("""
            SELECT * FROM audit
            WHERE recorded_at >= :start AND recorded_at < :end
              AND (:client IS NULL OR client = :client)
              AND (:outcome IS NULL OR outcome = :outcome)
            ORDER BY recorded_at DESC, service, correlation LIMIT :limit
        """, {"start": int(start.timestamp()), "end": int(end.timestamp()), "client": client,
              "outcome": outcome, "limit": limit})]


def timestamp(value):
    when = datetime.fromisoformat(value)
    if when.utcoffset() is None:
        raise argparse.ArgumentTypeError("Use an ISO 8601 timestamp with a UTC offset")
    return when


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    mode = parser.add_subparsers(dest="command", required=True)
    mode.add_parser("expire")
    search = mode.add_parser("query")
    search.add_argument("--from", dest="start", type=timestamp, required=True)
    search.add_argument("--until", dest="end", type=timestamp, required=True)
    search.add_argument("--client")
    search.add_argument("--outcome", choices=sorted(OUTCOMES))
    search.add_argument("--limit", type=int, default=100)
    args = parser.parse_args()
    if args.command == "expire":
        print(expire())
        return
    if args.client is not None and re.fullmatch(r"[a-f0-9]{64}", args.client) is None:
        parser.error("--client requires an opaque 64-character client identifier")
    for row in query(args.start, args.end, client=args.client, outcome=args.outcome, limit=args.limit):
        row["recorded_at"] = datetime.fromtimestamp(row["recorded_at"], timezone.utc).isoformat()
        print(json.dumps(row))


if __name__ == "__main__":
    main()
