from __future__ import annotations

import asyncio
import json
import os
import re
import time
from pathlib import Path
from typing import Any
from unittest.mock import patch

import pytest
from fastapi.testclient import TestClient

from mm_helper.__main__ import main
from mm_helper.db import STATES, Database
from mm_helper.settings import EnvConfig, SettingsStore
from mm_helper.web import STATIC_DIR, create_app


class FakeSyncManager:
    def __init__(self) -> None:
        self.started = False
        self.stopped = False
        self.sync_calls = 0
        self.state = "connected"

    async def start(self) -> None:
        self.started = True

    async def stop(self) -> None:
        self.stopped = True

    async def sync_now(self) -> dict[str, Any]:
        self.sync_calls += 1
        return {"synced": True, "calls": self.sync_calls}

    def status(self) -> dict[str, Any]:
        return {
            "state": self.state,
            "last_sync_at": 1_700_000_000_000,
            "error": None,
            "me": {"id": "u-me", "username": "me"},
        }


def _seed_sample_db(db: Database) -> None:
    now = int(time.time() * 1000)
    db.upsert_item(
        {
            "unit_key": "dm:ch-alice",
            "state": "reply",
            "needs_reply": 1,
            "priority": "high",
            "tag": "urgent",
            "trigger_kind": "dm",
            "channel_id": "ch-alice",
            "channel_name": "alice",
            "channel_type": "D",
            "sender_id": "u-alice",
            "sender_name": "Alice",
            "preview": "Can we ship the patch before 5pm?",
            "trigger_at": now - 10 * 60_000,
            "last_activity_at": now - 5 * 60_000,
            "desktop_url": "mattermost://chat.example.com/_redirect/pl/p1",
            "web_url": "https://chat.example.com/_redirect/pl/p1",
        }
    )
    db.add_message("dm:ch-alice", "p0", "u-me", "Me", "Checking CI now.", now - 12 * 60_000, True)
    db.add_message("dm:ch-alice", "p1", "u-alice", "Alice", "Can we ship the patch before 5pm?", now - 5 * 60_000, False)

    db.upsert_item(
        {
            "unit_key": "thread:fyi-1",
            "state": "fyi",
            "needs_reply": 0,
            "trigger_kind": "broadcast",
            "channel_id": "ch-eng",
            "channel_name": "engineering",
            "channel_type": "O",
            "sender_id": "u-bob",
            "sender_name": "Bob",
            "preview": "@all Maintenance window Sunday 02:00 UTC.",
            "trigger_at": now - 60 * 60_000,
            "last_activity_at": now - 60 * 60_000,
        }
    )
    db.upsert_item(
        {
            "unit_key": "thread:fyi-2",
            "state": "fyi",
            "needs_reply": 0,
            "trigger_kind": "broadcast",
            "channel_id": "ch-eng",
            "channel_name": "engineering",
            "channel_type": "O",
            "sender_id": "u-carol",
            "sender_name": "Carol",
            "preview": "@channel New staging cluster is live.",
            "trigger_at": now - 30 * 60_000,
            "last_activity_at": now - 30 * 60_000,
        }
    )


@pytest.fixture
def web_ctx(tmp_path: Path):
    env = EnvConfig(data_dir=tmp_path, demo_mode=False)
    db = Database(tmp_path / "test.db")
    db.init()
    _seed_sample_db(db)
    store = SettingsStore(tmp_path)
    sync = FakeSyncManager()
    app = create_app(env=env, db=db, settings_store=store, sync_manager=sync, sse_keepalive_seconds=0.05)
    with TestClient(app) as client:
        yield client, db, store, sync, app
    db.close()


def test_health_and_lifecycle(tmp_path: Path):
    env = EnvConfig(data_dir=tmp_path)
    db = Database(tmp_path / "life.db")
    store = SettingsStore(tmp_path)
    sync = FakeSyncManager()
    app = create_app(env=env, db=db, settings_store=store, sync_manager=sync)
    with TestClient(app) as client:
        assert sync.started is True
        resp = client.get("/api/health")
        assert resp.status_code == 200
        body = resp.json()
        assert body["ok"] is True
        assert body["sync"]["state"] == "connected"
    assert sync.stopped is True
    db.close()


def test_list_items_filter_and_search(web_ctx):
    client, _db, _store, _sync, _app = web_ctx

    resp = client.get("/api/items", params={"state": "reply"})
    assert resp.status_code == 200
    data = resp.json()
    assert len(data["items"]) == 1
    assert data["items"][0]["unit_key"] == "dm:ch-alice"
    assert set(data["counts"].keys()) == set(STATES)
    assert data["counts"]["reply"] == 1
    assert data["counts"]["fyi"] == 2
    assert data["sync"]["state"] == "connected"

    # Search query
    resp_q = client.get("/api/items", params={"state": "fyi", "q": "staging"})
    assert resp_q.status_code == 200
    assert [it["unit_key"] for it in resp_q.json()["items"]] == ["thread:fyi-2"]

    # Invalid state
    resp_bad = client.get("/api/items", params={"state": "bogus"})
    assert resp_bad.status_code == 400


def test_get_item_detail_and_404(web_ctx):
    client, _db, _store, _sync, _app = web_ctx

    resp = client.get("/api/items/dm:ch-alice")
    assert resp.status_code == 200
    body = resp.json()
    assert body["item"]["sender_name"] == "Alice"
    assert len(body["messages"]) == 2
    assert body["messages"][0]["is_me"] is True
    assert body["messages"][1]["is_me"] is False

    assert client.get("/api/items/thread:does-not-exist").status_code == 404


def test_patch_item_transitions_and_fields(web_ctx):
    client, _db, _store, _sync, _app = web_ctx

    # Transition reply -> task preserves needs_reply=1 and updates metadata
    r1 = client.patch(
        "/api/items/dm:ch-alice",
        json={"state": "task", "title": "Ship hotfix", "note": "Check canary", "tag": "release", "priority": "normal"},
    )
    assert r1.status_code == 200
    item1 = r1.json()["item"]
    assert item1["state"] == "task"
    assert item1["needs_reply"] == 1
    assert item1["title"] == "Ship hotfix"
    assert item1["note"] == "Check canary"
    assert item1["tag"] == "release"
    assert item1["priority"] == "normal"

    # Snooze sets prev_state="task" and future snooze_until
    before_ms = int(time.time() * 1000)
    r2 = client.patch("/api/items/dm:ch-alice", json={"snooze_hours": 3})
    assert r2.status_code == 200
    item2 = r2.json()["item"]
    assert item2["state"] == "snoozed"
    assert item2["prev_state"] == "task"
    assert item2["snooze_until"] >= before_ms + 3 * 3_600_000 - 2000

    # Re-snooze preserves original prev_state="task"
    r2b = client.patch("/api/items/dm:ch-alice", json={"snooze_hours": 6})
    assert r2b.status_code == 200
    assert r2b.json()["item"]["prev_state"] == "task"

    # Waiting sets waiting_since and clears needs_reply
    r3 = client.patch("/api/items/dm:ch-alice", json={"state": "waiting"})
    assert r3.status_code == 200
    item3 = r3.json()["item"]
    assert item3["state"] == "waiting"
    assert item3["waiting_since"] is not None
    assert item3["snooze_until"] is None
    assert item3["needs_reply"] == 0

    # Done clears unread_count, needs_reply, and waiting_since
    r4 = client.patch("/api/items/dm:ch-alice", json={"state": "done"})
    assert r4.status_code == 200
    assert r4.json()["item"]["state"] == "done"
    assert r4.json()["item"]["unread_count"] == 0
    assert r4.json()["item"]["waiting_since"] is None
    assert r4.json()["counts"]["done"] == 1


def test_patch_item_validation(web_ctx):
    client, _db, _store, _sync, _app = web_ctx

    assert client.patch("/api/items/missing:1", json={"state": "done"}).status_code == 404
    assert client.patch("/api/items/dm:ch-alice", json={"state": "invalid"}).status_code == 400
    assert client.patch("/api/items/dm:ch-alice", json={"priority": "critical"}).status_code == 400
    assert client.patch("/api/items/dm:ch-alice", json={"snooze_hours": 0}).status_code == 400
    assert client.patch("/api/items/dm:ch-alice", json={"snooze_hours": -4}).status_code == 400
    assert client.patch("/api/items/dm:ch-alice", json={"snooze_hours": True}).status_code == 422


def test_bulk_clear_fyi(web_ctx):
    client, _db, _store, _sync, _app = web_ctx

    resp = client.post("/api/items/bulk-clear-fyi")
    assert resp.status_code == 200
    body = resp.json()
    assert body["cleared"] == 2
    assert body["counts"]["fyi"] == 0
    assert body["counts"]["done"] == 2
    assert body["counts"]["reply"] == 1

    # Second call clears nothing
    resp2 = client.post("/api/items/bulk-clear-fyi")
    assert resp2.status_code == 200
    assert resp2.json()["cleared"] == 0


def test_sync_endpoint(web_ctx):
    client, _db, _store, sync, _app = web_ctx

    resp = client.post("/api/sync")
    assert resp.status_code == 200
    body = resp.json()
    assert body["ok"] is True
    assert body["result"]["calls"] == 1
    assert sync.sync_calls == 1


def test_settings_get_put_and_validation(web_ctx):
    client, _db, _store, _sync, _app = web_ctx

    get_resp = client.get("/api/settings")
    assert get_resp.status_code == 200
    settings = get_resp.json()
    assert len(settings["emoji_rules"]) >= 4

    settings["emoji_rules"].append(
        {"emoji": ":fire:", "action": "task", "priority": "high", "tag": "hotfix", "snooze_hours": 4}
    )
    settings["vip_users"] = ["alice", "ceo"]
    settings["waiting_timeout_hours"] = 12

    put_resp = client.put("/api/settings", json=settings)
    assert put_resp.status_code == 200
    saved = put_resp.json()
    assert any(r["emoji"] == "fire" and r["priority"] == "high" and r["tag"] == "hotfix" for r in saved["emoji_rules"])
    assert saved["vip_users"] == ["alice", "ceo"]
    assert saved["waiting_timeout_hours"] == 12

    # Invalid emoji action
    bad_action = {**saved, "emoji_rules": [{"emoji": "star", "action": "explode"}]}
    assert client.put("/api/settings", json=bad_action).status_code == 400

    # Invalid emoji name
    bad_emoji = {**saved, "emoji_rules": [{"emoji": "bad emoji!", "action": "task"}]}
    assert client.put("/api/settings", json=bad_emoji).status_code == 400

    # Invalid timeout hours
    bad_hours = {**saved, "waiting_timeout_hours": 0}
    assert client.put("/api/settings", json=bad_hours).status_code == 400


@pytest.mark.asyncio
async def test_sse_events_stream(tmp_path: Path):
    env = EnvConfig(data_dir=tmp_path)
    db = Database(tmp_path / "sse.db")
    db.init()
    _seed_sample_db(db)
    store = SettingsStore(tmp_path)
    sync = FakeSyncManager()
    app = create_app(env=env, db=db, settings_store=store, sync_manager=sync, sse_keepalive_seconds=0.05)

    start_headers: dict[bytes, bytes] = {}
    chunks: list[str] = []
    got_chunk = asyncio.Event()
    disconnect = asyncio.Event()

    scope = {
        "type": "http",
        "asgi": {"version": "3.0"},
        "http_version": "1.1",
        "method": "GET",
        "scheme": "http",
        "path": "/api/events",
        "raw_path": b"/api/events",
        "query_string": b"",
        "headers": [],
        "client": ("127.0.0.1", 12345),
        "server": ("127.0.0.1", 8787),
    }

    async def receive():
        await disconnect.wait()
        return {"type": "http.disconnect"}

    async def send(message: dict[str, Any]):
        if message["type"] == "http.response.start":
            assert message["status"] == 200
            start_headers.update(dict(message["headers"]))
        elif message["type"] == "http.response.body":
            body = message.get("body", b"").decode("utf-8")
            if body:
                chunks.append(body)
                got_chunk.set()

    task = asyncio.create_task(app(scope, receive, send))
    try:
        # Wait for initial connected event + at least one keepalive
        deadline = time.monotonic() + 2.0
        while len(chunks) < 2 and time.monotonic() < deadline:
            got_chunk.clear()
            await asyncio.wait_for(got_chunk.wait(), timeout=1.0)

        # Publish a live refresh event and verify it streams immediately
        app.state.broadcaster.publish({"type": "refresh", "reason": "test"})
        while not any('"type": "refresh"' in c for c in chunks) and time.monotonic() < deadline:
            got_chunk.clear()
            await asyncio.wait_for(got_chunk.wait(), timeout=1.0)

        app.state.broadcaster.close()
        disconnect.set()
        await asyncio.wait_for(task, timeout=1.0)
    finally:
        if not task.done():
            task.cancel()
        db.close()

    assert b"text/event-stream" in start_headers[b"content-type"]
    assert any('"type": "connected"' in c for c in chunks)
    assert any(c == ": keepalive\n\n" for c in chunks)
    assert any('"type": "refresh"' in c for c in chunks)


def test_static_serving_privacy_and_xss_safety(web_ctx):
    client, db, _store, _sync, _app = web_ctx

    root = client.get("/")
    assert root.status_code == 200
    assert "text/html" in root.headers["content-type"]
    assert "default-src 'self'" in root.headers["content-security-policy"]
    assert root.headers["x-content-type-options"] == "nosniff"
    assert root.headers["x-frame-options"] == "DENY"

    css = client.get("/static/style.css")
    assert css.status_code == 200
    assert "text/css" in css.headers["content-type"]

    i18n_js = client.get("/static/i18n.js")
    assert i18n_js.status_code == 200

    js = client.get("/static/app.js")
    assert js.status_code == 200

    # Zero external CDN/font/script URLs in static assets
    for name in ("index.html", "style.css", "i18n.js", "app.js"):
        content = (STATIC_DIR / name).read_text(encoding="utf-8")
        external_refs = re.findall(r"https?://[^\s'\"<>)]+", content)
        # Allow only the standard SVG XML namespace URI
        non_svg_urls = [u for u in external_refs if u != "http://www.w3.org/2000/svg"]
        assert non_svg_urls == [], f"Unexpected external URL in {name}: {non_svg_urls}"

    # Verify JS assets avoid raw HTML injection sinks and element .title= tooltip conflicts
    for name in ("i18n.js", "app.js"):
        src = (STATIC_DIR / name).read_text(encoding="utf-8")
        for sink in ("innerHTML", "outerHTML", "insertAdjacentHTML", "document.write"):
            assert sink not in src, f"Unsafe DOM sink found in {name}: {sink}"
        assert re.findall(r"(?<!document)\.title\s*=", src) == [], f"Element .title= found in {name}"

    # Verify fixed tooltip portal, no native title/data-tip conflicts, and strict CSP (no inline style=)
    html_src = (STATIC_DIR / "index.html").read_text(encoding="utf-8")
    assert '<html lang="zh-CN">' in html_src
    assert 'id="tooltip"' in html_src
    assert 'data-tip="' in html_src
    assert " title=" not in html_src
    assert " style=" not in html_src
    assert html_src.index("/static/i18n.js") < html_src.index("/static/app.js")

    # Verify XSS payload & javascript: URLs are returned safely as JSON without HTML reflection
    now = int(time.time() * 1000)
    xss_payload = '<script>alert("xss")</script><img src=x onerror=alert(1)>'
    db.upsert_item(
        {
            "unit_key": "thread:xss-1",
            "state": "reply",
            "needs_reply": 1,
            "trigger_kind": "mention",
            "sender_name": xss_payload,
            "preview": xss_payload,
            "desktop_url": "javascript:alert(1)",
            "web_url": "data:text/html,<script>alert(1)</script>",
            "trigger_at": now,
            "last_activity_at": now,
        }
    )
    detail = client.get("/api/items/thread:xss-1")
    assert detail.status_code == 200
    assert detail.headers["content-type"].startswith("application/json")
    assert detail.json()["item"]["preview"] == xss_payload


def test_i18n_dictionary_parity_and_references():
    i18n_src = (STATIC_DIR / "i18n.js").read_text(encoding="utf-8")
    html_src = (STATIC_DIR / "index.html").read_text(encoding="utf-8")
    app_src = (STATIC_DIR / "app.js").read_text(encoding="utf-8")

    match = re.search(r"const MESSAGES = (\{.*?\n  \});", i18n_src, flags=re.DOTALL)
    assert match is not None, "Could not locate MESSAGES table in i18n.js"
    messages = json.loads(match.group(1))

    assert set(messages.keys()) == {"ja", "en", "zh"}
    ja_keys = set(messages["ja"].keys())
    en_keys = set(messages["en"].keys())
    zh_keys = set(messages["zh"].keys())
    assert ja_keys == en_keys == zh_keys
    assert len(en_keys) >= 100

    for locale, table in messages.items():
        for key, value in table.items():
            assert isinstance(value, str) and value.strip(), f"Empty translation for {locale}.{key}"

    # Verify placeholders match across locales (time.dateClock uses {monthShort} in en vs {month} in ja/zh)
    for key in en_keys:
        if key == "time.dateClock":
            continue
        placeholders = {loc: set(re.findall(r"\{(\w+)\}", messages[loc][key])) for loc in ("ja", "en", "zh")}
        assert placeholders["ja"] == placeholders["en"] == placeholders["zh"], f"Placeholder mismatch for {key}: {placeholders}"

    # Verify 3-way language switcher buttons exist in index.html
    for loc in ("ja", "en", "zh"):
        assert f'data-lang="{loc}"' in html_src

    # Verify every declarative data-i18n* attribute in index.html exists in MESSAGES
    html_keys = set(re.findall(r'data-i18n(?:-(?:placeholder|tip|aria))?="([^"]+)"', html_src))
    assert html_keys, "Expected declarative data-i18n attributes in index.html"
    assert html_keys - en_keys == set(), f"Missing i18n keys from index.html: {html_keys - en_keys}"

    # Verify every literal t("...") call in app.js and i18n.js exists in MESSAGES
    js_keys = set(re.findall(r'\bt\("([^"]+)"', app_src)) | set(re.findall(r'\bt\("([^"]+)"', i18n_src))
    assert js_keys - en_keys == set(), f"Missing i18n keys from JS: {js_keys - en_keys}"


def test_main_demo_flag(monkeypatch):
    monkeypatch.delenv("MM_DEMO", raising=False)
    monkeypatch.setenv("MM_HOST", "127.0.0.1")
    monkeypatch.setenv("MM_PORT", "9191")
    with patch("mm_helper.__main__.uvicorn.run") as mock_run:
        main(["--demo"])
        assert os.environ.get("MM_DEMO") == "1"
        mock_run.assert_called_once_with(
            "mm_helper.web:create_app",
            factory=True,
            host="127.0.0.1",
            port=9191,
        )


def test_real_sync_manager_demo_mode_integration(tmp_path: Path):
    env = EnvConfig(data_dir=tmp_path, demo_mode=True)
    app = create_app(env=env)
    with TestClient(app) as client:
        health = client.get("/api/health")
        assert health.status_code == 200
        assert health.json()["ok"] is True
        assert health.json()["sync"]["state"] == "demo"

        items_resp = client.get("/api/items", params={"state": "reply"})
        assert items_resp.status_code == 200
        data = items_resp.json()
        assert len(data["items"]) >= 1
        assert sum(data["counts"].values()) >= 6

        # Trigger manual sync in demo mode
        sync_resp = client.post("/api/sync")
        assert sync_resp.status_code == 200
        assert sync_resp.json()["ok"] is True
        assert sync_resp.json()["result"]["mode"] == "demo"
