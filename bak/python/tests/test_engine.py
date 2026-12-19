from __future__ import annotations

from pathlib import Path
from typing import Any

import pytest

from mm_helper.db import Database
from mm_helper.engine import (
    ActionEngine,
    build_deep_links,
    strip_code_and_quotes,
    unit_key_for_post,
)
from mm_helper.settings import EmojiRule, SettingsStore

MM_URL = "https://chat.example.com"
ME_ID = "u-me"
ME_USER = "elvin"
ALICE_ID = "u-alice"
BOB_ID = "u-bob"


@pytest.fixture
def env_ctx(tmp_path: Path):
    db = Database(tmp_path / "test.db")
    db.init()
    store = SettingsStore(tmp_path)
    engine = ActionEngine(
        db=db,
        settings_store=store,
        mm_url=MM_URL,
        me_user_id=ME_ID,
        me_username=ME_USER,
    )
    yield db, store, engine
    db.close()


def _ch(
    cid: str = "ch-eng",
    *,
    ctype: str = "O",
    name: str = "engineering",
    display_name: str = "Engineering",
    team_name: str = "acme",
) -> dict[str, Any]:
    return {
        "id": cid,
        "type": ctype,
        "name": name,
        "display_name": display_name,
        "team_name": team_name,
    }


def _user(uid: str = ALICE_ID, username: str = "alice", display_name: str = "Alice Lin", **extra: Any) -> dict[str, Any]:
    return {"id": uid, "username": username, "display_name": display_name, **extra}


def _post(
    pid: str,
    message: str,
    *,
    user_id: str = ALICE_ID,
    channel_id: str = "ch-eng",
    root_id: str = "",
    create_at: int = 1_700_000_000_000,
    post_type: str = "",
    props: dict[str, Any] | None = None,
    delete_at: int = 0,
) -> dict[str, Any]:
    return {
        "id": pid,
        "user_id": user_id,
        "channel_id": channel_id,
        "root_id": root_id,
        "message": message,
        "create_at": create_at,
        "update_at": create_at,
        "type": post_type,
        "props": props or {},
        "delete_at": delete_at,
    }


def test_deep_links_and_unit_keys() -> None:
    web, desk = build_deep_links("https://chat.example.com/", "p123", channel_type="O", team_name="core")
    assert web == "https://chat.example.com/core/pl/p123"
    assert desk == "mattermost://chat.example.com/core/pl/p123"

    web_dm, desk_dm = build_deep_links("https://chat.example.com", "p456", channel_type="D", team_name="ignored")
    assert web_dm == "https://chat.example.com/_redirect/pl/p456"
    assert desk_dm == "mattermost://chat.example.com/_redirect/pl/p456"

    web_gm, desk_gm = build_deep_links("http://mm.local:8065/sub", "p789", channel_type="G", team_name="")
    assert web_gm == "http://mm.local:8065/sub/_redirect/pl/p789"
    assert desk_gm == "mattermost://mm.local:8065/sub/_redirect/pl/p789"

    assert unit_key_for_post({"id": "p1", "channel_id": "c1", "root_id": ""}, "O") == "thread:p1"
    assert unit_key_for_post({"id": "p2", "channel_id": "c1", "root_id": "p1"}, "O") == "thread:p1"
    assert unit_key_for_post({"id": "p3", "channel_id": "dm1", "root_id": ""}, "D") == "dm:dm1"
    assert unit_key_for_post({"id": "p4", "channel_id": "dm1", "root_id": "p3"}, "D") == "thread:p3"


def test_strip_code_and_quotes() -> None:
    raw = (
        "Intro\n"
        "> @elvin quoted line\n"
        "Inline `@elvin` snippet\n"
        "```python\n@elvin\n@all\n```\n"
        "Real text"
    )
    cleaned = strip_code_and_quotes(raw)
    assert "@elvin" not in cleaned
    assert "@all" not in cleaned
    assert "Intro" in cleaned and "Real text" in cleaned


def test_dm_gm_and_self_dm_filtering(env_ctx) -> None:
    db, _store, engine = env_ctx

    # Self-DM should be completely ignored.
    self_dm = _ch("ch-self", ctype="D", name=f"{ME_ID}__{ME_ID}", display_name="", team_name="")
    assert engine.process_post(_post("p-self", "my scratch note", user_id=ME_ID, channel_id="ch-self"), self_dm, _user(ME_ID, ME_USER)) is None
    assert engine.process_post(_post("p-self2", "weird", user_id=ALICE_ID, channel_id="ch-self"), self_dm, _user()) is None

    # Regular 1:1 DM creates a reply item and folds consecutive messages.
    dm = _ch("ch-dm1", ctype="D", name=f"{ALICE_ID}__{ME_ID}", display_name="", team_name="")
    item1 = engine.process_post(_post("p1", "Hey, have 5 mins?", channel_id="ch-dm1", create_at=1000), dm, _user())
    assert item1 is not None
    assert item1["unit_key"] == "dm:ch-dm1"
    assert item1["state"] == "reply"
    assert item1["needs_reply"] == 1
    assert item1["trigger_kind"] == "dm"
    assert item1["unread_count"] == 1
    assert item1["web_url"] == "https://chat.example.com/_redirect/pl/p1"
    assert item1["desktop_url"] == "mattermost://chat.example.com/_redirect/pl/p1"

    item2 = engine.process_post(_post("p2", "Need sign-off on v2", channel_id="ch-dm1", create_at=2000), dm, _user())
    assert item2 is not None
    assert item2["unit_key"] == "dm:ch-dm1"
    assert item2["unread_count"] == 2
    assert item2["trigger_at"] == 1000
    assert item2["last_activity_at"] == 2000
    assert len(db.list_messages("dm:ch-dm1")) == 2

    # Replying in DM auto-resolves the reply item to done and records my message.
    resolved_dm = engine.process_post(
        _post("p2-me", "Signed off!", user_id=ME_ID, channel_id="ch-dm1", create_at=2500),
        dm,
        _user(ME_ID, ME_USER),
    )
    assert resolved_dm is not None
    assert resolved_dm["state"] == "done"
    assert resolved_dm["needs_reply"] == 0
    assert resolved_dm["unread_count"] == 0
    assert len(db.list_messages("dm:ch-dm1")) == 3

    # Group message -> trigger_kind="gm", state="reply"
    gm = _ch("ch-gm1", ctype="G", name="gm-hash", display_name="Alice, Bob", team_name="")
    gm_item = engine.process_post(_post("p3", "Let's sync at 3pm", channel_id="ch-gm1", create_at=3000), gm, _user())
    assert gm_item is not None
    assert gm_item["unit_key"] == "dm:ch-gm1"
    assert gm_item["trigger_kind"] == "gm"
    assert gm_item["state"] == "reply"


def test_system_and_deleted_messages_ignored(env_ctx) -> None:
    _db, _store, engine = env_ctx
    ch = _ch()
    assert engine.process_post(_post("p1", "@elvin joined", post_type="system_join_channel"), ch, _user()) is None
    assert engine.process_post(_post("p2", "@elvin deleted", delete_at=1_700_000_000_001), ch, _user()) is None


def test_direct_mention_codeblock_exclusion_keywords_and_post_edited(env_ctx) -> None:
    _db, store, engine = env_ctx
    settings = store.load()
    settings.keywords = ["oncall", "紧急发布"]
    store.save(settings)

    ch = _ch()

    # Code blocks, inline code, quotes, email addresses, and partial username suffixes do NOT trigger,
    # even when Mattermost WS includes ME_ID in `mentions`.
    for idx, msg in enumerate(
        [
            "```\n@elvin please check\n```",
            "Run `@elvin` locally",
            "> @elvin said something earlier",
            "Contact foo@elvin.com",
            "Hey @elvin_yao and @elvin2",
            "Just a normal channel message",
        ]
    ):
        assert engine.process_post(_post(f"p-neg-{idx}", msg), ch, _user()) is None

    for idx, msg in enumerate(
        [
            "```\n@elvin please check\n```",
            "Run `@elvin` locally",
            "> @elvin said something earlier",
            "`@all` inside code",
        ]
    ):
        assert engine.process_post(_post(f"p-neg-ws-{idx}", msg), ch, _user(), mentions=[ME_ID]) is None

    # Mention inside code AND also outside code still triggers.
    mixed = engine.process_post(
        _post("p-mixed-code", "Run `@elvin` — @elvin does this work?", create_at=900),
        ch,
        _user(),
        mentions=[ME_ID],
    )
    assert mixed is not None and mixed["state"] == "reply" and mixed["trigger_kind"] == "mention"

    # Direct @mention with CJK adjacency works.
    item = engine.process_post(_post("p-pos-1", "请@elvin看下这个PR", create_at=1000), ch, _user())
    assert item is not None
    assert item["unit_key"] == "thread:p-pos-1"
    assert item["state"] == "reply"
    assert item["trigger_kind"] == "mention"
    assert item["web_url"] == "https://chat.example.com/acme/pl/p-pos-1"

    # Keyword triggers (English word boundary & CJK substring).
    assert engine.process_post(_post("p-kw-neg", "noncalling"), ch, _user()) is None
    kw_item = engine.process_post(_post("p-kw-1", "Who is oncall tonight?"), ch, _user())
    assert kw_item is not None and kw_item["trigger_kind"] == "mention"
    kw_zh = engine.process_post(_post("p-kw-2", "今天下午需要紧急发布一版"), ch, _user())
    assert kw_zh is not None and kw_zh["trigger_kind"] == "mention"

    # post_edited adding @me creates item; editing same post again does not inflate unread_count.
    assert engine.process_post(_post("p-edit-1", "Original text without mention", create_at=5000), ch, _user()) is None
    edited = engine.process_post(
        _post("p-edit-1", "Updated text: @elvin can you review?", create_at=5000),
        ch,
        _user(),
        is_edit=True,
    )
    assert edited is not None
    assert edited["state"] == "reply"
    assert edited["unread_count"] == 1

    edited_again = engine.process_post(
        _post("p-edit-1", "Updated text: @elvin can you review asap?", create_at=5000),
        ch,
        _user(),
        is_edit=True,
    )
    assert edited_again is not None
    assert edited_again["unread_count"] == 1


def test_broadcast_fyi_vip_escalation_and_no_downgrade(env_ctx) -> None:
    _db, store, engine = env_ctx
    settings = store.load()
    settings.vip_users = ["boss"]
    settings.vip_channels = ["incidents"]
    store.save(settings)

    ch_general = _ch("ch-gen", name="general", display_name="General")
    ch_vip = _ch("ch-inc", name="incidents", display_name="Incidents")

    # Regular @all -> FYI even if Mattermost WS `mentions` includes ME_ID.
    fyi = engine.process_post(
        _post("p-all-1", "@all Town hall starts in 10 minutes", channel_id="ch-gen", create_at=1000),
        ch_general,
        _user(ALICE_ID, "alice"),
        mentions=[ME_ID, BOB_ID],
    )
    assert fyi is not None
    assert fyi["state"] == "fyi"
    assert fyi["needs_reply"] == 0
    assert fyi["priority"] == "normal"
    assert fyi["trigger_kind"] == "broadcast"

    # Combined @all + explicit @me -> direct mention wins over broadcast!
    both = engine.process_post(
        _post("p-all-me", "@all FYI, @elvin please approve", channel_id="ch-gen", create_at=1500),
        ch_general,
        _user(ALICE_ID, "alice"),
        mentions=[ME_ID, BOB_ID],
    )
    assert both is not None
    assert both["state"] == "reply"
    assert both["trigger_kind"] == "mention"

    # Server-side group mention (`mentions=[ME_ID]` without broadcast token) -> direct mention!
    grp = engine.process_post(
        _post("p-grp", "Hey @backend-team check dashboard", channel_id="ch-gen", create_at=1600),
        ch_general,
        _user(ALICE_ID, "alice"),
        mentions=[ME_ID],
    )
    assert grp is not None
    assert grp["state"] == "reply"
    assert grp["trigger_kind"] == "mention"

    # VIP sender posting @channel -> escalated to reply + high priority.
    vip_post = engine.process_post(
        _post("p-vip-1", "@channel Please confirm Q4 goals by EOD", channel_id="ch-gen", create_at=2000),
        ch_general,
        _user("u-boss", "boss", "Big Boss"),
    )
    assert vip_post is not None
    assert vip_post["state"] == "reply"
    assert vip_post["needs_reply"] == 1
    assert vip_post["priority"] == "high"

    # VIP channel @here -> escalated to reply + high priority.
    inc_post = engine.process_post(
        _post("p-inc-1", "@here API latency spike on us-east", channel_id="ch-inc", create_at=3000),
        ch_vip,
        _user(BOB_ID, "bob"),
    )
    assert inc_post is not None
    assert inc_post["state"] == "reply"
    assert inc_post["priority"] == "high"

    # Broadcast reply in an existing `reply` thread must NOT downgrade it to `fyi`.
    root = engine.process_post(
        _post("p-root", "@elvin please check auth logs", channel_id="ch-gen", create_at=4000),
        ch_general,
        _user(),
    )
    assert root is not None and root["state"] == "reply"

    follow = engine.process_post(
        _post("p-follow", "@here sharing context for everyone", channel_id="ch-gen", root_id="p-root", create_at=5000),
        ch_general,
        _user(BOB_ID, "bob"),
    )
    assert follow is not None
    assert follow["unit_key"] == "thread:p-root"
    assert follow["state"] == "reply"
    assert follow["needs_reply"] == 1


def test_bot_and_muted_channel_filters(env_ctx) -> None:
    _db, store, engine = env_ctx
    settings = store.load()
    settings.muted_channels = ["noisy-alerts"]
    settings.vip_channels = ["vip-ops"]
    settings.ignore_bots = True
    store.save(settings)

    ch_normal = _ch("ch-1", name="dev")
    ch_muted = _ch("ch-2", name="noisy-alerts")
    ch_vip = _ch("ch-3", name="vip-ops")

    # Bot posting @all in normal channel -> ignored.
    assert (
        engine.process_post(
            _post("p-b1", "@all build succeeded", channel_id="ch-1", props={"from_bot": "true"}),
            ch_normal,
            _user("u-ci", "ci-bot"),
        )
        is None
    )
    # Bot directly mentioning @elvin -> allowed!
    bot_mention = engine.process_post(
        _post("p-b2", "@elvin your PR failed CI", channel_id="ch-1", props={"from_webhook": "true"}),
        ch_normal,
        _user("u-ci", "ci-bot"),
    )
    assert bot_mention is not None and bot_mention["state"] == "reply"

    # Bot posting @all in VIP channel -> allowed!
    bot_vip = engine.process_post(
        _post("p-b3", "@all P0 alert fired", channel_id="ch-3", props={"from_bot": "true"}),
        ch_vip,
        _user("u-alert", "pager-bot"),
    )
    assert bot_vip is not None and bot_vip["priority"] == "high"

    # Muted channel skips @all, but direct @mention passes through.
    assert engine.process_post(_post("p-m1", "@all weekly digest", channel_id="ch-2"), ch_muted, _user()) is None
    muted_mention = engine.process_post(_post("p-m2", "@elvin please take a look", channel_id="ch-2"), ch_muted, _user())
    assert muted_mention is not None and muted_mention["state"] == "reply"


def test_tracked_thread_followup_and_polite_closing_filter(env_ctx) -> None:
    db, _store, engine = env_ctx
    ch = _ch()

    # Step 1: I start a thread (or reply in one) -> tracked_threads recorded.
    assert engine.process_post(_post("p-t1", "I deployed v1.2 to staging", user_id=ME_ID, create_at=1000), ch, _user(ME_ID, ME_USER)) is None
    tracked = db.get_tracked_thread("p-t1")
    assert tracked is not None and tracked["my_last_post_at"] == 1000

    # Step 2: Someone replies with a polite closing -> does NOT create/reopen reply item.
    for idx, closing in enumerate(["好的", "收到！", "ok thanks", "LGTM 👍", "👍"]):
        res = engine.process_post(
            _post(f"p-close-{idx}", closing, user_id=ALICE_ID, root_id="p-t1", create_at=2000 + idx),
            ch,
            _user(),
        )
        assert res is None, f"Polite closing {closing!r} should not open a reply item"

    # Step 3: Substantive reply (or polite word with '?') -> creates reply item!
    substantive = engine.process_post(
        _post("p-sub-1", "收到，顺便问下数据库迁移脚本跑了吗？", user_id=ALICE_ID, root_id="p-t1", create_at=3000),
        ch,
        _user(),
    )
    assert substantive is not None
    assert substantive["unit_key"] == "thread:p-t1"
    assert substantive["state"] == "reply"
    assert substantive["trigger_kind"] == "thread"

    # Step 4: I reply -> auto-resolves reply item to done.
    resolved = engine.process_post(
        _post("p-me-2", "跑完了，验证通过", user_id=ME_ID, root_id="p-t1", create_at=4000),
        ch,
        _user(ME_ID, ME_USER),
    )
    assert resolved is not None
    assert resolved["state"] == "done"
    assert resolved["needs_reply"] == 0
    assert resolved["unread_count"] == 0

    # Step 5: Other person says "谢谢！" -> must NOT reopen the done item!
    after_done = engine.process_post(
        _post("p-close-after", "谢谢！", user_id=ALICE_ID, root_id="p-t1", create_at=5000),
        ch,
        _user(),
    )
    assert after_done is None
    assert db.get_item("thread:p-t1")["state"] == "done"
    # Message is still preserved in timeline.
    assert any(m["post_id"] == "p-close-after" for m in db.list_messages("thread:p-t1"))

    # Step 6: Other person asks a real follow-up -> reopens to reply!
    reopened = engine.process_post(
        _post("p-reopen", "Wait, staging auth is returning 500 now", user_id=ALICE_ID, root_id="p-t1", create_at=6000),
        ch,
        _user(),
    )
    assert reopened is not None
    assert reopened["state"] == "reply"
    assert reopened["needs_reply"] == 1
    assert reopened["unread_count"] == 1

    # Step 7: Mark waiting -> substantive follow-up reopens to reply & clears waiting_overdue.
    db.update_item("thread:p-t1", state="waiting", waiting_since=6500, waiting_overdue=1, needs_reply=0)
    woke = engine.process_post(
        _post("p-wait-reply", "Here are the 500 stack traces", user_id=ALICE_ID, root_id="p-t1", create_at=7000),
        ch,
        _user(),
    )
    assert woke is not None
    assert woke["state"] == "reply"
    assert woke["waiting_overdue"] == 0
    assert woke["waiting_since"] is None


def test_reply_auto_resolve_vs_task_decoupling(env_ctx) -> None:
    db, _store, engine = env_ctx
    ch = _ch()

    # Incoming mention -> reply
    item = engine.process_post(_post("p-task-1", "@elvin please rotate the staging cert", create_at=1000), ch, _user())
    assert item is not None and item["state"] == "reply"

    # User upgrades it to a Task via pushpin reaction -> stays needs_reply=1!
    task = engine.process_reaction(
        {"user_id": ME_ID, "post_id": "p-task-1", "emoji_name": ":pushpin:"},
        _post("p-task-1", "@elvin please rotate the staging cert", create_at=1000),
        ch,
        _user(),
    )
    assert task is not None
    assert task["state"] == "task"
    assert task["needs_reply"] == 1

    # I reply "Got it, doing this afternoon" -> ONLY clears needs_reply=0, NEVER closes Task!
    after_reply = engine.process_post(
        _post("p-task-2", "Got it, doing this afternoon", user_id=ME_ID, root_id="p-task-1", create_at=2000),
        ch,
        _user(ME_ID, ME_USER),
    )
    assert after_reply is not None
    assert after_reply["state"] == "task"
    assert after_reply["needs_reply"] == 0

    # If the other person asks another question on the thread -> stays state="task", sets needs_reply=1!
    followup = engine.process_post(
        _post("p-task-3", "Also rotate the staging webhook secret please?", user_id=ALICE_ID, root_id="p-task-1", create_at=3000),
        ch,
        _user(),
    )
    assert followup is not None
    assert followup["state"] == "task"
    assert followup["needs_reply"] == 1
    assert len(db.list_messages("thread:p-task-1")) == 3


def test_custom_emoji_capture_and_actions(env_ctx) -> None:
    db, store, engine = env_ctx
    settings = store.load()
    settings.emoji_rules.append(EmojiRule(emoji="fire", action="task", priority="high", tag="urgent"))
    settings.emoji_rules.append(EmojiRule(emoji="zzz", action="snooze", snooze_hours=6))
    settings.emoji_rules.append(EmojiRule(emoji="eyes", action="fyi"))
    settings.emoji_rules.append(EmojiRule(emoji="no_entry", action="ignore"))
    store.save(settings)

    ch = _ch()
    random_post = _post("p-any", "Interesting architecture proposal in #engineering", create_at=1000)

    # Reaction by someone else or removed reaction -> ignored.
    assert engine.process_reaction({"user_id": ALICE_ID, "post_id": "p-any", "emoji_name": "fire"}, random_post, ch, _user()) is None
    assert engine.process_reaction({"user_id": ME_ID, "post_id": "p-any", "emoji_name": "fire"}, random_post, ch, _user(), removed=True) is None
    assert engine.process_reaction({"user_id": ME_ID, "post_id": "p-any", "emoji_name": "unknown_emoji"}, random_post, ch, _user()) is None

    # Reacting with custom :FIRE: on uncaptured post captures it as a high-priority tagged task!
    captured = engine.process_reaction(
        {"user_id": ME_ID, "post_id": "p-any", "emoji_name": ":FIRE:"},
        random_post,
        ch,
        _user(),
        now_ms=10_000,
    )
    assert captured is not None
    assert captured["unit_key"] == "thread:p-any"
    assert captured["trigger_kind"] == "emoji"
    assert captured["state"] == "task"
    assert captured["priority"] == "high"
    assert captured["tag"] == "urgent"
    assert len(db.list_messages("thread:p-any")) == 1

    # Snooze preserves prev_state="task" and sets snooze_until = now + 6h.
    snoozed = engine.process_reaction(
        {"user_id": ME_ID, "post_id": "p-any", "emoji_name": "zzz"},
        random_post,
        ch,
        _user(),
        now_ms=20_000,
    )
    assert snoozed is not None
    assert snoozed["state"] == "snoozed"
    assert snoozed["prev_state"] == "task"
    assert snoozed["snooze_until"] == 20_000 + 6 * 3_600_000

    # Waiting sets waiting_since and clears needs_reply.
    waiting = engine.process_reaction(
        {"user_id": ME_ID, "post_id": "p-any", "emoji_name": "hourglass_flowing_sand"},
        random_post,
        ch,
        _user(),
        now_ms=30_000,
    )
    assert waiting is not None
    assert waiting["state"] == "waiting"
    assert waiting["waiting_since"] == 30_000
    assert waiting["waiting_overdue"] == 0

    # Ignore/Done marks done.
    ignored = engine.process_reaction(
        {"user_id": ME_ID, "post_id": "p-any", "emoji_name": "no_entry"},
        random_post,
        ch,
        _user(),
        now_ms=40_000,
    )
    assert ignored is not None
    assert ignored["state"] == "done"
    assert ignored["needs_reply"] == 0


def test_maintenance_tick_snooze_waiting_and_fyi(env_ctx) -> None:
    db, store, engine = env_ctx
    settings = store.load()
    settings.waiting_timeout_hours = 24
    settings.fyi_auto_archive_days = 3
    store.save(settings)

    now = 1_700_500_000_000
    hour = 3_600_000
    day = 86_400_000

    # Due snooze (prev_state=reply) -> wakes to reply with needs_reply=1
    db.upsert_item(
        {
            "unit_key": "thread:s-due-reply",
            "state": "snoozed",
            "prev_state": "reply",
            "trigger_kind": "mention",
            "trigger_at": now - 5 * hour,
            "last_activity_at": now - 5 * hour,
            "snooze_until": now - 1000,
        }
    )
    # Due snooze (prev_state=task) -> wakes to task without forcing needs_reply=1
    db.upsert_item(
        {
            "unit_key": "thread:s-due-task",
            "state": "snoozed",
            "prev_state": "task",
            "needs_reply": 0,
            "trigger_kind": "emoji",
            "trigger_at": now - 5 * hour,
            "last_activity_at": now - 5 * hour,
            "snooze_until": now,
        }
    )
    # Future snooze -> stays snoozed
    db.upsert_item(
        {
            "unit_key": "thread:s-future",
            "state": "snoozed",
            "prev_state": "reply",
            "trigger_kind": "mention",
            "trigger_at": now - hour,
            "last_activity_at": now - hour,
            "snooze_until": now + 2 * hour,
        }
    )
    # Overdue waiting (> 24h) vs fresh waiting (2h)
    db.upsert_item(
        {
            "unit_key": "thread:w-overdue",
            "state": "waiting",
            "waiting_since": now - 25 * hour,
            "waiting_overdue": 0,
            "trigger_kind": "thread",
            "trigger_at": now - 26 * hour,
            "last_activity_at": now - 25 * hour,
        }
    )
    db.upsert_item(
        {
            "unit_key": "thread:w-fresh",
            "state": "waiting",
            "waiting_since": now - 2 * hour,
            "waiting_overdue": 0,
            "trigger_kind": "thread",
            "trigger_at": now - 3 * hour,
            "last_activity_at": now - 2 * hour,
        }
    )
    # Old FYI (> 3d) vs recent FYI (1d)
    db.upsert_item(
        {
            "unit_key": "thread:f-old",
            "state": "fyi",
            "trigger_kind": "broadcast",
            "trigger_at": now - 4 * day,
            "last_activity_at": now - 4 * day,
        }
    )
    db.upsert_item(
        {
            "unit_key": "thread:f-new",
            "state": "fyi",
            "trigger_kind": "broadcast",
            "trigger_at": now - 1 * day,
            "last_activity_at": now - 1 * day,
        }
    )

    changed = engine.run_maintenance_tick(now)
    assert changed == 4

    woke_reply = db.get_item("thread:s-due-reply")
    assert woke_reply["state"] == "reply" and woke_reply["needs_reply"] == 1 and woke_reply["snooze_until"] is None

    woke_task = db.get_item("thread:s-due-task")
    assert woke_task["state"] == "task" and woke_task["needs_reply"] == 0 and woke_task["snooze_until"] is None

    assert db.get_item("thread:s-future")["state"] == "snoozed"
    assert db.get_item("thread:w-overdue")["waiting_overdue"] == 1
    assert db.get_item("thread:w-fresh")["waiting_overdue"] == 0
    assert db.get_item("thread:f-old")["state"] == "done"
    assert db.get_item("thread:f-new")["state"] == "fyi"


def test_auto_resolve_uses_last_activity_and_idempotent_out_of_order_guards(env_ctx) -> None:
    db, _store, engine = env_ctx
    dm = _ch("ch-dm-ord", ctype="D", name=f"{ALICE_ID}__{ME_ID}", display_name="", team_name="")

    # Alice sends two messages: t=1000 and t=3000 -> trigger_at=1000, last_activity_at=3000.
    i1 = engine.process_post(_post("p-dm-1", "First question", channel_id="ch-dm-ord", create_at=1000), dm, _user())
    i2 = engine.process_post(_post("p-dm-2", "Second urgent question", channel_id="ch-dm-ord", create_at=3000), dm, _user())
    assert i1 is not None and i2 is not None
    assert i2["trigger_at"] == 1000 and i2["last_activity_at"] == 3000 and i2["unread_count"] == 2

    # Idempotent replay of latest_post_id (non-edit) does NOT inflate unread_count.
    assert engine.process_post(_post("p-dm-2", "Second urgent question", channel_id="ch-dm-ord", create_at=3000), dm, _user()) is None
    assert db.get_item("dm:ch-dm-ord")["unread_count"] == 2

    # Out-of-order older incoming post (t=2000 < last_activity_at=3000) records message without
    # overwriting newer latest_post_id/preview/links.
    assert (
        engine.process_post(
            _post("p-dm-mid", "Middle context", user_id=BOB_ID, channel_id="ch-dm-ord", create_at=2000),
            dm,
            _user(BOB_ID, "bob", "Bob"),
        )
        is None
    )
    current = db.get_item("dm:ch-dm-ord")
    assert current["latest_post_id"] == "p-dm-2"
    assert current["preview"] == "Second urgent question"
    assert current["sender_name"] == "Alice Lin"
    assert current["web_url"].endswith("/pl/p-dm-2")
    assert any(m["post_id"] == "p-dm-mid" for m in db.list_messages("dm:ch-dm-ord"))

    # Older backfilled message from me (t=2500 < last_activity_at=3000, though >= trigger_at=1000)
    # must NOT resolve Alice's newer t=3000 message!
    assert (
        engine.process_post(
            _post("p-me-old", "Earlier reply to first q", user_id=ME_ID, channel_id="ch-dm-ord", create_at=2500),
            dm,
            _user(ME_ID, ME_USER),
        )
        is None
    )
    assert db.get_item("dm:ch-dm-ord")["state"] == "reply"

    # Newer reply from me (t=3500 >= last_activity_at=3000) resolves to done!
    resolved = engine.process_post(
        _post("p-me-new", "Answered second q too", user_id=ME_ID, channel_id="ch-dm-ord", create_at=3500),
        dm,
        _user(ME_ID, ME_USER),
    )
    assert resolved is not None and resolved["state"] == "done"

    # Replaying latest_post_id or an older post after item is done must NOT reopen done!
    assert engine.process_post(_post("p-dm-2", "Second urgent question", channel_id="ch-dm-ord", create_at=3000), dm, _user()) is None
    assert engine.process_post(_post("p-dm-1", "First question", channel_id="ch-dm-ord", create_at=1000), dm, _user()) is None
    assert db.get_item("dm:ch-dm-ord")["state"] == "done"
