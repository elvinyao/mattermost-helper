from __future__ import annotations

import json
import sqlite3
from pathlib import Path

import pytest

from mm_helper.db import STATES, Database
from mm_helper.settings import (
    DEFAULT_POLITE_CLOSINGS,
    VALID_EMOJI_ACTIONS,
    EmojiRule,
    EnvConfig,
    SettingsStore,
    UserSettings,
    load_env,
)


class TestEnvConfig:
    def test_load_env_defaults(self, monkeypatch: pytest.MonkeyPatch) -> None:
        for key in (
            "MM_URL",
            "MM_TOKEN",
            "MM_DATA_DIR",
            "MM_HOST",
            "MM_PORT",
            "MM_DEMO",
            "MM_VERIFY_SSL",
        ):
            monkeypatch.delenv(key, raising=False)

        cfg = load_env()
        assert cfg == EnvConfig(
            mm_url="",
            mm_token="",
            data_dir=Path("./data"),
            host="127.0.0.1",
            port=8787,
            demo_mode=False,
            verify_ssl=True,
        )

    def test_load_env_custom_and_booleans(self, monkeypatch: pytest.MonkeyPatch) -> None:
        monkeypatch.setenv("MM_URL", " https://mm.example.com/// ")
        monkeypatch.setenv("MM_TOKEN", " pat-secret ")
        monkeypatch.setenv("MM_DATA_DIR", "/tmp/mm-data")
        monkeypatch.setenv("MM_HOST", "0.0.0.0")
        monkeypatch.setenv("MM_PORT", "9090")
        monkeypatch.setenv("MM_DEMO", "YES")
        monkeypatch.setenv("MM_VERIFY_SSL", "false")

        cfg = load_env()
        assert cfg.mm_url == "https://mm.example.com"
        assert cfg.mm_token == "pat-secret"
        assert "pat-secret" not in repr(cfg)
        assert "pat-secret" not in str(cfg)
        assert cfg.data_dir == Path("/tmp/mm-data")
        assert cfg.host == "0.0.0.0"
        assert cfg.port == 9090
        assert cfg.demo_mode is True
        assert cfg.verify_ssl is False

    @pytest.mark.parametrize("raw", ["1", "true", "True", "yes"])
    def test_demo_mode_truthy_values(
        self, monkeypatch: pytest.MonkeyPatch, raw: str
    ) -> None:
        monkeypatch.setenv("MM_DEMO", raw)
        assert load_env().demo_mode is True

    @pytest.mark.parametrize("raw", ["0", "false", "no", ""])
    def test_demo_mode_falsy_values(
        self, monkeypatch: pytest.MonkeyPatch, raw: str
    ) -> None:
        monkeypatch.setenv("MM_DEMO", raw)
        assert load_env().demo_mode is False


class TestSettings:
    def test_emoji_rule_normalization_and_validation(self) -> None:
        rule = EmojiRule(emoji=" :PushPin: ", action="TASK", priority="HIGH", tag=" ops ", snooze_hours=8)
        assert rule.emoji == "pushpin"
        assert rule.action == "task"
        assert rule.priority == "high"
        assert rule.tag == "ops"
        assert rule.snooze_hours == 8

        # Mattermost shortcodes with +, -, digits are valid
        plus = EmojiRule(emoji=":+1:", action="done")
        assert plus.emoji == "+1"

        for action in VALID_EMOJI_ACTIONS:
            assert EmojiRule(emoji="star", action=action).action == action

        with pytest.raises(ValueError):
            EmojiRule(emoji=":::", action="task")
        with pytest.raises(ValueError):
            EmojiRule(emoji="bad emoji!", action="task")
        with pytest.raises(ValueError):
            EmojiRule(emoji="pushpin", action="archive_forever")
        with pytest.raises(ValueError):
            EmojiRule(emoji="pushpin", action="task", priority="urgent")
        with pytest.raises(ValueError):
            EmojiRule(emoji="alarm_clock", action="snooze", snooze_hours=0)
        with pytest.raises(ValueError):
            EmojiRule(emoji="alarm_clock", action="snooze", snooze_hours=True)  # type: ignore[arg-type]

    def test_user_settings_defaults_and_roundtrip(self) -> None:
        settings = UserSettings()
        assert [(r.emoji, r.action, r.snooze_hours) for r in settings.emoji_rules] == [
            ("pushpin", "task", 4),
            ("white_check_mark", "done", 4),
            ("hourglass_flowing_sand", "waiting", 4),
            ("alarm_clock", "snooze", 4),
        ]
        assert settings.ignore_bots is True
        assert settings.waiting_timeout_hours == 24
        assert settings.fyi_auto_archive_days == 3
        assert settings.default_snooze_hours == 4
        assert settings.polite_closings == list(DEFAULT_POLITE_CLOSINGS)

        reconstructed = UserSettings.from_dict(settings.to_dict())
        assert reconstructed == settings

    def test_user_settings_partial_and_empty_override(self) -> None:
        partial = UserSettings.from_dict(
            {
                "emoji_rules": [],
                "vip_users": [" alice ", "", "bob"],
                "waiting_timeout_hours": 12,
            }
        )
        assert partial.emoji_rules == []
        assert partial.vip_users == ["alice", "bob"]
        assert partial.waiting_timeout_hours == 12
        assert partial.fyi_auto_archive_days == 3
        assert partial.polite_closings == list(DEFAULT_POLITE_CLOSINGS)

        with pytest.raises(ValueError):
            UserSettings.from_dict({"waiting_timeout_hours": 0})
        with pytest.raises(ValueError):
            UserSettings.from_dict({"ignore_bots": "yes"})  # type: ignore[dict-item]
        with pytest.raises(ValueError):
            UserSettings.from_dict({"vip_users": "alice"})  # type: ignore[dict-item]

    def test_settings_store_creates_and_persists_atomically(self, tmp_path: Path) -> None:
        store = SettingsStore(tmp_path / "cfg")
        assert not store.path.exists()

        loaded = store.load()
        assert store.path.exists()
        assert len(loaded.emoji_rules) == 4

        updated = UserSettings(
            emoji_rules=[EmojiRule(emoji=":fire:", action="task", priority="high", tag="urgent")],
            vip_users=["ceo"],
            vip_channels=["incidents"],
            muted_channels=["random"],
            ignore_bots=False,
            keywords=["outage", "P0"],
            waiting_timeout_hours=48,
            fyi_auto_archive_days=7,
            default_snooze_hours=2,
        )
        saved = store.save(updated)
        assert saved == updated

        reloaded = store.load()
        assert reloaded == updated
        # Ensure atomic write left no temporary files behind
        assert [p.name for p in store.data_dir.iterdir()] == ["settings.json"]

        # Valid JSON on disk
        raw = json.loads(store.path.read_text(encoding="utf-8"))
        assert raw["emoji_rules"][0]["emoji"] == "fire"


class TestDatabase:
    @pytest.fixture
    def db(self, tmp_path: Path) -> Database:
        database = Database(tmp_path / "mm_helper.db")
        database.init()
        yield database
        database.close()

    def test_init_enables_wal_and_is_idempotent(self, tmp_path: Path) -> None:
        db_path = tmp_path / "nested" / "app.db"
        db = Database(db_path)
        db.init()
        db.init()  # idempotent
        with sqlite3.connect(db_path) as conn:
            mode = conn.execute("PRAGMA journal_mode").fetchone()[0]
        assert mode.lower() == "wal"
        db.close()

    def test_kv_operations(self, db: Database) -> None:
        assert db.get_kv("missing") is None
        assert db.get_kv("missing", "fallback") == "fallback"
        db.set_kv("ws_conn_id", "abc-123")
        assert db.get_kv("ws_conn_id") == "abc-123"
        db.set_kv("ws_conn_id", "def-456")
        assert db.get_kv("ws_conn_id") == "def-456"

    def test_users_and_channels_and_watermark(self, db: Database) -> None:
        assert db.get_user("u1") is None
        db.upsert_user("u1", "alice", "Alice A.")
        u1 = db.get_user("u1")
        assert u1 is not None
        assert u1["username"] == "alice"
        assert u1["display_name"] == "Alice A."

        db.upsert_user("u1", "alice", "Alice Anderson")
        assert db.get_user("u1")["display_name"] == "Alice Anderson"  # type: ignore[index]

        # Watermark before channel upsert should still create & persist
        db.update_channel_watermark("ch1", 1000)
        ch1 = db.get_channel("ch1")
        assert ch1 is not None and ch1["watermark_ts"] == 1000

        # Channel upsert without watermark_ts must preserve existing watermark_ts
        db.upsert_channel(
            {
                "id": "ch1",
                "team_id": "t1",
                "team_name": "eng",
                "type": "O",
                "name": "backend",
                "display_name": "Backend",
                "last_post_at": 1500,
            }
        )
        ch1 = db.get_channel("ch1")
        assert ch1 is not None
        assert ch1["watermark_ts"] == 1000
        assert ch1["team_name"] == "eng"
        assert ch1["last_post_at"] == 1500

        # Re-upserting without team_name keeps existing team_name
        db.upsert_channel({"id": "ch1", "display_name": "Backend Core"})
        assert db.get_channel("ch1")["team_name"] == "eng"  # type: ignore[index]

        # Watermark is monotonic (never regresses)
        db.update_channel_watermark("ch1", 800)
        assert db.get_channel("ch1")["watermark_ts"] == 1000  # type: ignore[index]
        db.update_channel_watermark("ch1", 2000)
        assert db.get_channel("ch1")["watermark_ts"] == 2000  # type: ignore[index]

        db.upsert_channel({"id": "ch2", "type": "D", "name": "u1__u2", "display_name": "Alpha"})
        channels = db.list_channels()
        assert [c["id"] for c in channels] == ["ch2", "ch1"]

    def test_tracked_threads(self, db: Database) -> None:
        assert db.get_tracked_thread("root-1") is None

        db.touch_tracked_thread("root-1", "ch1", my_last_post_at=1000)
        tr = db.get_tracked_thread("root-1")
        assert tr is not None
        assert tr["channel_id"] == "ch1"
        assert tr["my_last_post_at"] == 1000
        assert tr["last_other_reply_at"] == 0

        # Touching only last_other_reply_at preserves my_last_post_at
        db.touch_tracked_thread("root-1", "ch1", last_other_reply_at=1500)
        tr = db.get_tracked_thread("root-1")
        assert tr is not None
        assert tr["my_last_post_at"] == 1000
        assert tr["last_other_reply_at"] == 1500

        # Older timestamps never regress
        db.touch_tracked_thread("root-1", "", my_last_post_at=500, last_other_reply_at=1200)
        tr = db.get_tracked_thread("root-1")
        assert tr is not None
        assert tr["channel_id"] == "ch1"
        assert tr["my_last_post_at"] == 1000
        assert tr["last_other_reply_at"] == 1500

    def test_items_crud_ordering_query_and_counts(self, db: Database) -> None:
        assert db.counts_by_state() == {s: 0 for s in STATES}

        # Insert multiple items with varying priorities, overdue flags, and timestamps
        db.upsert_item(
            {
                "unit_key": "dm:1",
                "state": "reply",
                "priority": "normal",
                "trigger_kind": "dm",
                "sender_name": "Alice",
                "channel_name": "alice",
                "preview": "Regular newest message",
                "note": "Check billing logs",
                "trigger_at": 1000,
                "last_activity_at": 5000,
            }
        )
        db.upsert_item(
            {
                "unit_key": "thread:2",
                "state": "reply",
                "priority": "high",
                "tag": "release",
                "title": "Prod Deploy Signoff",
                "trigger_kind": "mention",
                "sender_name": "Bob",
                "channel_name": "platform-infra",
                "preview": "Need signoff",
                "trigger_at": 1000,
                "last_activity_at": 2000,
            }
        )
        db.upsert_item(
            {
                "unit_key": "thread:3",
                "state": "waiting",
                "waiting_overdue": 1,
                "priority": "normal",
                "trigger_kind": "thread",
                "sender_name": "林致远",
                "channel_name": "db-ops",
                "preview": "连接池调优待确认",
                "trigger_at": 1000,
                "last_activity_at": 1500,
                "waiting_since": 1500,
            }
        )
        db.upsert_item(
            {
                "unit_key": "thread:4",
                "state": "waiting",
                "waiting_overdue": 0,
                "priority": "normal",
                "trigger_kind": "thread",
                "sender_name": "Charlie",
                "channel_name": "general",
                "preview": "Fresh waiting item",
                "trigger_at": 1000,
                "last_activity_at": 9000,
                "waiting_since": 9000,
            }
        )

        # High priority sorts ahead of newer normal items
        reply_items = db.list_items(state="reply")
        assert [i["unit_key"] for i in reply_items] == ["thread:2", "dm:1"]

        # Overdue waiting sorts ahead of newer non-overdue waiting items
        waiting_items = db.list_items(state="waiting")
        assert [i["unit_key"] for i in waiting_items] == ["thread:3", "thread:4"]

        # Case-insensitive and CJK query matching across fields
        assert [i["unit_key"] for i in db.list_items(query="BILLING")] == ["dm:1"]
        assert [i["unit_key"] for i in db.list_items(query="PLATFORM")] == ["thread:2"]
        assert [i["unit_key"] for i in db.list_items(query="RELEASE")] == ["thread:2"]
        assert [i["unit_key"] for i in db.list_items(query="SIGNOFF")] == ["thread:2"]
        assert [i["unit_key"] for i in db.list_items(query="连接池")] == ["thread:3"]

        # Re-upserting without 'note' preserves user note
        merged = db.upsert_item(
            {
                "unit_key": "dm:1",
                "state": "reply",
                "trigger_kind": "dm",
                "preview": "Updated preview",
                "trigger_at": 1000,
                "last_activity_at": 6000,
            }
        )
        assert merged["note"] == "Check billing logs"
        assert merged["preview"] == "Updated preview"

        # update_item
        assert db.update_item("nonexistent", state="done") is None
        updated = db.update_item("dm:1", state="task", needs_reply=True, tag="follow-up")
        assert updated is not None
        assert updated["state"] == "task"
        assert updated["needs_reply"] == 1
        assert updated["tag"] == "follow-up"

        # Validation errors
        with pytest.raises(ValueError):
            db.update_item("dm:1", state="invalid_state")
        with pytest.raises(ValueError):
            db.update_item("dm:1", priority="p0")
        with pytest.raises(ValueError):
            db.update_item("dm:1", unknown_col="x")
        with pytest.raises(ValueError):
            db.list_items(state="bogus")

        # Counts contain all 6 states
        counts = db.counts_by_state()
        assert counts == {
            "reply": 1,
            "task": 1,
            "waiting": 2,
            "fyi": 0,
            "snoozed": 0,
            "done": 0,
        }

    def test_messages_idempotency_and_ordering(self, db: Database) -> None:
        db.add_message("dm:1", "p2", "u2", "Bob", "second", 2000, False)
        db.add_message("dm:1", "p1", "u1", "Me", "first", 1000, True)
        db.add_message("dm:1", "p3", "u2", "Bob", "third", 3000, False)
        # Idempotent on post_id (updates edited text)
        db.add_message("dm:1", "p2", "u2", "Bob", "second (edited)", 2000, False)

        msgs = db.list_messages("dm:1")
        assert [m["post_id"] for m in msgs] == ["p1", "p2", "p3"]
        assert msgs[0]["is_me"] is True
        assert msgs[1]["is_me"] is False
        assert msgs[1]["text"] == "second (edited)"

        # Limit returns latest N ordered chronologically
        latest_two = db.list_messages("dm:1", limit=2)
        assert [m["post_id"] for m in latest_two] == ["p2", "p3"]

    def test_maintenance_queries(self, db: Database) -> None:
        db.upsert_item(
            {
                "unit_key": "s1",
                "state": "snoozed",
                "prev_state": "reply",
                "trigger_kind": "dm",
                "trigger_at": 100,
                "last_activity_at": 100,
                "snooze_until": 500,
            }
        )
        db.upsert_item(
            {
                "unit_key": "s2",
                "state": "snoozed",
                "prev_state": "task",
                "trigger_kind": "dm",
                "trigger_at": 100,
                "last_activity_at": 100,
                "snooze_until": 1500,
            }
        )
        due = db.list_due_snoozes(now_ms=1000)
        assert [i["unit_key"] for i in due] == ["s1"]

        db.upsert_item(
            {
                "unit_key": "w_old",
                "state": "waiting",
                "trigger_kind": "dm",
                "trigger_at": 100,
                "last_activity_at": 100,
                "waiting_since": 400,
            }
        )
        db.upsert_item(
            {
                "unit_key": "w_new",
                "state": "waiting",
                "trigger_kind": "dm",
                "trigger_at": 100,
                "last_activity_at": 900,
                "waiting_since": 900,
            }
        )
        assert db.mark_overdue_waiting(cutoff_ms=500) == 1
        assert db.mark_overdue_waiting(cutoff_ms=500) == 0  # already marked
        assert db.get_item("w_old")["waiting_overdue"] == 1  # type: ignore[index]
        assert db.get_item("w_new")["waiting_overdue"] == 0  # type: ignore[index]

        db.upsert_item(
            {
                "unit_key": "f_old",
                "state": "fyi",
                "trigger_kind": "broadcast",
                "trigger_at": 100,
                "last_activity_at": 300,
            }
        )
        db.upsert_item(
            {
                "unit_key": "f_new",
                "state": "fyi",
                "trigger_kind": "broadcast",
                "trigger_at": 800,
                "last_activity_at": 800,
            }
        )
        assert db.auto_archive_old_fyi(cutoff_ms=500) == 1
        assert db.get_item("f_old")["state"] == "done"  # type: ignore[index]
        assert db.get_item("f_new")["state"] == "fyi"  # type: ignore[index]

    def test_seed_demo_data_is_complete_and_idempotent(self, db: Database) -> None:
        db.seed_demo_data()
        counts = db.counts_by_state()
        assert set(counts.keys()) == set(STATES)
        for state in STATES:
            assert counts[state] >= 1, f"expected demo items in state {state!r}"

        items = db.list_items()
        assert len(items) >= 10
        assert any(i["priority"] == "high" for i in items)
        assert any(i["waiting_overdue"] == 1 for i in items)
        for item in items:
            assert len(db.list_messages(item["unit_key"])) >= 1

        # Calling a second time does not duplicate items
        db.seed_demo_data()
        assert len(db.list_items()) == len(items)
