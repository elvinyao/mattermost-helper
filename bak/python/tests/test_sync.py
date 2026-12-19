from __future__ import annotations

import asyncio
import json
from contextlib import asynccontextmanager
from pathlib import Path
from typing import Any
from unittest.mock import AsyncMock

import httpx
import pytest

from mm_helper.db import Database
from mm_helper.mm_client import AuthError, MattermostClient, RateLimitError
from mm_helper.settings import EnvConfig, SettingsStore
from mm_helper.sync import SyncManager, _build_ws_url

# ---------------------------------------------------------------------------
# MattermostClient tests
# ---------------------------------------------------------------------------


async def test_client_bearer_header_and_auth_errors() -> None:
    seen_headers: list[httpx.Headers] = []

    def handler(request: httpx.Request) -> httpx.Response:
        seen_headers.append(request.headers)
        if request.url.path == "/api/v4/users/me":
            return httpx.Response(200, json={"id": "u1", "username": "elvin"})
        if request.url.path == "/api/v4/users/me/teams":
            return httpx.Response(401, json={"message": "Invalid or expired session"})
        return httpx.Response(403, json={"message": "Forbidden"})

    http_client = httpx.AsyncClient(
        base_url="https://chat.example.com",
        transport=httpx.MockTransport(handler),
    )
    mm = MattermostClient("https://chat.example.com", "secret-pat", client=http_client)
    me = await mm.get_me()
    assert me["id"] == "u1"
    assert seen_headers[0]["authorization"] == "Bearer secret-pat"
    assert "cookie" not in seen_headers[0]

    with pytest.raises(AuthError) as exc_401:
        await mm.get_teams()
    assert exc_401.value.status_code == 401
    assert "secret-pat" not in str(exc_401.value)

    with pytest.raises(AuthError) as exc_403:
        await mm.get_channel("ch-secret")
    assert exc_403.value.status_code == 403
    await http_client.aclose()


async def test_client_rate_limit_429_backoff_and_exhaustion() -> None:
    calls = 0
    sleeps: list[float] = []

    async def fake_sleep(delay: float) -> None:
        sleeps.append(delay)

    def handler(request: httpx.Request) -> httpx.Response:
        nonlocal calls
        calls += 1
        if calls <= 2:
            return httpx.Response(
                429,
                headers={"X-Ratelimit-Remaining": "0", "X-Ratelimit-Reset": "2"},
                json={"message": "Rate limit exceeded"},
            )
        return httpx.Response(
            200,
            headers={"X-Ratelimit-Remaining": "50", "X-Ratelimit-Reset": "1"},
            json={"id": "u1"},
        )

    http_client = httpx.AsyncClient(
        base_url="https://chat.example.com",
        transport=httpx.MockTransport(handler),
    )
    mm = MattermostClient(
        "https://chat.example.com",
        "tok",
        client=http_client,
        max_retries=3,
        sleep_fn=fake_sleep,
    )
    assert (await mm.get_me())["id"] == "u1"
    assert calls == 3
    # Exactly one sleep per 429 retry (no duplicate sleep from _respect_rate_limit_window).
    assert len(sleeps) == 2
    assert all(s <= 30.0 for s in sleeps)

    # Exhausting retries raises RateLimitError.
    def always_429(_request: httpx.Request) -> httpx.Response:
        return httpx.Response(429, headers={"Retry-After": "120"}, json={"message": "Too many"})

    http_429 = httpx.AsyncClient(base_url="https://chat.example.com", transport=httpx.MockTransport(always_429))
    sleeps.clear()
    mm_fail = MattermostClient(
        "https://chat.example.com",
        "tok",
        client=http_429,
        max_retries=2,
        max_backoff=5.0,
        sleep_fn=fake_sleep,
    )
    with pytest.raises(RateLimitError):
        await mm_fail.get_me()
    # Backoff capped at max_backoff=5.0 even though Retry-After was 120.
    assert sleeps and all(s <= 5.0 for s in sleeps)

    await http_client.aclose()
    await http_429.aclose()


async def test_client_posts_since_cap_paginates_with_after() -> None:
    requests_seen: list[str] = []

    def handler(request: httpx.Request) -> httpx.Response:
        requests_seen.append(str(request.url))
        if "since=" in str(request.url):
            # Hit custom since_cap=2 -> client must continue with `after=p2`.
            return httpx.Response(
                200,
                json={
                    "order": ["p2", "p1"],
                    "posts": {
                        "p1": {"id": "p1", "create_at": 1000, "message": "first"},
                        "p2": {"id": "p2", "create_at": 2000, "message": "second"},
                    },
                },
            )
        if "after=p2" in str(request.url):
            return httpx.Response(
                200,
                json={
                    "order": ["p3"],
                    "posts": {
                        "p3": {"id": "p3", "create_at": 3000, "message": "third"},
                    },
                },
            )
        return httpx.Response(200, json={"order": [], "posts": {}})

    http_client = httpx.AsyncClient(
        base_url="https://chat.example.com",
        transport=httpx.MockTransport(handler),
    )
    mm = MattermostClient("https://chat.example.com", "tok", client=http_client, since_cap=2)
    result = await mm.get_channel_posts_since("ch-1", since_ms=500)
    assert set(result["posts"].keys()) == {"p1", "p2", "p3"}
    assert any("since=500" in u for u in requests_seen)
    assert any("after=p2" in u and "per_page=200" in u for u in requests_seen)
    await http_client.aclose()


async def test_client_get_user_threads_crt_disabled_and_null_reactions() -> None:
    def handler(request: httpx.Request) -> httpx.Response:
        if request.url.path.endswith("/threads"):
            return httpx.Response(404, json={"message": "Collapsed reply threads disabled"})
        if request.url.path.endswith("/reactions"):
            return httpx.Response(200, json=None)
        return httpx.Response(200, json={})

    http_client = httpx.AsyncClient(
        base_url="https://chat.example.com",
        transport=httpx.MockTransport(handler),
    )
    mm = MattermostClient("https://chat.example.com", "tok", client=http_client)
    assert await mm.get_user_threads("t1") == []
    assert await mm.get_post_reactions("p1") == []
    await http_client.aclose()


# ---------------------------------------------------------------------------
# SyncManager tests
# ---------------------------------------------------------------------------


def _make_mock_client() -> AsyncMock:
    client = AsyncMock(spec=MattermostClient)
    client.get_me.return_value = {
        "id": "u-me",
        "username": "elvin",
        "first_name": "Elvin",
        "last_name": "Yao",
        "notify_props": {"first_name": "false"},
    }
    client.get_teams.return_value = [{"id": "t-eng", "name": "engineering"}]
    client.get_channels.return_value = [
        {
            "id": "ch-1",
            "team_id": "t-eng",
            "type": "O",
            "name": "backend",
            "display_name": "Backend",
            "last_post_at": 2000,
        },
        {
            "id": "ch-idle",
            "team_id": "t-eng",
            "type": "O",
            "name": "idle",
            "display_name": "Idle",
            "last_post_at": 0,
        },
    ]
    client.search_posts.return_value = {
        "order": ["p-my-root"],
        "posts": {
            "p-my-root": {
                "id": "p-my-root",
                "user_id": "u-me",
                "channel_id": "ch-1",
                "root_id": "",
                "message": "Rolling out cache update",
                "create_at": 500,
            }
        },
    }
    client.get_user_threads.return_value = []
    client.get_channel_posts_since.return_value = {
        "order": ["p-new-1"],
        "posts": {
            "p-new-1": {
                "id": "p-new-1",
                "user_id": "u-alice",
                "channel_id": "ch-1",
                "root_id": "p-my-root",
                "message": "Seeing elevated misses on shard 2 — should we pause?",
                "create_at": 2000,
                "update_at": 2000,
                "type": "",
            }
        },
    }
    client.get_user.return_value = {
        "id": "u-alice",
        "username": "alice",
        "first_name": "Alice",
        "last_name": "Chen",
    }
    client.get_channel.return_value = {
        "id": "ch-1",
        "team_id": "t-eng",
        "type": "O",
        "name": "backend",
        "display_name": "Backend",
    }
    return client


async def test_sync_manager_demo_mode_zero_network(tmp_path: Path) -> None:
    db = Database(tmp_path / "demo.db")
    db.init()
    store = SettingsStore(tmp_path)
    events: list[dict[str, Any]] = []
    mock_client = _make_mock_client()

    env = EnvConfig(mm_url="", mm_token="", data_dir=tmp_path, demo_mode=True)
    mgr = SyncManager(
        env,
        db,
        store,
        on_change=events.append,
        client=mock_client,
        maintenance_interval=3600.0,
    )
    await mgr.start()
    try:
        st = mgr.status()
        assert st["state"] == "demo"
        assert st["error"] is None
        assert db.counts_by_state()["reply"] > 0
        # Zero network calls in demo mode!
        mock_client.get_me.assert_not_called()
        mock_client.get_channels.assert_not_called()

        res = await mgr.sync_now()
        assert res["ok"] is True and res["mode"] == "demo"
    finally:
        await mgr.stop()
        db.close()


async def test_sync_now_watermark_backfill_and_thread_seeding(tmp_path: Path) -> None:
    db = Database(tmp_path / "sync.db")
    db.init()
    store = SettingsStore(tmp_path)
    events: list[dict[str, Any]] = []
    client = _make_mock_client()

    env = EnvConfig(mm_url="https://chat.example.com", mm_token="pat-123", data_dir=tmp_path)
    mgr = SyncManager(env, db, store, on_change=events.append, client=client)

    # First sync: seeds tracked_threads, fetches ch-1 (skips ch-idle), creates reply item!
    res1 = await mgr.sync_now()
    assert res1["ok"] is True
    assert res1["synced_channels"] == 1
    assert res1["updated_items"] == 1
    assert db.get_kv("threads_seeded") == "1"
    assert db.get_tracked_thread("p-my-root") is not None
    item = db.get_item("thread:p-my-root")
    assert item is not None and item["state"] == "reply" and item["trigger_kind"] == "thread"
    assert db.get_channel("ch-1")["watermark_ts"] == 2000
    assert any(e["type"] == "refresh" for e in events)

    # Second sync with unchanged last_post_at -> skips ch-1 and does not re-seed threads!
    client.get_channel_posts_since.reset_mock()
    client.search_posts.reset_mock()
    res2 = await mgr.sync_now()
    assert res2["ok"] is True
    assert res2["synced_channels"] == 0
    client.get_channel_posts_since.assert_not_called()
    client.search_posts.assert_not_called()

    db.close()


async def test_ws_events_posted_edited_and_uncached_reaction_fetch(tmp_path: Path) -> None:
    db = Database(tmp_path / "ws.db")
    db.init()
    store = SettingsStore(tmp_path)
    events: list[dict[str, Any]] = []
    client = _make_mock_client()
    client.get_post.return_value = {
        "id": "p-uncached",
        "user_id": "u-bob",
        "channel_id": "ch-2",
        "root_id": "",
        "message": "Remember to renew TLS cert next week",
        "create_at": 5000,
        "update_at": 5000,
        "type": "",
    }
    client.get_channel.side_effect = lambda cid: {
        "id": cid,
        "team_id": "t-eng",
        "type": "P",
        "name": "ops" if cid == "ch-2" else "backend",
        "display_name": "Ops" if cid == "ch-2" else "Backend",
    }
    client.get_user.side_effect = lambda uid: {
        "id": uid,
        "username": "bob" if uid == "u-bob" else "alice",
        "first_name": "Bob" if uid == "u-bob" else "Alice",
        "last_name": "Li",
    }

    env = EnvConfig(mm_url="https://chat.example.com", mm_token="pat-123", data_dir=tmp_path)
    mgr = SyncManager(env, db, store, on_change=events.append, client=client)
    mgr._team_names = {"t-eng": "engineering"}
    await mgr._ensure_bootstrapped()

    # 1. `hello` establishes connection_id + seq=0.
    await mgr.handle_ws_event({"event": "hello", "seq": 0, "data": {"connection_id": "conn-1"}})
    assert mgr.status()["state"] == "connected"

    # 2. `posted` with JSON-encoded `post` and `mentions` (no mention yet).
    raw_post = {
        "id": "p-live-1",
        "user_id": "u-alice",
        "channel_id": "ch-1",
        "root_id": "",
        "message": "Drafting release notes",
        "create_at": 3000,
        "update_at": 3000,
        "type": "",
    }
    assert (
        await mgr.handle_ws_event(
            {"event": "posted", "seq": 1, "data": {"post": json.dumps(raw_post), "mentions": "[]"}}
        )
        is None
    )

    # 3. `post_edited` adds `@elvin` -> creates reply item!
    edited_post = dict(raw_post, message="Drafting release notes — @elvin please verify changelog", update_at=3100)
    updated = await mgr.handle_ws_event(
        {"event": "post_edited", "seq": 2, "data": {"post": json.dumps(edited_post)}}
    )
    assert updated is not None
    assert updated["unit_key"] == "thread:p-live-1"
    assert updated["state"] == "reply"

    # 4. `reaction_added` by someone else -> ignored without calling get_post!
    await mgr.handle_ws_event(
        {
            "event": "reaction_added",
            "seq": 3,
            "data": {"reaction": json.dumps({"user_id": "u-alice", "post_id": "p-uncached", "emoji_name": "pushpin"})},
        }
    )
    client.get_post.assert_not_called()

    # 4b. `reaction_added` by me with an unconfigured emoji -> ignored without calling get_post!
    await mgr.handle_ws_event(
        {
            "event": "reaction_added",
            "seq": 4,
            "data": {"reaction": json.dumps({"user_id": "u-me", "post_id": "p-uncached", "emoji_name": "thumbsup"})},
        }
    )
    client.get_post.assert_not_called()

    # 5. `reaction_added` by me on an uncached post -> fetches get_post + get_channel + get_user and creates Task!
    task_item = await mgr.handle_ws_event(
        {
            "event": "reaction_added",
            "seq": 5,
            "data": {"reaction": json.dumps({"user_id": "u-me", "post_id": "p-uncached", "emoji_name": "pushpin"})},
        }
    )
    assert task_item is not None
    assert task_item["unit_key"] == "thread:p-uncached"
    assert task_item["state"] == "task"
    assert task_item["trigger_kind"] == "emoji"
    assert task_item["team_name"] == "engineering"
    client.get_post.assert_awaited_once_with("p-uncached")

    db.close()


async def test_ws_reliable_resume_vs_gap_and_conn_id_change_backfill(tmp_path: Path) -> None:
    db = Database(tmp_path / "gap.db")
    db.init()
    store = SettingsStore(tmp_path)
    client = _make_mock_client()

    env = EnvConfig(mm_url="https://chat.example.com", mm_token="pat-123", data_dir=tmp_path)
    mgr = SyncManager(env, db, store, client=client)
    await mgr._ensure_bootstrapped()

    sync_calls = 0

    async def spy_sync_now() -> dict[str, Any]:
        nonlocal sync_calls
        sync_calls += 1
        return {"ok": True, "synced_channels": 0, "updated_items": 0}

    mgr.sync_now = spy_sync_now  # type: ignore[method-assign]

    # Initial hello -> connection_id="c1", expected seq=1.
    await mgr.handle_ws_event({"event": "hello", "seq": 0, "data": {"connection_id": "c1"}})
    assert sync_calls == 0

    # Reliable WS URL includes connection_id and sequence_number.
    assert _build_ws_url("https://chat.example.com", "c1", 1) == (
        "wss://chat.example.com/api/v4/websocket?connection_id=c1&sequence_number=1"
    )

    # Reconnect with SAME connection_id -> no redundant REST backfill.
    await mgr.handle_ws_event({"event": "hello", "seq": 0, "data": {"connection_id": "c1"}})
    assert sync_calls == 0

    # Normal in-order event seq=1 -> no backfill.
    await mgr.handle_ws_event({"event": "typing", "seq": 1, "data": {}})
    assert sync_calls == 0

    # Sequence jump (expected 2, received 5) -> triggers REST backfill!
    await mgr.handle_ws_event({"event": "typing", "seq": 5, "data": {}})
    assert sync_calls == 1

    # Reconnect with DIFFERENT connection_id -> deadQueue reset -> triggers REST backfill!
    await mgr.handle_ws_event({"event": "hello", "seq": 0, "data": {"connection_id": "c2"}})
    assert sync_calls == 2

    db.close()


async def test_auth_error_stops_ws_reconnect_storm(tmp_path: Path) -> None:
    db = Database(tmp_path / "auth.db")
    db.init()
    store = SettingsStore(tmp_path)
    events: list[dict[str, Any]] = []

    # Case 1: REST bootstrap returns AuthError -> loop exits immediately, never connects WS.
    client = _make_mock_client()
    client.get_me.side_effect = AuthError("Session expired", status_code=401)
    ws_attempts = 0

    @asynccontextmanager
    async def fake_ws_connect(_url: str, **_kwargs: Any):
        nonlocal ws_attempts
        ws_attempts += 1
        yield []

    env = EnvConfig(mm_url="https://chat.example.com", mm_token="bad-token", data_dir=tmp_path)
    mgr = SyncManager(
        env,
        db,
        store,
        on_change=events.append,
        client=client,
        ws_connect=fake_ws_connect,
        maintenance_interval=3600.0,
    )
    await mgr.start()
    assert mgr._ws_task is not None
    await asyncio.wait_for(mgr._ws_task, timeout=2.0)
    assert mgr.status()["state"] == "auth_error"
    assert ws_attempts == 0
    await mgr.stop()

    # Case 2: REST succeeds, WS handshake rejects with HTTP 401 -> stops immediately (1 attempt, no storm).
    client2 = _make_mock_client()
    ws_attempts2 = 0

    class FakeInvalidStatus(Exception):
        status_code = 401

    @asynccontextmanager
    async def failing_ws_connect(_url: str, **_kwargs: Any):
        nonlocal ws_attempts2
        ws_attempts2 += 1
        raise FakeInvalidStatus("HTTP 401")
        yield  # pragma: no cover

    mgr2 = SyncManager(
        env,
        db,
        store,
        client=client2,
        ws_connect=failing_ws_connect,
        maintenance_interval=3600.0,
    )
    await mgr2.start()
    assert mgr2._ws_task is not None
    await asyncio.wait_for(mgr2._ws_task, timeout=2.0)
    assert mgr2.status()["state"] == "auth_error"
    assert ws_attempts2 == 1
    await mgr2.stop()

    db.close()


async def test_live_loop_reliable_ws_reconnect_and_headers(tmp_path: Path) -> None:
    db = Database(tmp_path / "live.db")
    db.init()
    store = SettingsStore(tmp_path)
    client = _make_mock_client()

    seen_connects: list[tuple[str, dict[str, Any]]] = []
    second_connected = asyncio.Event()

    async def _stream_session_1():
        yield json.dumps({"event": "hello", "seq": 0, "data": {"connection_id": "conn-a"}})
        yield json.dumps(
            {
                "event": "posted",
                "seq": 1,
                "data": {
                    "post": json.dumps(
                        {
                            "id": "p-ws-live",
                            "user_id": "u-alice",
                            "channel_id": "ch-1",
                            "root_id": "",
                            "message": "@elvin live ping",
                            "create_at": 4000,
                            "update_at": 4000,
                            "type": "",
                        }
                    ),
                    "mentions": json.dumps(["u-me"]),
                },
            }
        )

    async def _stream_session_2():
        yield json.dumps({"event": "hello", "seq": 0, "data": {"connection_id": "conn-b"}})
        second_connected.set()
        await asyncio.sleep(60)

    @asynccontextmanager
    async def fake_ws_connect(url: str, **kwargs: Any):
        seen_connects.append((url, kwargs))
        if len(seen_connects) == 1:
            yield _stream_session_1()
        else:
            yield _stream_session_2()

    async def instant_sleep(_delay: float) -> None:
        await asyncio.sleep(0)

    env = EnvConfig(mm_url="https://chat.example.com", mm_token="pat-live", data_dir=tmp_path)
    mgr = SyncManager(
        env,
        db,
        store,
        client=client,
        ws_connect=fake_ws_connect,
        maintenance_interval=3600.0,
        sleep_fn=instant_sleep,
    )
    await mgr.start()
    try:
        await asyncio.wait_for(second_connected.wait(), timeout=2.0)
        assert len(seen_connects) >= 2
        url1, kw1 = seen_connects[0]
        url2, kw2 = seen_connects[1]
        assert url1 == "wss://chat.example.com/api/v4/websocket"
        assert kw1["additional_headers"]["Authorization"] == "Bearer pat-live"
        assert url2 == "wss://chat.example.com/api/v4/websocket?connection_id=conn-a&sequence_number=2"
        assert kw2["additional_headers"]["Authorization"] == "Bearer pat-live"
        assert db.get_item("thread:p-ws-live") is not None
        # Initial sync + catch-up sync after connection_id changed (conn-a -> conn-b).
        assert client.get_teams.await_count >= 2
    finally:
        await mgr.stop()
        db.close()


async def test_seed_tracked_threads_ignores_last_viewed_at_and_caches_bot_flag(tmp_path: Path) -> None:
    db = Database(tmp_path / "seed_bot.db")
    db.init()
    store = SettingsStore(tmp_path)
    client = _make_mock_client()

    # CRT returns the same thread with last_viewed_at=2500 (after Alice's unanswered reply at 2000!)
    # plus a CRT-only thread whose root post was created at 100 and viewed at 5000.
    client.get_user_threads.return_value = [
        {
            "id": "p-my-root",
            "last_viewed_at": 2500,
            "post": {"id": "p-my-root", "channel_id": "ch-1", "create_at": 500},
        },
        {
            "id": "p-crt-only",
            "last_viewed_at": 5000,
            "post": {"id": "p-crt-only", "channel_id": "ch-1", "create_at": 100},
        },
    ]

    env = EnvConfig(mm_url="https://chat.example.com", mm_token="pat-123", data_dir=tmp_path)
    mgr = SyncManager(env, db, store, client=client)

    res = await mgr.sync_now()
    assert res["ok"] is True
    # Exact search_posts timestamp (500) preserved; last_viewed_at (2500) did NOT overwrite it!
    assert db.get_tracked_thread("p-my-root")["my_last_post_at"] == 500
    assert db.get_tracked_thread("p-crt-only")["my_last_post_at"] == 100
    # Alice's unanswered reply at t=2000 IS captured!
    item = db.get_item("thread:p-my-root")
    assert item is not None and item["state"] == "reply"

    # Bot flag is preserved across cached _get_sender calls.
    client.get_user.reset_mock()
    client.get_user.return_value = {
        "id": "u-ci-bot",
        "username": "ci-bot",
        "first_name": "CI",
        "last_name": "Bot",
        "is_bot": True,
    }
    sender1 = await mgr._get_sender("u-ci-bot")
    sender2 = await mgr._get_sender("u-ci-bot")
    assert sender1["is_bot"] is True
    assert sender2["is_bot"] is True
    client.get_user.assert_awaited_once_with("u-ci-bot")

    # Engine still ignores cached bot broadcasts.
    assert mgr.engine is not None
    bot_post = {
        "id": "p-bot-cached",
        "user_id": "u-ci-bot",
        "channel_id": "ch-1",
        "root_id": "",
        "message": "@all nightly build green",
        "create_at": 6000,
        "update_at": 6000,
        "type": "",
    }
    assert mgr.engine.process_post(bot_post, db.get_channel("ch-1"), sender2) is None

    db.close()
