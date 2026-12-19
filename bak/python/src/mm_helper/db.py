from __future__ import annotations

import sqlite3
import threading
import time
from pathlib import Path
from typing import Any

STATES: tuple[str, ...] = ("reply", "task", "waiting", "fyi", "snoozed", "done")
VALID_PRIORITIES: tuple[str, ...] = ("normal", "high")

_ITEM_COLUMNS: tuple[str, ...] = (
    "unit_key",
    "state",
    "prev_state",
    "needs_reply",
    "waiting_overdue",
    "priority",
    "tag",
    "title",
    "note",
    "trigger_kind",
    "channel_id",
    "channel_name",
    "channel_type",
    "team_name",
    "root_id",
    "latest_post_id",
    "sender_id",
    "sender_name",
    "preview",
    "unread_count",
    "trigger_at",
    "last_activity_at",
    "snooze_until",
    "waiting_since",
    "desktop_url",
    "web_url",
    "updated_at",
)
_UPDATABLE_ITEM_COLUMNS = frozenset(_ITEM_COLUMNS) - {"unit_key"}
_BOOL_INT_COLUMNS = frozenset({"needs_reply", "waiting_overdue"})

_SCHEMA = """
CREATE TABLE IF NOT EXISTS items (
    unit_key TEXT PRIMARY KEY,
    state TEXT NOT NULL,
    prev_state TEXT DEFAULT 'reply',
    needs_reply INTEGER DEFAULT 0,
    waiting_overdue INTEGER DEFAULT 0,
    priority TEXT DEFAULT 'normal',
    tag TEXT DEFAULT '',
    title TEXT DEFAULT '',
    note TEXT DEFAULT '',
    trigger_kind TEXT NOT NULL,
    channel_id TEXT DEFAULT '',
    channel_name TEXT DEFAULT '',
    channel_type TEXT DEFAULT '',
    team_name TEXT DEFAULT '',
    root_id TEXT DEFAULT '',
    latest_post_id TEXT DEFAULT '',
    sender_id TEXT DEFAULT '',
    sender_name TEXT DEFAULT '',
    preview TEXT DEFAULT '',
    unread_count INTEGER DEFAULT 1,
    trigger_at INTEGER NOT NULL,
    last_activity_at INTEGER NOT NULL,
    snooze_until INTEGER,
    waiting_since INTEGER,
    desktop_url TEXT DEFAULT '',
    web_url TEXT DEFAULT '',
    updated_at INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_items_state_activity
    ON items(state, last_activity_at DESC);
CREATE INDEX IF NOT EXISTS idx_items_snooze
    ON items(state, snooze_until);
CREATE INDEX IF NOT EXISTS idx_items_waiting
    ON items(state, waiting_since);

CREATE TABLE IF NOT EXISTS messages (
    post_id TEXT PRIMARY KEY,
    unit_key TEXT NOT NULL,
    sender_id TEXT DEFAULT '',
    sender_name TEXT DEFAULT '',
    text TEXT DEFAULT '',
    create_at INTEGER NOT NULL,
    is_me INTEGER DEFAULT 0
);

CREATE INDEX IF NOT EXISTS idx_messages_unit_create
    ON messages(unit_key, create_at ASC);

CREATE TABLE IF NOT EXISTS tracked_threads (
    root_id TEXT PRIMARY KEY,
    channel_id TEXT NOT NULL DEFAULT '',
    my_last_post_at INTEGER DEFAULT 0,
    last_other_reply_at INTEGER DEFAULT 0,
    updated_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS channels (
    id TEXT PRIMARY KEY,
    team_id TEXT DEFAULT '',
    team_name TEXT DEFAULT '',
    type TEXT DEFAULT '',
    name TEXT DEFAULT '',
    display_name TEXT DEFAULT '',
    last_post_at INTEGER DEFAULT 0,
    watermark_ts INTEGER DEFAULT 0,
    updated_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS users (
    id TEXT PRIMARY KEY,
    username TEXT NOT NULL DEFAULT '',
    display_name TEXT NOT NULL DEFAULT '',
    updated_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS kv (
    key TEXT PRIMARY KEY,
    value TEXT NOT NULL
);
"""


def _now_ms() -> int:
    return int(time.time() * 1000)


def _validate_state(state: Any, field_name: str = "state") -> str:
    if not isinstance(state, str) or state not in STATES:
        raise ValueError(f"Invalid {field_name}: {state!r}")
    return state


def _validate_priority(priority: Any) -> str:
    if not isinstance(priority, str) or priority not in VALID_PRIORITIES:
        raise ValueError(f"Invalid priority: {priority!r}")
    return priority


class Database:
    def __init__(self, db_path: Path | str) -> None:
        self.db_path = db_path if str(db_path) == ":memory:" else Path(db_path)
        self._lock = threading.RLock()
        self._conn: sqlite3.Connection | None = None

    def _connect(self) -> sqlite3.Connection:
        if self._conn is None:
            if str(self.db_path) != ":memory:":
                Path(self.db_path).parent.mkdir(parents=True, exist_ok=True)
            conn = sqlite3.connect(str(self.db_path), check_same_thread=False)
            conn.row_factory = sqlite3.Row
            conn.execute("PRAGMA journal_mode=WAL")
            conn.execute("PRAGMA foreign_keys=ON")
            conn.execute("PRAGMA busy_timeout=5000")
            self._conn = conn
        return self._conn

    def init(self) -> None:
        with self._lock:
            conn = self._connect()
            conn.executescript(_SCHEMA)
            conn.commit()

    def close(self) -> None:
        with self._lock:
            if self._conn is not None:
                self._conn.close()
                self._conn = None

    # --- kv ---

    def get_kv(self, key: str, default: str | None = None) -> str | None:
        with self._lock:
            row = self._connect().execute(
                "SELECT value FROM kv WHERE key = ?", (key,)
            ).fetchone()
            return row["value"] if row is not None else default

    def set_kv(self, key: str, value: str) -> None:
        with self._lock:
            conn = self._connect()
            with conn:
                conn.execute(
                    "INSERT INTO kv (key, value) VALUES (?, ?) "
                    "ON CONFLICT(key) DO UPDATE SET value = excluded.value",
                    (key, str(value)),
                )

    # --- users ---

    def upsert_user(self, user_id: str, username: str, display_name: str) -> None:
        with self._lock:
            conn = self._connect()
            with conn:
                conn.execute(
                    "INSERT INTO users (id, username, display_name, updated_at) "
                    "VALUES (?, ?, ?, ?) "
                    "ON CONFLICT(id) DO UPDATE SET "
                    "username = excluded.username, "
                    "display_name = excluded.display_name, "
                    "updated_at = excluded.updated_at",
                    (user_id, username or "", display_name or "", _now_ms()),
                )

    def get_user(self, user_id: str) -> dict[str, Any] | None:
        with self._lock:
            row = self._connect().execute(
                "SELECT * FROM users WHERE id = ?", (user_id,)
            ).fetchone()
            return dict(row) if row is not None else None

    # --- channels ---

    def upsert_channel(self, channel: dict[str, Any]) -> None:
        channel_id = channel.get("id") or channel.get("channel_id")
        if not channel_id:
            raise ValueError("channel must include 'id'")
        team_id = channel.get("team_id") or ""
        team_name = channel.get("team_name") or ""
        channel_type = channel.get("type") or channel.get("channel_type") or ""
        name = channel.get("name") or ""
        display_name = channel.get("display_name") or ""
        last_post_at = int(channel.get("last_post_at") or 0)
        has_watermark = "watermark_ts" in channel and channel["watermark_ts"] is not None
        watermark_ts = int(channel["watermark_ts"]) if has_watermark else 0
        now = _now_ms()

        with self._lock:
            conn = self._connect()
            with conn:
                conn.execute(
                    "INSERT INTO channels "
                    "(id, team_id, team_name, type, name, display_name, last_post_at, watermark_ts, updated_at) "
                    "VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?) "
                    "ON CONFLICT(id) DO UPDATE SET "
                    "team_id = CASE WHEN excluded.team_id != '' THEN excluded.team_id ELSE channels.team_id END, "
                    "team_name = CASE WHEN excluded.team_name != '' THEN excluded.team_name ELSE channels.team_name END, "
                    "type = CASE WHEN excluded.type != '' THEN excluded.type ELSE channels.type END, "
                    "name = CASE WHEN excluded.name != '' THEN excluded.name ELSE channels.name END, "
                    "display_name = CASE WHEN excluded.display_name != '' THEN excluded.display_name ELSE channels.display_name END, "
                    "last_post_at = MAX(channels.last_post_at, excluded.last_post_at), "
                    "watermark_ts = MAX(channels.watermark_ts, excluded.watermark_ts), "
                    "updated_at = excluded.updated_at",
                    (
                        channel_id,
                        team_id,
                        team_name,
                        channel_type,
                        name,
                        display_name,
                        last_post_at,
                        watermark_ts,
                        now,
                    ),
                )

    def get_channel(self, channel_id: str) -> dict[str, Any] | None:
        with self._lock:
            row = self._connect().execute(
                "SELECT * FROM channels WHERE id = ?", (channel_id,)
            ).fetchone()
            return dict(row) if row is not None else None

    def list_channels(self) -> list[dict[str, Any]]:
        with self._lock:
            rows = self._connect().execute(
                "SELECT * FROM channels ORDER BY display_name ASC, name ASC, id ASC"
            ).fetchall()
            return [dict(r) for r in rows]

    def update_channel_watermark(self, channel_id: str, ts_ms: int) -> None:
        now = _now_ms()
        with self._lock:
            conn = self._connect()
            with conn:
                conn.execute(
                    "INSERT INTO channels (id, watermark_ts, updated_at) VALUES (?, ?, ?) "
                    "ON CONFLICT(id) DO UPDATE SET "
                    "watermark_ts = MAX(channels.watermark_ts, excluded.watermark_ts), "
                    "updated_at = excluded.updated_at",
                    (channel_id, int(ts_ms), now),
                )

    # --- tracked_threads ---

    def touch_tracked_thread(
        self,
        root_id: str,
        channel_id: str,
        my_last_post_at: int | None = None,
        last_other_reply_at: int | None = None,
    ) -> None:
        now = _now_ms()
        my_ts = int(my_last_post_at) if my_last_post_at is not None else 0
        other_ts = int(last_other_reply_at) if last_other_reply_at is not None else 0
        with self._lock:
            conn = self._connect()
            with conn:
                conn.execute(
                    "INSERT INTO tracked_threads "
                    "(root_id, channel_id, my_last_post_at, last_other_reply_at, updated_at) "
                    "VALUES (?, ?, ?, ?, ?) "
                    "ON CONFLICT(root_id) DO UPDATE SET "
                    "channel_id = CASE WHEN excluded.channel_id != '' THEN excluded.channel_id ELSE tracked_threads.channel_id END, "
                    "my_last_post_at = MAX(tracked_threads.my_last_post_at, excluded.my_last_post_at), "
                    "last_other_reply_at = MAX(tracked_threads.last_other_reply_at, excluded.last_other_reply_at), "
                    "updated_at = excluded.updated_at",
                    (root_id, channel_id or "", my_ts, other_ts, now),
                )

    def get_tracked_thread(self, root_id: str) -> dict[str, Any] | None:
        with self._lock:
            row = self._connect().execute(
                "SELECT * FROM tracked_threads WHERE root_id = ?", (root_id,)
            ).fetchone()
            return dict(row) if row is not None else None

    # --- items ---

    def upsert_item(self, item: dict[str, Any]) -> dict[str, Any]:
        unit_key = item.get("unit_key")
        if not isinstance(unit_key, str) or not unit_key:
            raise ValueError("item must include a non-empty 'unit_key'")

        now = _now_ms()
        with self._lock:
            existing = self.get_item(unit_key)
            base: dict[str, Any] = existing or {
                "unit_key": unit_key,
                "state": "reply",
                "prev_state": "reply",
                "needs_reply": 0,
                "waiting_overdue": 0,
                "priority": "normal",
                "tag": "",
                "title": "",
                "note": "",
                "trigger_kind": "",
                "channel_id": "",
                "channel_name": "",
                "channel_type": "",
                "team_name": "",
                "root_id": "",
                "latest_post_id": "",
                "sender_id": "",
                "sender_name": "",
                "preview": "",
                "unread_count": 1,
                "trigger_at": now,
                "last_activity_at": now,
                "snooze_until": None,
                "waiting_since": None,
                "desktop_url": "",
                "web_url": "",
                "updated_at": now,
            }

            merged = dict(base)
            for col in _ITEM_COLUMNS:
                if col in item:
                    merged[col] = item[col]

            merged["state"] = _validate_state(merged["state"], "state")
            merged["prev_state"] = _validate_state(merged.get("prev_state") or "reply", "prev_state")
            merged["priority"] = _validate_priority(merged.get("priority") or "normal")
            if not merged.get("trigger_kind"):
                raise ValueError("item must include a non-empty 'trigger_kind'")
            merged["needs_reply"] = int(bool(merged.get("needs_reply", 0)))
            merged["waiting_overdue"] = int(bool(merged.get("waiting_overdue", 0)))
            merged["unread_count"] = int(merged.get("unread_count") or 0)
            merged["trigger_at"] = int(merged["trigger_at"])
            merged["last_activity_at"] = int(merged["last_activity_at"])
            if merged["snooze_until"] is not None:
                merged["snooze_until"] = int(merged["snooze_until"])
            if merged["waiting_since"] is not None:
                merged["waiting_since"] = int(merged["waiting_since"])
            merged["updated_at"] = (
                int(item["updated_at"])
                if "updated_at" in item and item["updated_at"] is not None
                else now
            )

            cols_sql = ", ".join(_ITEM_COLUMNS)
            placeholders = ", ".join("?" for _ in _ITEM_COLUMNS)
            updates_sql = ", ".join(
                f"{col} = excluded.{col}" for col in _ITEM_COLUMNS if col != "unit_key"
            )
            values = tuple(merged[col] for col in _ITEM_COLUMNS)

            conn = self._connect()
            with conn:
                conn.execute(
                    f"INSERT INTO items ({cols_sql}) VALUES ({placeholders}) "
                    f"ON CONFLICT(unit_key) DO UPDATE SET {updates_sql}",
                    values,
                )
            stored = self.get_item(unit_key)
            assert stored is not None
            return stored

    def get_item(self, unit_key: str) -> dict[str, Any] | None:
        with self._lock:
            row = self._connect().execute(
                "SELECT * FROM items WHERE unit_key = ?", (unit_key,)
            ).fetchone()
            return dict(row) if row is not None else None

    def update_item(self, unit_key: str, **fields: Any) -> dict[str, Any] | None:
        with self._lock:
            existing = self.get_item(unit_key)
            if existing is None:
                return None
            if not fields:
                return existing

            cleaned: dict[str, Any] = {}
            for key, value in fields.items():
                if key not in _UPDATABLE_ITEM_COLUMNS:
                    raise ValueError(f"Unknown item field: {key!r}")
                if key == "state":
                    value = _validate_state(value, "state")
                elif key == "prev_state":
                    value = _validate_state(value, "prev_state")
                elif key == "priority":
                    value = _validate_priority(value)
                elif key in _BOOL_INT_COLUMNS:
                    value = int(bool(value))
                cleaned[key] = value

            if "updated_at" not in cleaned or cleaned["updated_at"] is None:
                cleaned["updated_at"] = _now_ms()

            assignments = ", ".join(f"{col} = ?" for col in cleaned)
            params = [*cleaned.values(), unit_key]

            conn = self._connect()
            with conn:
                conn.execute(
                    f"UPDATE items SET {assignments} WHERE unit_key = ?",
                    params,
                )
            return self.get_item(unit_key)

    def list_items(
        self,
        state: str | None = None,
        query: str | None = None,
    ) -> list[dict[str, Any]]:
        clauses: list[str] = []
        params: list[Any] = []

        if state is not None:
            _validate_state(state, "state")
            clauses.append("state = ?")
            params.append(state)

        if query is not None and query.strip():
            q = query.strip().lower()
            clauses.append(
                "(instr(lower(title), ?) > 0 "
                "OR instr(lower(preview), ?) > 0 "
                "OR instr(lower(sender_name), ?) > 0 "
                "OR instr(lower(channel_name), ?) > 0 "
                "OR instr(lower(tag), ?) > 0 "
                "OR instr(lower(note), ?) > 0)"
            )
            params.extend([q] * 6)

        where_sql = f"WHERE {' AND '.join(clauses)}" if clauses else ""
        sql = (
            f"SELECT * FROM items {where_sql} "
            "ORDER BY "
            "CASE WHEN priority = 'high' OR waiting_overdue = 1 THEN 0 ELSE 1 END ASC, "
            "waiting_overdue DESC, "
            "CASE WHEN priority = 'high' THEN 0 ELSE 1 END ASC, "
            "last_activity_at DESC"
        )
        with self._lock:
            rows = self._connect().execute(sql, params).fetchall()
            return [dict(r) for r in rows]

    def counts_by_state(self) -> dict[str, int]:
        counts = {state: 0 for state in STATES}
        with self._lock:
            rows = self._connect().execute(
                "SELECT state, COUNT(*) AS cnt FROM items GROUP BY state"
            ).fetchall()
        for row in rows:
            if row["state"] in counts:
                counts[row["state"]] = int(row["cnt"])
        return counts

    # --- messages ---

    def add_message(
        self,
        unit_key: str,
        post_id: str,
        sender_id: str,
        sender_name: str,
        text: str,
        create_at: int,
        is_me: bool,
    ) -> None:
        with self._lock:
            conn = self._connect()
            with conn:
                conn.execute(
                    "INSERT INTO messages "
                    "(post_id, unit_key, sender_id, sender_name, text, create_at, is_me) "
                    "VALUES (?, ?, ?, ?, ?, ?, ?) "
                    "ON CONFLICT(post_id) DO UPDATE SET "
                    "text = excluded.text, "
                    "sender_name = CASE WHEN excluded.sender_name != '' THEN excluded.sender_name ELSE messages.sender_name END",
                    (
                        post_id,
                        unit_key,
                        sender_id or "",
                        sender_name or "",
                        text or "",
                        int(create_at),
                        int(bool(is_me)),
                    ),
                )

    def list_messages(self, unit_key: str, limit: int = 30) -> list[dict[str, Any]]:
        with self._lock:
            rows = self._connect().execute(
                "SELECT * FROM ("
                "  SELECT post_id, unit_key, sender_id, sender_name, text, create_at, is_me "
                "  FROM messages WHERE unit_key = ? "
                "  ORDER BY create_at DESC, post_id DESC LIMIT ?"
                ") ORDER BY create_at ASC, post_id ASC",
                (unit_key, int(limit)),
            ).fetchall()
        result: list[dict[str, Any]] = []
        for row in rows:
            d = dict(row)
            d["is_me"] = bool(d["is_me"])
            result.append(d)
        return result

    # --- maintenance queries ---

    def list_due_snoozes(self, now_ms: int) -> list[dict[str, Any]]:
        with self._lock:
            rows = self._connect().execute(
                "SELECT * FROM items "
                "WHERE state = 'snoozed' AND snooze_until IS NOT NULL AND snooze_until <= ? "
                "ORDER BY snooze_until ASC",
                (int(now_ms),),
            ).fetchall()
            return [dict(r) for r in rows]

    def mark_overdue_waiting(self, cutoff_ms: int) -> int:
        now = _now_ms()
        with self._lock:
            conn = self._connect()
            with conn:
                cur = conn.execute(
                    "UPDATE items SET waiting_overdue = 1, updated_at = ? "
                    "WHERE state = 'waiting' AND waiting_overdue = 0 "
                    "AND waiting_since IS NOT NULL AND waiting_since <= ?",
                    (now, int(cutoff_ms)),
                )
                return cur.rowcount

    def auto_archive_old_fyi(self, cutoff_ms: int) -> int:
        now = _now_ms()
        with self._lock:
            conn = self._connect()
            with conn:
                cur = conn.execute(
                    "UPDATE items SET state = 'done', needs_reply = 0, updated_at = ? "
                    "WHERE state = 'fyi' AND last_activity_at <= ?",
                    (now, int(cutoff_ms)),
                )
                return cur.rowcount

    # --- demo data ---

    def seed_demo_data(self) -> None:
        with self._lock:
            count = self._connect().execute("SELECT COUNT(*) FROM items").fetchone()[0]
            if count > 0:
                return

            now = _now_ms()
            minute = 60_000
            hour = 3_600_000

            demo_entries: list[tuple[dict[str, Any], list[tuple[str, str, str, str, int, bool]]]] = [
                (
                    {
                        "unit_key": "dm:demo-ch-elena",
                        "state": "reply",
                        "needs_reply": 1,
                        "priority": "high",
                        "tag": "release",
                        "trigger_kind": "dm",
                        "channel_id": "demo-ch-elena",
                        "channel_name": "elena.chen",
                        "channel_type": "D",
                        "team_name": "",
                        "latest_post_id": "demo-p-102",
                        "sender_id": "u-elena",
                        "sender_name": "Elena Chen",
                        "preview": "Production rollback window closes at 18:00 — can we sign off on v2.14.3?",
                        "unread_count": 2,
                        "trigger_at": now - 22 * minute,
                        "last_activity_at": now - 18 * minute,
                        "desktop_url": "mattermost://demo.mattermost.local/_redirect/pl/demo-p-102",
                        "web_url": "https://demo.mattermost.local/_redirect/pl/demo-p-102",
                    },
                    [
                        ("demo-p-101", "u-elena", "Elena Chen", "Canary metrics look flat for the last 40 minutes.", now - 22 * minute, False),
                        ("demo-p-102", "u-elena", "Elena Chen", "Production rollback window closes at 18:00 — can we sign off on v2.14.3?", now - 18 * minute, False),
                    ],
                ),
                (
                    {
                        "unit_key": "thread:demo-p-201",
                        "state": "reply",
                        "needs_reply": 1,
                        "priority": "normal",
                        "tag": "infra",
                        "trigger_kind": "mention",
                        "channel_id": "demo-ch-platform",
                        "channel_name": "platform-infra",
                        "channel_type": "O",
                        "team_name": "engineering",
                        "root_id": "demo-p-201",
                        "latest_post_id": "demo-p-203",
                        "sender_id": "u-lin",
                        "sender_name": "林致远",
                        "preview": "@me PgBouncer 连接池上限调到 400 后，主库 CPU 还是偏高，要不要切 transaction pooling？",
                        "unread_count": 1,
                        "trigger_at": now - 6 * hour,
                        "last_activity_at": now - 6 * hour,
                        "desktop_url": "mattermost://demo.mattermost.local/engineering/pl/demo-p-203",
                        "web_url": "https://demo.mattermost.local/engineering/pl/demo-p-203",
                    },
                    [
                        ("demo-p-201", "u-lin", "林致远", "早高峰观测到 auth-service 连接数打满。", now - 8 * hour, False),
                        ("demo-p-202", "u-me", "Me", "先临时调到 400，我看下 prepared statements 是否兼容。", now - 7 * hour, True),
                        ("demo-p-203", "u-lin", "林致远", "@me PgBouncer 连接池上限调到 400 后，主库 CPU 还是偏高，要不要切 transaction pooling？", now - 6 * hour, False),
                    ],
                ),
                (
                    {
                        "unit_key": "thread:demo-p-301",
                        "state": "reply",
                        "needs_reply": 1,
                        "priority": "normal",
                        "trigger_kind": "thread",
                        "channel_id": "demo-ch-design",
                        "channel_name": "design-review",
                        "channel_type": "P",
                        "team_name": "product",
                        "root_id": "demo-p-301",
                        "latest_post_id": "demo-p-303",
                        "sender_id": "u-kenji",
                        "sender_name": "Kenji Sato",
                        "preview": "Updated the keyboard navigation spec — do we still need Escape to clear search before closing?",
                        "unread_count": 1,
                        "trigger_at": now - 52 * hour,
                        "last_activity_at": now - 52 * hour,
                        "desktop_url": "mattermost://demo.mattermost.local/product/pl/demo-p-303",
                        "web_url": "https://demo.mattermost.local/product/pl/demo-p-303",
                    },
                    [
                        ("demo-p-301", "u-kenji", "Kenji Sato", "Drafted shortcut interactions for the inbox drawer.", now - 56 * hour, False),
                        ("demo-p-302", "u-me", "Me", "Looks great, let's keep Esc consistent with Linear.", now - 54 * hour, True),
                        ("demo-p-303", "u-kenji", "Kenji Sato", "Updated the keyboard navigation spec — do we still need Escape to clear search before closing?", now - 52 * hour, False),
                    ],
                ),
                (
                    {
                        "unit_key": "thread:demo-p-401",
                        "state": "task",
                        "needs_reply": 1,
                        "priority": "high",
                        "tag": "security",
                        "title": "Rotate staging webhook signing key",
                        "note": "Check billing-worker + notification-worker env before rotating.",
                        "trigger_kind": "emoji",
                        "channel_id": "demo-ch-sec",
                        "channel_name": "security-ops",
                        "channel_type": "P",
                        "team_name": "engineering",
                        "root_id": "demo-p-401",
                        "latest_post_id": "demo-p-402",
                        "sender_id": "u-maya",
                        "sender_name": "Maya Patel",
                        "preview": "Staging key expires Friday — can you rotate and confirm webhook replay passes?",
                        "unread_count": 1,
                        "trigger_at": now - 5 * hour,
                        "last_activity_at": now - 2 * hour,
                        "desktop_url": "mattermost://demo.mattermost.local/engineering/pl/demo-p-402",
                        "web_url": "https://demo.mattermost.local/engineering/pl/demo-p-402",
                    },
                    [
                        ("demo-p-401", "u-maya", "Maya Patel", "Audit flagged staging webhook key > 180 days old.", now - 5 * hour, False),
                        ("demo-p-402", "u-maya", "Maya Patel", "Staging key expires Friday — can you rotate and confirm webhook replay passes?", now - 2 * hour, False),
                    ],
                ),
                (
                    {
                        "unit_key": "thread:demo-p-501",
                        "state": "task",
                        "needs_reply": 0,
                        "priority": "normal",
                        "tag": "review",
                        "title": "Review PR #842 SQLite WAL backup script",
                        "note": "Verify `.backup` API vs file copy under load.",
                        "trigger_kind": "emoji",
                        "channel_id": "demo-ch-backend",
                        "channel_name": "backend",
                        "channel_type": "O",
                        "team_name": "engineering",
                        "root_id": "demo-p-501",
                        "latest_post_id": "demo-p-502",
                        "sender_id": "u-zhou",
                        "sender_name": "周明",
                        "preview": "PR #842 已补充单元测试，有空帮忙 review 一下备份锁逻辑。",
                        "unread_count": 0,
                        "trigger_at": now - 14 * hour,
                        "last_activity_at": now - 10 * hour,
                        "desktop_url": "mattermost://demo.mattermost.local/engineering/pl/demo-p-502",
                        "web_url": "https://demo.mattermost.local/engineering/pl/demo-p-502",
                    },
                    [
                        ("demo-p-501", "u-zhou", "周明", "PR #842 已补充单元测试，有空帮忙 review 一下备份锁逻辑。", now - 14 * hour, False),
                        ("demo-p-502", "u-me", "Me", "收到，今天下午看完给意见。", now - 10 * hour, True),
                    ],
                ),
                (
                    {
                        "unit_key": "dm:demo-ch-david",
                        "state": "waiting",
                        "needs_reply": 0,
                        "waiting_overdue": 1,
                        "priority": "normal",
                        "tag": "vendor",
                        "title": "Waiting on SOC2 report link from David",
                        "trigger_kind": "dm",
                        "channel_id": "demo-ch-david",
                        "channel_name": "david.kim",
                        "channel_type": "D",
                        "team_name": "",
                        "latest_post_id": "demo-p-602",
                        "sender_id": "u-david",
                        "sender_name": "David Kim",
                        "preview": "Sent you the vendor questionnaire — waiting for legal to share the updated SOC2 PDF.",
                        "unread_count": 0,
                        "trigger_at": now - 32 * hour,
                        "last_activity_at": now - 30 * hour,
                        "waiting_since": now - 30 * hour,
                        "desktop_url": "mattermost://demo.mattermost.local/_redirect/pl/demo-p-602",
                        "web_url": "https://demo.mattermost.local/_redirect/pl/demo-p-602",
                    },
                    [
                        ("demo-p-601", "u-david", "David Kim", "Sent you the vendor questionnaire — waiting for legal to share the updated SOC2 PDF.", now - 32 * hour, False),
                        ("demo-p-602", "u-me", "Me", "Ping me once legal drops the PDF and I'll finish the sign-off.", now - 30 * hour, True),
                    ],
                ),
                (
                    {
                        "unit_key": "thread:demo-p-701",
                        "state": "waiting",
                        "needs_reply": 0,
                        "waiting_overdue": 0,
                        "priority": "normal",
                        "tag": "hiring",
                        "trigger_kind": "thread",
                        "channel_id": "demo-ch-hiring",
                        "channel_name": "eng-hiring",
                        "channel_type": "P",
                        "team_name": "people",
                        "root_id": "demo-p-701",
                        "latest_post_id": "demo-p-702",
                        "sender_id": "u-sara",
                        "sender_name": "Sara Lin",
                        "preview": "Waiting on candidate availability for Thursday's systems design panel.",
                        "unread_count": 0,
                        "trigger_at": now - 4 * hour,
                        "last_activity_at": now - 3 * hour,
                        "waiting_since": now - 3 * hour,
                        "desktop_url": "mattermost://demo.mattermost.local/people/pl/demo-p-702",
                        "web_url": "https://demo.mattermost.local/people/pl/demo-p-702",
                    },
                    [
                        ("demo-p-701", "u-sara", "Sara Lin", "Waiting on candidate availability for Thursday's systems design panel.", now - 4 * hour, False),
                        ("demo-p-702", "u-me", "Me", "Thursday 14:00-17:00 works on my side.", now - 3 * hour, True),
                    ],
                ),
                (
                    {
                        "unit_key": "thread:demo-p-801",
                        "state": "fyi",
                        "needs_reply": 0,
                        "priority": "normal",
                        "trigger_kind": "broadcast",
                        "channel_id": "demo-ch-ann",
                        "channel_name": "announcements",
                        "channel_type": "O",
                        "team_name": "engineering",
                        "root_id": "demo-p-801",
                        "latest_post_id": "demo-p-801",
                        "sender_id": "u-ops",
                        "sender_name": "Release Bot",
                        "preview": "@channel Staging cluster maintenance scheduled Saturday 02:00-03:00 UTC (15 min downtime).",
                        "unread_count": 1,
                        "trigger_at": now - 5 * hour,
                        "last_activity_at": now - 5 * hour,
                        "desktop_url": "mattermost://demo.mattermost.local/engineering/pl/demo-p-801",
                        "web_url": "https://demo.mattermost.local/engineering/pl/demo-p-801",
                    },
                    [
                        ("demo-p-801", "u-ops", "Release Bot", "@channel Staging cluster maintenance scheduled Saturday 02:00-03:00 UTC (15 min downtime).", now - 5 * hour, False),
                    ],
                ),
                (
                    {
                        "unit_key": "thread:demo-p-901",
                        "state": "fyi",
                        "needs_reply": 0,
                        "priority": "normal",
                        "trigger_kind": "broadcast",
                        "channel_id": "demo-ch-town",
                        "channel_name": "town-square",
                        "channel_type": "O",
                        "team_name": "engineering",
                        "root_id": "demo-p-901",
                        "latest_post_id": "demo-p-901",
                        "sender_id": "u-hr",
                        "sender_name": "王敏",
                        "preview": "@all 本周五下午 3 点 Q4 复盘会改为线上腾讯会议，日程已更新。",
                        "unread_count": 1,
                        "trigger_at": now - 26 * hour,
                        "last_activity_at": now - 26 * hour,
                        "desktop_url": "mattermost://demo.mattermost.local/engineering/pl/demo-p-901",
                        "web_url": "https://demo.mattermost.local/engineering/pl/demo-p-901",
                    },
                    [
                        ("demo-p-901", "u-hr", "王敏", "@all 本周五下午 3 点 Q4 复盘会改为线上腾讯会议，日程已更新。", now - 26 * hour, False),
                    ],
                ),
                (
                    {
                        "unit_key": "thread:demo-p-1001",
                        "state": "snoozed",
                        "prev_state": "reply",
                        "needs_reply": 1,
                        "priority": "normal",
                        "tag": "q1",
                        "trigger_kind": "mention",
                        "channel_id": "demo-ch-product",
                        "channel_name": "product-roadmap",
                        "channel_type": "O",
                        "team_name": "product",
                        "root_id": "demo-p-1001",
                        "latest_post_id": "demo-p-1001",
                        "sender_id": "u-claire",
                        "sender_name": "Claire Wu",
                        "preview": "@me Mind adding effort estimates for the offline export milestone before Monday?",
                        "unread_count": 1,
                        "trigger_at": now - 9 * hour,
                        "last_activity_at": now - 9 * hour,
                        "snooze_until": now + 3 * hour,
                        "desktop_url": "mattermost://demo.mattermost.local/product/pl/demo-p-1001",
                        "web_url": "https://demo.mattermost.local/product/pl/demo-p-1001",
                    },
                    [
                        ("demo-p-1001", "u-claire", "Claire Wu", "@me Mind adding effort estimates for the offline export milestone before Monday?", now - 9 * hour, False),
                    ],
                ),
                (
                    {
                        "unit_key": "dm:demo-ch-alex",
                        "state": "done",
                        "needs_reply": 0,
                        "priority": "normal",
                        "trigger_kind": "dm",
                        "channel_id": "demo-ch-alex",
                        "channel_name": "alex.rivera",
                        "channel_type": "D",
                        "team_name": "",
                        "latest_post_id": "demo-p-1102",
                        "sender_id": "u-alex",
                        "sender_name": "Alex Rivera",
                        "preview": "Thanks, the Grafana dashboard link works now!",
                        "unread_count": 0,
                        "trigger_at": now - 28 * hour,
                        "last_activity_at": now - 27 * hour,
                        "desktop_url": "mattermost://demo.mattermost.local/_redirect/pl/demo-p-1102",
                        "web_url": "https://demo.mattermost.local/_redirect/pl/demo-p-1102",
                    },
                    [
                        ("demo-p-1101", "u-alex", "Alex Rivera", "Do you have the updated Grafana link for worker latency?", now - 28 * hour, False),
                        ("demo-p-1102", "u-me", "Me", "Just shared it in #platform-infra.", now - 27 * hour, True),
                    ],
                ),
            ]

            for item_data, msgs in demo_entries:
                self.upsert_item(item_data)
                for post_id, sender_id, sender_name, text, create_at, is_me in msgs:
                    self.add_message(
                        unit_key=item_data["unit_key"],
                        post_id=post_id,
                        sender_id=sender_id,
                        sender_name=sender_name,
                        text=text,
                        create_at=create_at,
                        is_me=is_me,
                    )
