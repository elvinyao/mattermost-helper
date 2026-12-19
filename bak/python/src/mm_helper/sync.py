from __future__ import annotations

import asyncio
import inspect
import json
import logging
import ssl
import time
from collections import OrderedDict
from collections.abc import Awaitable, Callable
from typing import Any
from urllib.parse import urlencode, urlparse

import websockets

from mm_helper.db import Database
from mm_helper.engine import ActionEngine
from mm_helper.mm_client import (
    AuthError,
    MattermostClient,
    MattermostError,
    extract_sorted_posts,
)
from mm_helper.settings import EnvConfig, SettingsStore

logger = logging.getLogger(__name__)

_RECENT_POST_CACHE_LIMIT = 256
_MAX_WS_BACKOFF_SECONDS = 30.0
_BACKFILL_CONCURRENCY = 3


def _now_ms() -> int:
    return int(time.time() * 1000)


def _parse_json_field(value: Any) -> Any:
    """Mattermost WS events encode nested post/mentions/reaction payloads as JSON strings."""
    if isinstance(value, str):
        stripped = value.strip()
        if not stripped:
            return None
        try:
            return json.loads(stripped)
        except json.JSONDecodeError:
            return None
    return value


def _format_user_display(user: dict[str, Any]) -> str:
    full = f"{user.get('first_name', '')} {user.get('last_name', '')}".strip()
    if full:
        return full
    nickname = (user.get("nickname") or "").strip()
    if nickname:
        return nickname
    return str(user.get("username") or user.get("id") or "")


def _build_ws_url(
    mm_url: str,
    connection_id: str | None = None,
    sequence_number: int | None = None,
) -> str:
    parsed = urlparse(mm_url.rstrip("/"))
    scheme = "wss" if (parsed.scheme or "https").lower() == "https" else "ws"
    netloc = parsed.netloc
    base_path = parsed.path.rstrip("/")
    url = f"{scheme}://{netloc}{base_path}/api/v4/websocket"
    if connection_id:
        params: dict[str, Any] = {"connection_id": connection_id}
        if sequence_number is not None:
            params["sequence_number"] = int(sequence_number)
        url = f"{url}?{urlencode(params)}"
    return url


def _is_ws_auth_error(exc: Exception) -> bool:
    if isinstance(exc, AuthError):
        return True
    response = getattr(exc, "response", None)
    if response is not None and getattr(response, "status_code", None) in (401, 403):
        return True
    return getattr(exc, "status_code", None) in (401, 403)


class SyncManager:
    """Manages Mattermost WebSocket streaming, REST watermark backfill, and periodic maintenance."""

    def __init__(
        self,
        env: EnvConfig,
        db: Database,
        settings_store: SettingsStore,
        on_change: Callable[[dict[str, Any]], Any] | None = None,
        *,
        client: MattermostClient | None = None,
        ws_connect: Callable[..., Any] | None = None,
        maintenance_interval: float = 30.0,
        initial_lookback_hours: int = 72,
        sleep_fn: Callable[[float], Awaitable[None]] = asyncio.sleep,
    ) -> None:
        self.env = env
        self.db = db
        self.settings_store = settings_store
        self._on_change = on_change
        self._client = client
        self._owns_client = client is None
        self._ws_connect = ws_connect or websockets.connect
        self._maintenance_interval = maintenance_interval
        self._initial_lookback_hours = initial_lookback_hours
        self._sleep = sleep_fn

        self.engine: ActionEngine | None = None
        self._running = False
        self._state = "idle"
        self._last_sync_at: int | None = None
        self._error: str | None = None
        self._me: dict[str, Any] | None = None
        self._team_names: dict[str, str] = {}

        self._ws_connection_id: str | None = None
        self._ws_expected_seq: int | None = None
        self._needs_initial_sync = False
        self._bot_user_ids: set[str] = set()
        self._recent_posts: OrderedDict[str, dict[str, Any]] = OrderedDict()

        self._sync_lock = asyncio.Lock()
        self._ws_task: asyncio.Task[None] | None = None
        self._maint_task: asyncio.Task[None] | None = None

    def status(self) -> dict[str, Any]:
        return {
            "state": self._state,
            "last_sync_at": self._last_sync_at,
            "error": self._error,
            "me": dict(self._me) if self._me is not None else None,
        }

    def _emit_change(self, payload: dict[str, Any]) -> None:
        if self._on_change is None:
            return
        try:
            res = self._on_change(payload)
            if inspect.isawaitable(res):
                asyncio.create_task(self._await_callback(res))
        except Exception:
            logger.exception("on_change callback failed")

    async def _await_callback(self, awaitable: Awaitable[Any]) -> None:
        try:
            await awaitable
        except Exception:
            logger.exception("async on_change callback failed")

    def _cache_post(self, post: dict[str, Any]) -> None:
        post_id = post.get("id")
        if not post_id:
            return
        self._recent_posts[str(post_id)] = post
        self._recent_posts.move_to_end(str(post_id))
        while len(self._recent_posts) > _RECENT_POST_CACHE_LIMIT:
            self._recent_posts.popitem(last=False)

    def _ensure_client(self) -> MattermostClient:
        if self._client is None:
            self._client = MattermostClient(
                base_url=self.env.mm_url,
                token=self.env.mm_token,
                verify_ssl=self.env.verify_ssl,
            )
            self._owns_client = True
        return self._client

    async def start(self) -> None:
        if self._running:
            return
        self._running = True

        if self.env.demo_mode:
            self.db.seed_demo_data()
            self.engine = ActionEngine(
                db=self.db,
                settings_store=self.settings_store,
                mm_url=self.env.mm_url or "https://demo.mattermost.local",
                me_user_id="u-me",
                me_username="me",
            )
            self._me = {"id": "u-me", "username": "me", "display_name": "Demo User"}
            self._state = "demo"
            self._error = None
            self._last_sync_at = _now_ms()
            self._maint_task = asyncio.create_task(self._maintenance_loop())
            self._emit_change({"type": "status", "sync": self.status()})
            return

        if not self.env.mm_url or not self.env.mm_token:
            self._state = "error"
            self._error = "MM_URL and MM_TOKEN are required unless MM_DEMO=1"
            self._maint_task = asyncio.create_task(self._maintenance_loop())
            self._emit_change({"type": "status", "sync": self.status()})
            return

        self._ensure_client()
        self._state = "connecting"
        self._error = None
        self._emit_change({"type": "status", "sync": self.status()})
        self._ws_task = asyncio.create_task(self._run_live_loop())
        self._maint_task = asyncio.create_task(self._maintenance_loop())

    async def stop(self) -> None:
        self._running = False
        tasks = [t for t in (self._ws_task, self._maint_task) if t is not None]
        for task in tasks:
            task.cancel()
        if tasks:
            await asyncio.gather(*tasks, return_exceptions=True)
        self._ws_task = None
        self._maint_task = None
        if self._client is not None and self._owns_client:
            await self._client.close()
            self._client = None

    def _run_maintenance_once(self) -> int:
        engine = self.engine or ActionEngine(
            db=self.db,
            settings_store=self.settings_store,
            mm_url=self.env.mm_url or "https://mattermost.local",
            me_user_id=(self._me or {}).get("id", ""),
            me_username=(self._me or {}).get("username", ""),
        )
        changed = engine.run_maintenance_tick(_now_ms())
        if changed > 0:
            self._emit_change(
                {"type": "refresh", "reason": "maintenance", "changed": changed, "sync": self.status()}
            )
        return changed

    async def _maintenance_loop(self) -> None:
        while self._running:
            try:
                await self._sleep(self._maintenance_interval)
                if not self._running:
                    break
                self._run_maintenance_once()
            except asyncio.CancelledError:
                raise
            except Exception:
                logger.exception("maintenance tick failed")

    async def _ensure_bootstrapped(self) -> ActionEngine:
        if self.engine is not None and self._me is not None:
            return self.engine

        client = self._ensure_client()
        me = await client.get_me()
        me_id = str(me.get("id") or "")
        me_username = str(me.get("username") or "")
        me_display = _format_user_display(me)
        notify_props = me.get("notify_props") if isinstance(me.get("notify_props"), dict) else {}
        first_name = (
            str(me.get("first_name") or "")
            if str(notify_props.get("first_name") or "").lower() == "true"
            else ""
        )

        self._me = {"id": me_id, "username": me_username, "display_name": me_display}
        if me_id:
            self.db.upsert_user(me_id, me_username, me_display)

        self.engine = ActionEngine(
            db=self.db,
            settings_store=self.settings_store,
            mm_url=self.env.mm_url,
            me_user_id=me_id,
            me_username=me_username,
            me_first_name=first_name,
        )
        return self.engine

    async def _get_sender(
        self,
        user_id: str,
        fallback_username: str | None = None,
    ) -> dict[str, Any]:
        if not user_id:
            return {"id": "", "username": fallback_username or "", "display_name": fallback_username or ""}
        cached = self.db.get_user(user_id)
        if cached is not None:
            return {**cached, "is_bot": user_id in self._bot_user_ids}

        client = self._ensure_client()
        try:
            user = await client.get_user(user_id)
        except AuthError:
            raise
        except MattermostError:
            uname = (fallback_username or "").lstrip("@")
            return {"id": user_id, "username": uname, "display_name": uname or user_id}

        username = str(user.get("username") or (fallback_username or "").lstrip("@"))
        display = _format_user_display(user)
        is_bot = bool(user.get("is_bot"))
        if is_bot:
            self._bot_user_ids.add(user_id)
        self.db.upsert_user(user_id, username, display)
        return {
            "id": user_id,
            "username": username,
            "display_name": display,
            "is_bot": is_bot,
        }

    async def _get_channel(
        self,
        channel_id: str,
        fallback_data: dict[str, Any] | None = None,
    ) -> dict[str, Any]:
        cached = self.db.get_channel(channel_id) if channel_id else None
        if cached is not None and cached.get("type"):
            return cached

        client = self._ensure_client()
        try:
            ch = await client.get_channel(channel_id)
        except AuthError:
            raise
        except MattermostError:
            fb = fallback_data or {}
            return {
                "id": channel_id,
                "type": str(fb.get("channel_type") or ""),
                "name": str(fb.get("channel_name") or ""),
                "display_name": str(fb.get("channel_display_name") or ""),
                "team_name": str(fb.get("team_name") or ""),
            }

        team_id = str(ch.get("team_id") or "")
        team_name = self._team_names.get(team_id, "")
        if team_id and not team_name:
            try:
                teams = await client.get_teams()
                self._team_names.update({str(t["id"]): str(t.get("name") or "") for t in teams if t.get("id")})
                team_name = self._team_names.get(team_id, "")
            except AuthError:
                raise
            except MattermostError:
                pass

        enriched = dict(ch)
        enriched["team_name"] = team_name
        self.db.upsert_channel(enriched)
        return self.db.get_channel(channel_id) or enriched

    async def _seed_tracked_threads(self, teams: list[dict[str, Any]]) -> None:
        if self.db.get_kv("threads_seeded") == "1":
            return
        client = self._ensure_client()
        me_id = (self._me or {}).get("id", "")
        me_username = (self._me or {}).get("username", "")

        for team in teams:
            team_id = str(team.get("id") or "")
            if not team_id:
                continue

            # 1. Seed exact timestamps from recent posts authored by me.
            if me_username:
                try:
                    search_res = await client.search_posts(team_id, f"from:{me_username}")
                    for post in extract_sorted_posts(search_res):
                        if str(post.get("user_id") or "") == me_id:
                            root_id = str(post.get("root_id") or post.get("id") or "")
                            if root_id:
                                self.db.touch_tracked_thread(
                                    root_id=root_id,
                                    channel_id=str(post.get("channel_id") or ""),
                                    my_last_post_at=int(post.get("create_at") or 0),
                                )
                except AuthError:
                    raise
                except MattermostError:
                    logger.debug("search_posts failed for team %s during thread seeding", team_id)

            # 2. Supplement with CRT user threads (returns [] gracefully if CRT is disabled).
            threads = await client.get_user_threads(team_id)
            for thread in threads:
                root_post = thread.get("post") if isinstance(thread.get("post"), dict) else {}
                root_id = str(thread.get("id") or root_post.get("id") or "")
                if not root_id:
                    continue
                channel_id = str(root_post.get("channel_id") or thread.get("channel_id") or "")
                existing_tracked = self.db.get_tracked_thread(root_id)
                if existing_tracked is not None and int(existing_tracked.get("my_last_post_at") or 0) > 0:
                    # Preserve exact post timestamp seeded by search_posts; never overwrite with last_viewed_at.
                    self.db.touch_tracked_thread(
                        root_id=root_id,
                        channel_id=channel_id,
                        my_last_post_at=None,
                    )
                else:
                    fallback_ts = int(root_post.get("create_at") or 0)
                    self.db.touch_tracked_thread(
                        root_id=root_id,
                        channel_id=channel_id,
                        my_last_post_at=fallback_ts,
                    )

        self.db.set_kv("threads_seeded", "1")

    async def _fetch_all_channels(self, teams: list[dict[str, Any]]) -> list[dict[str, Any]]:
        client = self._ensure_client()
        try:
            return await client.get_channels("me")
        except AuthError:
            raise
        except MattermostError as exc:
            if exc.status_code != 404:
                raise
            # Fallback for older Mattermost servers (<6.1) lacking /users/me/channels.
            seen: dict[str, dict[str, Any]] = {}
            for team in teams:
                tid = str(team.get("id") or "")
                if not tid:
                    continue
                for ch in await client.get_team_channels(tid):
                    cid = str(ch.get("id") or "")
                    if cid:
                        seen[cid] = ch
            return list(seen.values())

    async def sync_now(self) -> dict[str, Any]:
        if self.env.demo_mode:
            changed = self._run_maintenance_once()
            self._last_sync_at = _now_ms()
            return {"ok": True, "mode": "demo", "synced_channels": 0, "updated_items": changed}

        if not self.env.mm_url or not self.env.mm_token:
            return {"ok": False, "error": self._error or "MM_URL and MM_TOKEN are required"}

        async with self._sync_lock:
            try:
                engine = await self._ensure_bootstrapped()
                client = self._ensure_client()

                teams = await client.get_teams()
                self._team_names = {
                    str(t["id"]): str(t.get("name") or "")
                    for t in teams
                    if t.get("id")
                }

                await self._seed_tracked_threads(teams)

                remote_channels = await self._fetch_all_channels(teams)
                local_channels = {c["id"]: c for c in self.db.list_channels()}

                now_ms = _now_ms()
                default_since = max(0, now_ms - self._initial_lookback_hours * 3_600_000)

                channels_to_sync: list[tuple[dict[str, Any], int, int]] = []
                for ch in remote_channels:
                    cid = str(ch.get("id") or "")
                    if not cid:
                        continue
                    team_id = str(ch.get("team_id") or "")
                    enriched = dict(ch)
                    enriched["team_name"] = self._team_names.get(team_id, "")
                    self.db.upsert_channel(enriched)

                    local_watermark = int(local_channels.get(cid, {}).get("watermark_ts") or 0)
                    remote_last_post_at = int(ch.get("last_post_at") or 0)
                    if remote_last_post_at == 0 or remote_last_post_at <= local_watermark:
                        continue

                    since_ms = local_watermark if local_watermark > 0 else default_since
                    channels_to_sync.append((enriched, since_ms, remote_last_post_at))

                sem = asyncio.Semaphore(_BACKFILL_CONCURRENCY)

                async def _fetch_channel_posts(
                    ch: dict[str, Any], since_ms: int, remote_last: int
                ) -> tuple[dict[str, Any], list[dict[str, Any]], int]:
                    async with sem:
                        post_list = await client.get_channel_posts_since(ch["id"], since_ms)
                        return ch, extract_sorted_posts(post_list), remote_last

                fetched_batches = await asyncio.gather(
                    *(_fetch_channel_posts(ch, since_ms, r_last) for ch, since_ms, r_last in channels_to_sync)
                )

                updated_items = 0
                for ch, posts, remote_last in fetched_batches:
                    max_ts = remote_last
                    for post in posts:
                        self._cache_post(post)
                        sender = await self._get_sender(str(post.get("user_id") or ""))
                        res = engine.process_post(post, ch, sender, mentions=None, is_edit=False)
                        if res is not None:
                            updated_items += 1
                        post_ts = max(int(post.get("update_at") or 0), int(post.get("create_at") or 0))
                        max_ts = max(max_ts, post_ts)
                    self.db.update_channel_watermark(ch["id"], max_ts)

                updated_items += engine.run_maintenance_tick(_now_ms())
                self._last_sync_at = _now_ms()
                self._needs_initial_sync = False
                if self._state == "error":
                    self._error = None

                result = {
                    "ok": True,
                    "synced_channels": len(channels_to_sync),
                    "updated_items": updated_items,
                }
                if updated_items > 0:
                    self._emit_change(
                        {"type": "refresh", "reason": "sync", "updated_items": updated_items, "sync": self.status()}
                    )
                return result
            except AuthError as exc:
                self._state = "auth_error"
                self._error = str(exc)
                self._emit_change({"type": "status", "sync": self.status()})
                return {"ok": False, "error": str(exc)}
            except MattermostError as exc:
                self._error = str(exc)
                self._emit_change({"type": "status", "sync": self.status()})
                return {"ok": False, "error": str(exc)}

    async def handle_ws_event(self, event: dict[str, Any]) -> dict[str, Any] | None:
        """Process a single decoded Mattermost WebSocket event frame."""
        if not isinstance(event, dict):
            return None

        if event.get("status") == "FAIL":
            err = event.get("error") if isinstance(event.get("error"), dict) else {}
            err_id = str(err.get("id") or "")
            err_msg = str(err.get("message") or "WebSocket command failed")
            if err.get("status_code") in (401, 403) or "session" in err_id or "auth" in err_id:
                raise AuthError(f"WebSocket auth failed: {err_msg}", status_code=401)
            return None

        event_type = event.get("event")
        data = event.get("data") if isinstance(event.get("data"), dict) else {}
        seq = event.get("seq")

        if event_type == "hello":
            new_conn_id = data.get("connection_id")
            conn_changed = bool(
                self._ws_connection_id and new_conn_id and new_conn_id != self._ws_connection_id
            )
            if conn_changed or self._ws_connection_id is None:
                self._ws_connection_id = str(new_conn_id) if new_conn_id else None
                self._ws_expected_seq = (seq + 1) if isinstance(seq, int) else 1
            elif self._ws_expected_seq is None and isinstance(seq, int):
                self._ws_expected_seq = seq + 1

            self._state = "connected"
            self._error = None
            self._emit_change({"type": "status", "sync": self.status()})
            if conn_changed or self._needs_initial_sync:
                await self.sync_now()
                if self._state == "auth_error":
                    raise AuthError(self._error or "Authentication failed", status_code=401)
            return None

        # Detect dropped events (sequence number jump) and backfill via REST.
        if isinstance(seq, int):
            seq_jumped = self._ws_expected_seq is not None and seq > self._ws_expected_seq
            if self._ws_expected_seq is None or seq >= self._ws_expected_seq:
                self._ws_expected_seq = seq + 1
            if seq_jumped:
                await self.sync_now()
                if self._state == "auth_error":
                    raise AuthError(self._error or "Authentication failed", status_code=401)

        if event_type in ("posted", "post_edited"):
            engine = await self._ensure_bootstrapped()
            post = _parse_json_field(data.get("post"))
            if not isinstance(post, dict) or not post.get("id"):
                return None
            self._cache_post(post)

            mentions_raw = _parse_json_field(data.get("mentions"))
            mentions = mentions_raw if isinstance(mentions_raw, list) else None

            channel_id = str(post.get("channel_id") or "")
            channel = await self._get_channel(channel_id, fallback_data=data)
            sender = await self._get_sender(
                str(post.get("user_id") or ""),
                fallback_username=data.get("sender_name"),
            )

            updated = engine.process_post(
                post,
                channel,
                sender,
                mentions=mentions,
                is_edit=(event_type == "post_edited"),
            )
            post_ts = max(int(post.get("update_at") or 0), int(post.get("create_at") or 0))
            if channel_id and post_ts > 0:
                self.db.update_channel_watermark(channel_id, post_ts)

            if updated is not None:
                self._emit_change(
                    {
                        "type": "refresh",
                        "reason": event_type,
                        "unit_key": updated["unit_key"],
                        "sync": self.status(),
                    }
                )
            return updated

        if event_type in ("reaction_added", "reaction_removed"):
            engine = await self._ensure_bootstrapped()
            reaction = _parse_json_field(data.get("reaction"))
            if not isinstance(reaction, dict):
                return None
            me_id = (self._me or {}).get("id", "")
            if str(reaction.get("user_id") or "") != me_id:
                return None

            post_id = str(reaction.get("post_id") or "")
            if not post_id:
                return None

            removed = event_type == "reaction_removed"
            emoji_name = str(reaction.get("emoji_name") or "").strip().strip(":").lower()
            if not emoji_name:
                return None
            if not removed:
                rules = self.settings_store.load().emoji_rules
                if not any(r.emoji.strip().strip(":").lower() == emoji_name for r in rules):
                    return None

            post: dict[str, Any] | None = self._recent_posts.get(post_id)
            channel: dict[str, Any] | None = None
            sender: dict[str, Any] | None = None

            if not removed:
                if post is None:
                    client = self._ensure_client()
                    try:
                        post = await client.get_post(post_id)
                    except AuthError:
                        raise
                    except MattermostError:
                        return None
                    if post:
                        self._cache_post(post)
                if post:
                    channel = await self._get_channel(str(post.get("channel_id") or ""))
                    sender = await self._get_sender(str(post.get("user_id") or ""))

            updated = engine.process_reaction(
                reaction,
                post,
                channel,
                sender,
                removed=removed,
            )
            if updated is not None:
                self._emit_change(
                    {
                        "type": "refresh",
                        "reason": event_type,
                        "unit_key": updated["unit_key"],
                        "sync": self.status(),
                    }
                )
            return updated

        return None

    def _ws_connect_kwargs(self, ws_url: str) -> dict[str, Any]:
        headers = {"Authorization": f"Bearer {self.env.mm_token}"}
        kwargs: dict[str, Any] = {}

        try:
            params = inspect.signature(self._ws_connect).parameters
        except (TypeError, ValueError):
            params = {}

        if "additional_headers" in params or not params:
            kwargs["additional_headers"] = headers
        elif "extra_headers" in params:
            kwargs["extra_headers"] = headers
        else:
            kwargs["additional_headers"] = headers

        if ws_url.startswith("wss://") and not self.env.verify_ssl:
            ctx = ssl.create_default_context()
            ctx.check_hostname = False
            ctx.verify_mode = ssl.CERT_NONE
            kwargs["ssl"] = ctx

        return kwargs

    async def _run_live_loop(self) -> None:
        backoff = 1.0

        # Initial bootstrap + REST catch-up before opening WebSocket stream.
        initial = await self.sync_now()
        if self._state == "auth_error":
            return
        if not initial.get("ok"):
            self._needs_initial_sync = True
            self._state = "reconnecting"
            self._emit_change({"type": "status", "sync": self.status()})

        while self._running:
            ws_url = _build_ws_url(
                self.env.mm_url,
                connection_id=self._ws_connection_id,
                sequence_number=self._ws_expected_seq,
            )
            try:
                async with self._ws_connect(ws_url, **self._ws_connect_kwargs(ws_url)) as ws:
                    backoff = 1.0
                    async for raw_msg in ws:
                        if not self._running:
                            return
                        if isinstance(raw_msg, bytes):
                            raw_msg = raw_msg.decode("utf-8", errors="replace")
                        try:
                            frame = json.loads(raw_msg)
                        except json.JSONDecodeError:
                            continue
                        await self.handle_ws_event(frame)
            except asyncio.CancelledError:
                raise
            except Exception as exc:  # noqa: BLE001 — reconnect loop handles arbitrary WS/network errors
                if _is_ws_auth_error(exc):
                    self._state = "auth_error"
                    self._error = str(exc)
                    self._emit_change({"type": "status", "sync": self.status()})
                    return

                if not self._running:
                    return
                self._state = "reconnecting"
                self._error = str(exc)
                self._emit_change({"type": "status", "sync": self.status()})
                await self._sleep(backoff)
                backoff = min(_MAX_WS_BACKOFF_SECONDS, backoff * 2.0)
                continue

            if not self._running:
                return
            self._state = "reconnecting"
            self._emit_change({"type": "status", "sync": self.status()})
            await self._sleep(backoff)
            backoff = min(_MAX_WS_BACKOFF_SECONDS, backoff * 2.0)
