from __future__ import annotations

import asyncio
import inspect
import json
import time
from contextlib import asynccontextmanager
from pathlib import Path
from typing import TYPE_CHECKING, Annotated, Any

from fastapi import Body, FastAPI, HTTPException, Query, Request
from fastapi.responses import FileResponse, StreamingResponse
from fastapi.staticfiles import StaticFiles
from pydantic import BaseModel, field_validator
from starlette.datastructures import MutableHeaders
from starlette.types import ASGIApp, Message, Receive, Scope, Send

from mm_helper.db import STATES, Database
from mm_helper.settings import (
    VALID_EMOJI_ACTIONS,
    VALID_PRIORITIES,
    EnvConfig,
    SettingsStore,
    UserSettings,
    load_env,
)

if TYPE_CHECKING:
    from mm_helper.sync import SyncManager

STATIC_DIR = Path(__file__).resolve().parent / "static"

CSP_HEADER = (
    "default-src 'self'; "
    "script-src 'self'; "
    "style-src 'self'; "
    "img-src 'self' data:; "
    "connect-src 'self'; "
    "base-uri 'none'; "
    "form-action 'self'; "
    "frame-ancestors 'none'"
)

_SECURITY_HEADERS: tuple[tuple[str, str], ...] = (
    ("X-Content-Type-Options", "nosniff"),
    ("Referrer-Policy", "no-referrer"),
    ("X-Frame-Options", "DENY"),
    ("Content-Security-Policy", CSP_HEADER),
)


class SecurityHeadersMiddleware:
    """Pure ASGI middleware so SSE streams flush without BaseHTTPMiddleware buffering."""

    def __init__(self, app: ASGIApp) -> None:
        self.app = app

    async def __call__(self, scope: Scope, receive: Receive, send: Send) -> None:
        if scope["type"] != "http":
            await self.app(scope, receive, send)
            return

        async def send_with_headers(message: Message) -> None:
            if message["type"] == "http.response.start":
                headers = MutableHeaders(scope=message)
                for key, value in _SECURITY_HEADERS:
                    headers.setdefault(key, value)
            await send(message)

        await self.app(scope, receive, send_with_headers)


def _enqueue(queue: asyncio.Queue[dict[str, Any] | None], event: dict[str, Any] | None) -> None:
    try:
        queue.put_nowait(event)
    except asyncio.QueueFull:
        try:
            queue.get_nowait()
            queue.put_nowait(event)
        except (asyncio.QueueEmpty, asyncio.QueueFull):
            pass


class EventBroadcaster:
    """In-memory pub/sub for SSE clients."""

    def __init__(self) -> None:
        self._subscribers: dict[asyncio.Queue[dict[str, Any] | None], asyncio.AbstractEventLoop] = {}

    def subscribe(self) -> asyncio.Queue[dict[str, Any] | None]:
        loop = asyncio.get_running_loop()
        queue: asyncio.Queue[dict[str, Any] | None] = asyncio.Queue(maxsize=64)
        self._subscribers[queue] = loop
        return queue

    def unsubscribe(self, queue: asyncio.Queue[dict[str, Any] | None]) -> None:
        self._subscribers.pop(queue, None)

    def publish(self, event: dict[str, Any]) -> None:
        for queue, loop in list(self._subscribers.items()):
            if loop.is_closed():
                self._subscribers.pop(queue, None)
                continue
            try:
                running = asyncio.get_running_loop()
            except RuntimeError:
                running = None
            if running is loop:
                _enqueue(queue, event)
            else:
                loop.call_soon_threadsafe(_enqueue, queue, event)

    def close(self) -> None:
        for queue, loop in list(self._subscribers.items()):
            if not loop.is_closed():
                loop.call_soon_threadsafe(_enqueue, queue, None)
        self._subscribers.clear()


class ItemPatch(BaseModel):
    state: str | None = None
    title: str | None = None
    note: str | None = None
    priority: str | None = None
    tag: str | None = None
    snooze_hours: float | None = None
    needs_reply: bool | None = None

    @field_validator("snooze_hours", mode="before")
    @classmethod
    def _reject_bool_snooze(cls, value: Any) -> Any:
        if isinstance(value, bool):
            raise ValueError("snooze_hours must be a number")
        return value


async def _maybe_await(value: Any) -> Any:
    if inspect.isawaitable(value):
        return await value
    return value


def _validate_settings(settings: UserSettings) -> None:
    if settings.waiting_timeout_hours < 1 or settings.waiting_timeout_hours > 24 * 90:
        raise ValueError("waiting_timeout_hours must be between 1 and 2160")
    if settings.fyi_auto_archive_days < 1 or settings.fyi_auto_archive_days > 365:
        raise ValueError("fyi_auto_archive_days must be between 1 and 365")
    if settings.default_snooze_hours < 1 or settings.default_snooze_hours > 24 * 30:
        raise ValueError("default_snooze_hours must be between 1 and 720")
    for rule in settings.emoji_rules:
        if not rule.emoji or not rule.emoji.strip():
            raise ValueError("emoji name must not be empty")
        if rule.action not in VALID_EMOJI_ACTIONS:
            raise ValueError(f"invalid emoji action: {rule.action}")
        if rule.priority not in VALID_PRIORITIES:
            raise ValueError(f"invalid priority: {rule.priority}")
        if rule.snooze_hours < 1 or rule.snooze_hours > 24 * 30:
            raise ValueError("emoji rule snooze_hours must be between 1 and 720")


def create_app(
    env: EnvConfig | None = None,
    db: Database | None = None,
    settings_store: SettingsStore | None = None,
    sync_manager: SyncManager | None = None,
    *,
    sse_keepalive_seconds: float = 20.0,
) -> FastAPI:
    resolved_env = env or load_env()
    owns_db = db is None
    if db is None:
        resolved_env.data_dir.mkdir(parents=True, exist_ok=True)
        resolved_db = Database(resolved_env.data_dir / "mm_helper.db")
    else:
        resolved_db = db

    resolved_settings = settings_store or SettingsStore(resolved_env.data_dir)
    broadcaster = EventBroadcaster()
    if sync_manager is None:
        from mm_helper.sync import SyncManager

        resolved_sync: Any = SyncManager(
            env=resolved_env,
            db=resolved_db,
            settings_store=resolved_settings,
            on_change=broadcaster.publish,
        )
    else:
        resolved_sync = sync_manager

    @asynccontextmanager
    async def lifespan(_app: FastAPI):
        resolved_db.init()
        resolved_settings.load()
        await _maybe_await(resolved_sync.start())
        try:
            yield
        finally:
            broadcaster.close()
            await _maybe_await(resolved_sync.stop())
            if owns_db:
                resolved_db.close()

    app = FastAPI(title="mattermost-helper", docs_url=None, redoc_url=None, openapi_url=None, lifespan=lifespan)
    app.state.env = resolved_env
    app.state.db = resolved_db
    app.state.settings_store = resolved_settings
    app.state.sync_manager = resolved_sync
    app.state.broadcaster = broadcaster

    app.add_middleware(SecurityHeadersMiddleware)

    if STATIC_DIR.exists():
        app.mount("/static", StaticFiles(directory=str(STATIC_DIR)), name="static")

    @app.get("/", include_in_schema=False)
    async def index() -> FileResponse:
        return FileResponse(STATIC_DIR / "index.html", media_type="text/html; charset=utf-8")

    @app.get("/api/health")
    async def health() -> dict[str, Any]:
        return {"ok": True, "sync": resolved_sync.status()}

    @app.get("/api/items")
    async def list_items(
        state: str | None = Query(default=None),
        q: str | None = Query(default=None),
    ) -> dict[str, Any]:
        clean_state = state.strip() if state else None
        if clean_state is not None and clean_state not in STATES:
            raise HTTPException(status_code=400, detail=f"Invalid state: {clean_state}")
        clean_query = q.strip() if q and q.strip() else None
        return {
            "items": resolved_db.list_items(state=clean_state, query=clean_query),
            "counts": resolved_db.counts_by_state(),
            "sync": resolved_sync.status(),
        }

    @app.post("/api/items/bulk-clear-fyi")
    async def bulk_clear_fyi() -> dict[str, Any]:
        fyi_items = resolved_db.list_items(state="fyi")
        for item in fyi_items:
            resolved_db.update_item(
                item["unit_key"],
                state="done",
                needs_reply=0,
                unread_count=0,
                waiting_overdue=0,
                snooze_until=None,
            )
        cleared = len(fyi_items)
        if cleared:
            broadcaster.publish({"type": "refresh", "reason": "bulk_clear_fyi"})
        return {"cleared": cleared, "counts": resolved_db.counts_by_state()}

    @app.get("/api/items/{unit_key:path}")
    async def get_item(unit_key: str) -> dict[str, Any]:
        item = resolved_db.get_item(unit_key)
        if item is None:
            raise HTTPException(status_code=404, detail="Item not found")
        return {"item": item, "messages": resolved_db.list_messages(unit_key)}

    @app.patch("/api/items/{unit_key:path}")
    async def patch_item(unit_key: str, payload: ItemPatch) -> dict[str, Any]:
        existing = resolved_db.get_item(unit_key)
        if existing is None:
            raise HTTPException(status_code=404, detail="Item not found")

        now_ms = int(time.time() * 1000)
        updates: dict[str, Any] = {}

        if payload.snooze_hours is not None:
            if isinstance(payload.snooze_hours, bool) or payload.snooze_hours <= 0 or payload.snooze_hours > 8760:
                raise HTTPException(status_code=400, detail="snooze_hours must be between 0 and 8760")
            prev = existing["state"] if existing["state"] != "snoozed" else (existing.get("prev_state") or "reply")
            updates["prev_state"] = prev
            updates["state"] = "snoozed"
            updates["snooze_until"] = now_ms + int(payload.snooze_hours * 3_600_000)
            updates["waiting_since"] = None
            updates["waiting_overdue"] = 0
        elif payload.state is not None:
            if payload.state not in STATES:
                raise HTTPException(status_code=400, detail=f"Invalid state: {payload.state}")
            updates["state"] = payload.state
            if payload.state == "snoozed":
                default_hours = max(1, resolved_settings.load().default_snooze_hours)
                prev = existing["state"] if existing["state"] != "snoozed" else (existing.get("prev_state") or "reply")
                updates["prev_state"] = prev
                updates["snooze_until"] = now_ms + default_hours * 3_600_000
                updates["waiting_since"] = None
                updates["waiting_overdue"] = 0
            else:
                updates["snooze_until"] = None
                updates["waiting_overdue"] = 0
                if payload.state == "waiting":
                    updates["waiting_since"] = now_ms
                    updates["needs_reply"] = 0
                else:
                    updates["waiting_since"] = None
                    if payload.state == "done":
                        updates["needs_reply"] = 0
                        updates["unread_count"] = 0
                    elif payload.state == "reply":
                        updates["needs_reply"] = 1
                    elif payload.state == "fyi":
                        updates["needs_reply"] = 0

        if payload.needs_reply is not None:
            updates["needs_reply"] = 1 if payload.needs_reply else 0

        if payload.title is not None:
            updates["title"] = payload.title.strip()[:300]

        if payload.note is not None:
            updates["note"] = payload.note[:10000]

        if payload.priority is not None:
            if payload.priority not in VALID_PRIORITIES:
                raise HTTPException(status_code=400, detail=f"Invalid priority: {payload.priority}")
            updates["priority"] = payload.priority

        if payload.tag is not None:
            updates["tag"] = payload.tag.strip()[:64]

        updated = resolved_db.update_item(unit_key, **updates) if updates else existing
        broadcaster.publish({"type": "refresh", "reason": "item_updated", "unit_key": unit_key})
        return {"item": updated, "counts": resolved_db.counts_by_state()}

    @app.post("/api/sync")
    async def trigger_sync() -> dict[str, Any]:
        result = await _maybe_await(resolved_sync.sync_now())
        status = resolved_sync.status()
        broadcaster.publish({"type": "refresh", "reason": "manual_sync", "sync": status})
        return {"ok": True, "result": result, "sync": status}

    @app.get("/api/settings")
    async def get_settings() -> dict[str, Any]:
        return resolved_settings.load().to_dict()

    @app.put("/api/settings")
    async def put_settings(body: Annotated[dict[str, Any], Body()]) -> dict[str, Any]:
        try:
            parsed = UserSettings.from_dict(body)
            _validate_settings(parsed)
        except (ValueError, TypeError, KeyError) as exc:
            raise HTTPException(status_code=400, detail=str(exc)) from exc
        saved = resolved_settings.save(parsed)
        broadcaster.publish({"type": "refresh", "reason": "settings_updated"})
        return saved.to_dict()

    @app.get("/api/events")
    async def events(request: Request) -> StreamingResponse:
        async def stream():
            queue = broadcaster.subscribe()
            try:
                initial = json.dumps({"type": "connected", "sync": resolved_sync.status()})
                yield f"data: {initial}\n\n"
                while True:
                    if await request.is_disconnected():
                        break
                    try:
                        event = await asyncio.wait_for(queue.get(), timeout=sse_keepalive_seconds)
                    except TimeoutError:
                        yield ": keepalive\n\n"
                        continue
                    if event is None:
                        break
                    yield f"data: {json.dumps(event)}\n\n"
            finally:
                broadcaster.unsubscribe(queue)

        return StreamingResponse(
            stream(),
            media_type="text/event-stream",
            headers={
                "Cache-Control": "no-cache",
                "Connection": "keep-alive",
                "X-Accel-Buffering": "no",
            },
        )

    return app
