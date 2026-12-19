from __future__ import annotations

import asyncio
import time
from collections.abc import Awaitable, Callable
from typing import Any, Self

import httpx


class MattermostError(Exception):
    """Base exception for Mattermost API errors."""

    def __init__(self, message: str, status_code: int | None = None) -> None:
        super().__init__(message)
        self.status_code = status_code


class AuthError(MattermostError):
    """Raised on HTTP 401/403 so callers can stop reconnect storms."""


class RateLimitError(MattermostError):
    """Raised when HTTP 429 retries are exhausted."""


_SINCE_CAP = 1000
_MAX_EXTRA_PAGES = 25
_MAX_BACKOFF_SECONDS = 30.0


def _parse_reset_delay(headers: httpx.Headers, now: float) -> float | None:
    """Compute seconds to wait from Retry-After or X-Ratelimit-Reset headers."""
    retry_after = headers.get("retry-after")
    if retry_after:
        try:
            return max(0.0, float(retry_after))
        except ValueError:
            pass

    reset_raw = headers.get("x-ratelimit-reset")
    if reset_raw:
        try:
            reset_val = float(reset_raw)
        except ValueError:
            return None
        # Mattermost may emit seconds-until-reset or a Unix timestamp.
        if reset_val > 1_000_000_000:
            return max(0.0, reset_val - now)
        return max(0.0, reset_val)
    return None


def _parse_int_header(headers: httpx.Headers, name: str) -> int | None:
    raw = headers.get(name)
    if raw is None:
        return None
    try:
        return int(raw)
    except ValueError:
        return None


def extract_sorted_posts(post_list: dict[str, Any]) -> list[dict[str, Any]]:
    """Return unique posts from a Mattermost PostList sorted oldest-first."""
    posts_map = post_list.get("posts") or {}
    if not isinstance(posts_map, dict):
        return []
    posts = [p for p in posts_map.values() if isinstance(p, dict)]
    posts.sort(key=lambda p: (int(p.get("create_at") or 0), str(p.get("id") or "")))
    return posts


class MattermostClient:
    """Minimal async Mattermost REST API v4 client with rate-limit handling."""

    def __init__(
        self,
        base_url: str,
        token: str,
        verify_ssl: bool = True,
        *,
        timeout: float = 20.0,
        max_retries: int = 3,
        max_backoff: float = _MAX_BACKOFF_SECONDS,
        since_cap: int = _SINCE_CAP,
        client: httpx.AsyncClient | None = None,
        sleep_fn: Callable[[float], Awaitable[None]] = asyncio.sleep,
    ) -> None:
        self.base_url = base_url.rstrip("/")
        self._token = token
        self.verify_ssl = verify_ssl
        self._max_retries = max_retries
        self._max_backoff = max_backoff
        self._since_cap = since_cap
        self._sleep = sleep_fn
        self._rate_limit_remaining: int | None = None
        self._rate_limit_reset_at: float = 0.0

        if client is not None:
            self._client = client
            self._owns_client = False
        else:
            self._client = httpx.AsyncClient(
                base_url=self.base_url,
                headers={
                    "Authorization": f"Bearer {token}",
                    "Accept": "application/json",
                },
                verify=verify_ssl,
                trust_env=True,
                timeout=timeout,
            )
            self._owns_client = True

    def __repr__(self) -> str:
        return f"MattermostClient(base_url={self.base_url!r}, verify_ssl={self.verify_ssl!r})"

    async def __aenter__(self) -> Self:
        return self

    async def __aexit__(self, *_exc: object) -> None:
        await self.close()

    async def close(self) -> None:
        if self._owns_client:
            await self._client.aclose()

    def _update_rate_limit_state(self, headers: httpx.Headers) -> None:
        remaining = _parse_int_header(headers, "x-ratelimit-remaining")
        if remaining is not None:
            self._rate_limit_remaining = remaining
        delay = _parse_reset_delay(headers, time.time())
        if remaining == 0 and delay is not None:
            self._rate_limit_reset_at = time.monotonic() + min(delay, self._max_backoff)
        elif remaining is not None and remaining > 0:
            self._rate_limit_reset_at = 0.0

    async def _respect_rate_limit_window(self) -> None:
        if self._rate_limit_remaining == 0 and self._rate_limit_reset_at > 0:
            wait_for = self._rate_limit_reset_at - time.monotonic()
            if wait_for > 0:
                await self._sleep(min(wait_for, self._max_backoff))
            self._rate_limit_reset_at = 0.0
            self._rate_limit_remaining = None

    async def _request(
        self,
        method: str,
        path: str,
        *,
        params: dict[str, Any] | None = None,
        json_body: dict[str, Any] | None = None,
    ) -> Any:
        url = path if path.startswith("/api/v4") else f"/api/v4{path}"
        headers = {"Authorization": f"Bearer {self._token}", "Accept": "application/json"}

        for attempt in range(self._max_retries + 1):
            await self._respect_rate_limit_window()
            try:
                response = await self._client.request(
                    method,
                    url,
                    params=params,
                    json=json_body,
                    headers=headers,
                )
            except httpx.HTTPError as exc:
                raise MattermostError(f"Request to {url} failed: {exc}") from exc

            self._update_rate_limit_state(response.headers)

            if response.status_code in (401, 403):
                detail = _extract_error_detail(response)
                raise AuthError(
                    f"Mattermost authentication failed ({response.status_code}): {detail}",
                    status_code=response.status_code,
                )

            if response.status_code == 429:
                if attempt >= self._max_retries:
                    raise RateLimitError(
                        f"Mattermost rate limit exceeded on {url} after {self._max_retries + 1} attempts",
                        status_code=429,
                    )
                header_delay = _parse_reset_delay(response.headers, time.time())
                exp_delay = min(self._max_backoff, float(2**attempt))
                wait_s = min(self._max_backoff, max(header_delay or 0.0, exp_delay))
                await self._sleep(wait_s)
                self._rate_limit_reset_at = 0.0
                self._rate_limit_remaining = None
                continue

            if response.status_code >= 400:
                detail = _extract_error_detail(response)
                raise MattermostError(
                    f"Mattermost API error {response.status_code} on {url}: {detail}",
                    status_code=response.status_code,
                )

            if response.status_code == 204 or not response.content:
                return None
            return response.json()

        raise RateLimitError(f"Mattermost rate limit exceeded on {url}", status_code=429)

    async def get_me(self) -> dict[str, Any]:
        data = await self._request("GET", "/users/me")
        return data if isinstance(data, dict) else {}

    async def get_teams(self) -> list[dict[str, Any]]:
        data = await self._request("GET", "/users/me/teams")
        return data if isinstance(data, list) else []

    async def get_channels(self, user_id: str = "me") -> list[dict[str, Any]]:
        data = await self._request("GET", f"/users/{user_id}/channels")
        return data if isinstance(data, list) else []

    async def get_team_channels(self, team_id: str) -> list[dict[str, Any]]:
        data = await self._request("GET", f"/users/me/teams/{team_id}/channels")
        return data if isinstance(data, list) else []

    async def get_channel(self, channel_id: str) -> dict[str, Any]:
        data = await self._request("GET", f"/channels/{channel_id}")
        return data if isinstance(data, dict) else {}

    async def get_user(self, user_id: str) -> dict[str, Any]:
        data = await self._request("GET", f"/users/{user_id}")
        return data if isinstance(data, dict) else {}

    async def get_channel_posts_after(
        self,
        channel_id: str,
        after_post_id: str,
        per_page: int = 200,
    ) -> dict[str, Any]:
        data = await self._request(
            "GET",
            f"/channels/{channel_id}/posts",
            params={"after": after_post_id, "per_page": per_page},
        )
        if not isinstance(data, dict):
            return {"order": [], "posts": {}}
        return {
            "order": list(data.get("order") or []),
            "posts": dict(data.get("posts") or {}),
        }

    async def get_channel_posts_since(
        self,
        channel_id: str,
        since_ms: int,
    ) -> dict[str, Any]:
        """Fetch posts updated since `since_ms`, paginating past Mattermost's 1000-post `since` cap."""
        data = await self._request(
            "GET",
            f"/channels/{channel_id}/posts",
            params={"since": int(since_ms)},
        )
        if not isinstance(data, dict):
            return {"order": [], "posts": {}}

        merged_posts: dict[str, dict[str, Any]] = dict(data.get("posts") or {})
        seen_order: list[str] = list(data.get("order") or [])
        seen_set = set(seen_order)

        # Mattermost caps `since` queries at 1000 posts and forbids combining `since` with `after`.
        # If we hit the cap, continue forward using `after=<newest_post_id>&per_page=200`.
        if len(merged_posts) >= self._since_cap:
            per_page = 200
            for _ in range(_MAX_EXTRA_PAGES):
                sorted_posts = extract_sorted_posts({"posts": merged_posts})
                if not sorted_posts:
                    break
                newest_id = sorted_posts[-1]["id"]
                page = await self.get_channel_posts_after(channel_id, newest_id, per_page=per_page)
                page_posts = page.get("posts") or {}
                new_count = 0
                for pid, post in page_posts.items():
                    if pid not in merged_posts:
                        merged_posts[pid] = post
                        new_count += 1
                    if pid not in seen_set:
                        seen_order.append(pid)
                        seen_set.add(pid)
                if new_count == 0 or len(page_posts) < per_page:
                    break

        return {"order": seen_order, "posts": merged_posts}

    async def get_post(self, post_id: str) -> dict[str, Any]:
        data = await self._request("GET", f"/posts/{post_id}")
        return data if isinstance(data, dict) else {}

    async def get_post_thread(self, post_id: str) -> dict[str, Any]:
        data = await self._request("GET", f"/posts/{post_id}/thread")
        if not isinstance(data, dict):
            return {"order": [], "posts": {}}
        return {
            "order": list(data.get("order") or []),
            "posts": dict(data.get("posts") or {}),
        }

    async def get_user_threads(
        self,
        team_id: str,
        since_ms: int | None = None,
    ) -> list[dict[str, Any]]:
        """Fetch CRT user threads; returns [] gracefully if CRT is disabled or unsupported."""
        params: dict[str, Any] = {"extended": "true"}
        if since_ms is not None:
            params["since"] = int(since_ms)
        try:
            data = await self._request(
                "GET",
                f"/users/me/teams/{team_id}/threads",
                params=params,
            )
        except AuthError:
            raise
        except MattermostError as exc:
            if exc.status_code in (400, 404, 501):
                return []
            raise

        if isinstance(data, dict):
            threads = data.get("threads")
            return threads if isinstance(threads, list) else []
        if isinstance(data, list):
            return data
        return []

    async def search_posts(self, team_id: str, terms: str) -> dict[str, Any]:
        data = await self._request(
            "POST",
            f"/teams/{team_id}/posts/search",
            json_body={"terms": terms, "is_or_search": False},
        )
        if not isinstance(data, dict):
            return {"order": [], "posts": {}}
        return {
            "order": list(data.get("order") or []),
            "posts": dict(data.get("posts") or {}),
        }

    async def get_post_reactions(self, post_id: str) -> list[dict[str, Any]]:
        data = await self._request("GET", f"/posts/{post_id}/reactions")
        return data if isinstance(data, list) else []


def _extract_error_detail(response: httpx.Response) -> str:
    try:
        payload = response.json()
        if isinstance(payload, dict) and payload.get("message"):
            return str(payload["message"])
    except ValueError:
        pass
    text = response.text.strip()
    return text[:200] if text else response.reason_phrase or "unknown error"
