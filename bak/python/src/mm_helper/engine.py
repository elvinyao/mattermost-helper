from __future__ import annotations

import re
import time
from typing import Any
from urllib.parse import urlparse

from mm_helper.db import STATES, Database
from mm_helper.settings import EmojiRule, SettingsStore

_FENCED_CODE_RE = re.compile(r"```.*?```|~~~.*?~~~", re.DOTALL)
_INLINE_CODE_RE = re.compile(r"`[^`\n]+`")
_QUOTE_LINE_RE = re.compile(r"(?m)^\s*>.*$")
_BROADCAST_RE = re.compile(
    r"(?<![A-Za-z0-9._-])@(?:all|channel|here)(?![A-Za-z0-9_-]|\.[A-Za-z0-9_-])",
    re.IGNORECASE,
)
_POLITE_EDGE_PUNCT = " \t\r\n.,!?;:~'\"()[]{}<>。，！？；：～、（）【】《》「」『』-"
_POLITE_INNER_PUNCT_RE = re.compile(r"[\s.,!?;:~'\"()\[\]{}<>。，！？；：～、（）【】《》「」『』\-/]+")


def _now_ms() -> int:
    return int(time.time() * 1000)


def _is_truthy(val: Any) -> bool:
    if isinstance(val, bool):
        return val
    if isinstance(val, str):
        return val.strip().lower() in ("true", "1", "yes")
    return bool(val)


def _make_preview(text: str, limit: int = 240) -> str:
    collapsed = " ".join((text or "").split())
    if len(collapsed) <= limit:
        return collapsed
    return collapsed[: limit - 1].rstrip() + "…"


def _sender_display_name(sender: dict[str, Any] | None, fallback_id: str = "") -> str:
    if not sender:
        return fallback_id
    display = (sender.get("display_name") or "").strip()
    if display:
        return display
    full = f"{sender.get('first_name', '')} {sender.get('last_name', '')}".strip()
    if full:
        return full
    nickname = (sender.get("nickname") or "").strip()
    if nickname:
        return nickname
    username = (sender.get("username") or "").strip()
    if username:
        return username
    return str(sender.get("id") or fallback_id)


def strip_code_and_quotes(text: str) -> str:
    """Remove fenced code blocks, inline code, and markdown quote lines before regex matching."""
    if not text:
        return ""
    cleaned = _FENCED_CODE_RE.sub(" ", text)
    cleaned = _INLINE_CODE_RE.sub(" ", cleaned)
    cleaned = _QUOTE_LINE_RE.sub(" ", cleaned)
    return cleaned


def build_deep_links(
    mm_url: str,
    post_id: str,
    channel_type: str = "",
    team_name: str = "",
) -> tuple[str, str]:
    """Build (web_url, desktop_url) permalinks for a Mattermost post."""
    raw = (mm_url or "").strip().rstrip("/")
    parsed = urlparse(raw)
    if parsed.netloc:
        scheme = parsed.scheme or "https"
        host_and_path = f"{parsed.netloc}{parsed.path}".rstrip("/")
    else:
        scheme = "https"
        host_and_path = raw.lstrip("/")

    if channel_type in ("D", "G") or not team_name:
        path = f"/_redirect/pl/{post_id}"
    else:
        path = f"/{team_name.strip('/')}/pl/{post_id}"

    web_url = f"{scheme}://{host_and_path}{path}"
    desktop_url = f"mattermost://{host_and_path}{path}"
    return web_url, desktop_url


def unit_key_for_post(post: dict[str, Any], channel_type: str = "", channel_id: str = "") -> str:
    """Derive deterministic conversation unit key so replies fold into a single card."""
    root_id = (post.get("root_id") or "").strip()
    if root_id:
        return f"thread:{root_id}"
    cid = (post.get("channel_id") or channel_id or "").strip()
    if channel_type in ("D", "G"):
        return f"dm:{cid}"
    return f"thread:{post['id']}"


def _is_polite_closing(text: str, polite_closings: list[str]) -> bool:
    """Return True if text is a short polite acknowledgement with no question mark."""
    if not text or "?" in text or "？" in text:
        return False

    polite_set = {
        p.strip(_POLITE_EDGE_PUNCT).lower()
        for p in polite_closings
        if p and p.strip(_POLITE_EDGE_PUNCT)
    }
    if not polite_set:
        return False

    norm = text.strip(_POLITE_EDGE_PUNCT).lower()
    norm = re.sub(r"\s+", " ", norm)
    if not norm:
        return False
    if norm in polite_set:
        return True

    if len(norm) <= 12:
        # Check if composed strictly of configured polite phrases + punctuation/spaces.
        remaining = norm
        for phrase in sorted(polite_set, key=len, reverse=True):
            remaining = remaining.replace(phrase, " ")
        remaining = _POLITE_INNER_PUNCT_RE.sub("", remaining)
        if not remaining:
            return True

    return False


def _matches_keyword(cleaned_text: str, keyword: str) -> bool:
    kw = keyword.strip()
    if not kw:
        return False
    escaped = re.escape(kw)
    if kw.startswith("@"):
        pattern = rf"(?<![A-Za-z0-9._-]){escaped}(?![A-Za-z0-9_-]|\.[A-Za-z0-9_-])"
        return bool(re.search(pattern, cleaned_text, re.IGNORECASE))
    if kw.isascii() and re.fullmatch(r"[A-Za-z0-9_.\-]+", kw):
        pattern = rf"(?<![A-Za-z0-9_]){escaped}(?![A-Za-z0-9_])"
        return bool(re.search(pattern, cleaned_text, re.IGNORECASE))
    return kw.lower() in cleaned_text.lower()


class ActionEngine:
    """Pure, deterministic Mattermost detection and action-inbox state machine."""

    def __init__(
        self,
        db: Database,
        settings_store: SettingsStore,
        mm_url: str,
        me_user_id: str,
        me_username: str,
        me_first_name: str = "",
    ) -> None:
        self.db = db
        self.settings_store = settings_store
        self.mm_url = (mm_url or "").strip().rstrip("/")
        self.me_user_id = me_user_id
        self.me_username = (me_username or "").strip()
        self.me_first_name = (me_first_name or "").strip()

        self._mention_re: re.Pattern[str] | None = (
            re.compile(
                rf"(?<![A-Za-z0-9._-])@{re.escape(self.me_username)}"
                r"(?![A-Za-z0-9_-]|\.[A-Za-z0-9_-])",
                re.IGNORECASE,
            )
            if self.me_username
            else None
        )

    def _matches_direct_mention(self, cleaned_text: str, keywords: list[str]) -> bool:
        if self._mention_re and self._mention_re.search(cleaned_text):
            return True
        if self.me_first_name and _matches_keyword(cleaned_text, self.me_first_name):
            return True
        for kw in keywords:
            if _matches_keyword(cleaned_text, kw):
                return True
        return False

    def _is_self_dm(self, channel_type: str, channel_name: str) -> bool:
        return channel_type == "D" and channel_name == f"{self.me_user_id}__{self.me_user_id}"

    def _display_channel_name(
        self,
        channel: dict[str, Any],
        sender: dict[str, Any] | None,
    ) -> str:
        ch_type = channel.get("type", "")
        display = (channel.get("display_name") or "").strip()
        name = (channel.get("name") or "").strip()
        if ch_type == "D":
            if display:
                return display
            if sender:
                return (sender.get("username") or _sender_display_name(sender)).strip()
            return name
        return display or name or str(channel.get("id") or "")

    def process_post(
        self,
        post: dict[str, Any],
        channel: dict[str, Any],
        sender: dict[str, Any],
        mentions: list[str] | None = None,
        is_edit: bool = False,
    ) -> dict[str, Any] | None:
        # Ignore system messages and deleted posts.
        if post.get("type", "") != "":
            return None
        if int(post.get("delete_at") or 0) > 0:
            return None

        post_id = str(post.get("id") or "")
        if not post_id:
            return None

        root_id = str(post.get("root_id") or "")
        user_id = str(post.get("user_id") or "")
        create_at = int(post.get("create_at") or _now_ms())
        text = str(post.get("message") or "")

        channel_id = str(post.get("channel_id") or channel.get("id") or "")
        channel_type = str(channel.get("type") or "")
        channel_name_raw = str(channel.get("name") or "")
        channel_display_raw = str(channel.get("display_name") or "")
        team_name = str(channel.get("team_name") or "")

        # Self-DM is never an incoming trigger.
        if self._is_self_dm(channel_type, channel_name_raw):
            return None

        unit_key = unit_key_for_post(post, channel_type=channel_type, channel_id=channel_id)
        sender_display = _sender_display_name(sender, fallback_id=user_id)

        # Branch A: My own message -> track thread + auto-resolve reply (never close a Task).
        if user_id == self.me_user_id:
            tracked_root = root_id or post_id
            self.db.touch_tracked_thread(tracked_root, channel_id, my_last_post_at=create_at)

            existing = self.db.get_item(unit_key)
            if existing is None:
                return None

            self.db.add_message(
                unit_key=unit_key,
                post_id=post_id,
                sender_id=user_id,
                sender_name=sender_display or self.me_username,
                text=text,
                create_at=create_at,
                is_me=True,
            )

            if create_at < int(existing["last_activity_at"]):
                return None

            last_activity = max(int(existing["last_activity_at"]), create_at)
            if existing["state"] == "reply":
                return self.db.update_item(
                    unit_key,
                    state="done",
                    needs_reply=0,
                    unread_count=0,
                    last_activity_at=last_activity,
                )
            if existing["state"] == "task":
                if int(existing.get("needs_reply") or 0) != 0:
                    return self.db.update_item(
                        unit_key,
                        needs_reply=0,
                        unread_count=0,
                        last_activity_at=last_activity,
                    )
                return None
            return None

        # Branch B: Incoming message from someone else.
        settings = self.settings_store.load()
        sender_username = str(sender.get("username") or "")

        vip_users = {u.lstrip("@").lower() for u in settings.vip_users if u.strip()}
        vip_channels = {c.lstrip("#").lower() for c in settings.vip_channels if c.strip()}
        muted_channels = {c.lstrip("#").lower() for c in settings.muted_channels if c.strip()}

        is_vip_sender = (
            sender_username.lower() in vip_users or user_id.lower() in vip_users
        )
        channel_tokens = {
            t.lower()
            for t in (channel_id, channel_name_raw, channel_display_raw)
            if t
        }
        is_vip_channel = bool(channel_tokens & vip_channels)
        is_muted_channel = bool(channel_tokens & muted_channels)

        cleaned = strip_code_and_quotes(text)
        has_broadcast = bool(_BROADCAST_RE.search(cleaned))
        raw_had_broadcast = bool(_BROADCAST_RE.search(text))
        has_direct_text_mention = self._matches_direct_mention(cleaned, settings.keywords)
        raw_had_direct_mention = self._matches_direct_mention(text, settings.keywords)
        in_server_mentions = bool(mentions and self.me_user_id in mentions)
        # Mattermost WS `mentions` includes all channel members on @all/@channel/@here and
        # may also fire on tokens inside code/quotes. Only trust server `mentions` as a direct
        # mention when neither a broadcast token nor a stripped code/quote mention caused it.
        is_direct_mention = has_direct_text_mention or (
            in_server_mentions
            and not has_broadcast
            and not raw_had_broadcast
            and not raw_had_direct_mention
        )

        props = post.get("props") if isinstance(post.get("props"), dict) else {}
        is_bot = (
            _is_truthy(props.get("from_bot"))
            or _is_truthy(props.get("from_webhook"))
            or _is_truthy(sender.get("is_bot"))
        )
        if is_bot and settings.ignore_bots and not is_direct_mention and not is_vip_channel:
            return None

        if is_muted_channel and not is_direct_mention:
            return None

        existing = self.db.get_item(unit_key)
        trigger_kind: str | None = None
        desired_state: str | None = None

        # Priority 1: Direct Message / Group Message.
        if channel_type in ("D", "G"):
            trigger_kind = "dm" if channel_type == "D" else "gm"
            desired_state = "reply"
        # Priority 2: Direct @mention / keyword (also works on post_edited).
        elif is_direct_mention:
            trigger_kind = "mention"
            desired_state = "reply"
        # Priority 3: Tracked thread reply after my last post.
        elif root_id:
            tracked = self.db.get_tracked_thread(root_id)
            if tracked is not None and create_at > int(tracked.get("my_last_post_at") or 0):
                self.db.touch_tracked_thread(root_id, channel_id, last_other_reply_at=create_at)
                if _is_polite_closing(text, settings.polite_closings) and (
                    existing is None or existing["state"] != "reply"
                ):
                    if existing is not None:
                        self.db.add_message(
                            unit_key=unit_key,
                            post_id=post_id,
                            sender_id=user_id,
                            sender_name=sender_display,
                            text=text,
                            create_at=create_at,
                            is_me=False,
                        )
                    return None
                trigger_kind = "thread"
                desired_state = "reply"

        # Priority 4: Channel broadcast (@all / @channel / @here).
        if trigger_kind is None and has_broadcast:
            trigger_kind = "broadcast"
            if is_vip_sender or is_vip_channel:
                desired_state = "reply"
            else:
                desired_state = "fyi"

        if trigger_kind is None or desired_state is None:
            return None

        # Idempotent replay & out-of-order guard for non-edit posts on an existing item.
        if existing is not None and not is_edit:
            if existing.get("latest_post_id") == post_id:
                self.db.add_message(
                    unit_key=unit_key,
                    post_id=post_id,
                    sender_id=user_id,
                    sender_name=sender_display,
                    text=text,
                    create_at=create_at,
                    is_me=False,
                )
                return None
            if create_at < int(existing["last_activity_at"]):
                self.db.add_message(
                    unit_key=unit_key,
                    post_id=post_id,
                    sender_id=user_id,
                    sender_name=sender_display,
                    text=text,
                    create_at=create_at,
                    is_me=False,
                )
                return None

        priority = "high" if (is_vip_sender or is_vip_channel) else "normal"
        if existing and existing.get("priority") == "high":
            priority = "high"

        web_url, desktop_url = build_deep_links(
            self.mm_url,
            post_id=post_id,
            channel_type=channel_type,
            team_name=team_name,
        )
        display_channel = self._display_channel_name(channel, sender)
        preview = _make_preview(text)

        if existing is None:
            new_state = desired_state
            needs_reply = 1 if desired_state == "reply" else 0
            unread_count = 1
            trigger_at = create_at
            last_activity_at = create_at
            prev_state = new_state
            waiting_overdue = 0
            snooze_until = None
            waiting_since = None
            final_trigger_kind = trigger_kind
            title = ""
            note = ""
            tag = ""
        else:
            title = existing.get("title", "")
            note = existing.get("note", "")
            tag = existing.get("tag", "")
            prev_state = existing.get("prev_state") or "reply"
            snooze_until = existing.get("snooze_until")
            waiting_since = existing.get("waiting_since")
            waiting_overdue = int(existing.get("waiting_overdue") or 0)
            final_trigger_kind = (
                existing["trigger_kind"]
                if existing["state"] == "task"
                else trigger_kind
            )

            if desired_state == "reply":
                if existing["state"] == "task":
                    new_state = "task"
                    needs_reply = 1
                else:
                    new_state = "reply"
                    needs_reply = 1
                    waiting_overdue = 0
                    snooze_until = None
                    waiting_since = None
            else:
                # Never downgrade reply/task/waiting/snoozed to fyi.
                if existing["state"] in ("reply", "task", "waiting", "snoozed"):
                    new_state = existing["state"]
                    needs_reply = int(existing.get("needs_reply") or 0)
                else:
                    new_state = "fyi"
                    needs_reply = 0

            if is_edit and existing.get("latest_post_id") == post_id:
                unread_count = max(1, int(existing.get("unread_count") or 1))
            elif existing["state"] == "done":
                unread_count = 1
            else:
                unread_count = int(existing.get("unread_count") or 0) + 1

            # Refresh trigger_at when reopening or when needs_reply flips from 0 -> 1.
            if desired_state == "reply" and (
                existing["state"] in ("done", "waiting", "snoozed", "fyi")
                or int(existing.get("needs_reply") or 0) == 0
            ):
                trigger_at = create_at
            else:
                trigger_at = int(existing["trigger_at"])
            last_activity_at = max(int(existing["last_activity_at"]), create_at)

        item_payload: dict[str, Any] = {
            "unit_key": unit_key,
            "state": new_state,
            "prev_state": prev_state,
            "needs_reply": needs_reply,
            "waiting_overdue": waiting_overdue,
            "priority": priority,
            "tag": tag,
            "title": title,
            "note": note,
            "trigger_kind": final_trigger_kind,
            "channel_id": channel_id,
            "channel_name": display_channel,
            "channel_type": channel_type,
            "team_name": team_name,
            "root_id": root_id,
            "latest_post_id": post_id,
            "sender_id": user_id,
            "sender_name": sender_display,
            "preview": preview,
            "unread_count": unread_count,
            "trigger_at": trigger_at,
            "last_activity_at": last_activity_at,
            "snooze_until": snooze_until,
            "waiting_since": waiting_since,
            "desktop_url": desktop_url,
            "web_url": web_url,
        }
        saved = self.db.upsert_item(item_payload)
        self.db.add_message(
            unit_key=unit_key,
            post_id=post_id,
            sender_id=user_id,
            sender_name=sender_display,
            text=text,
            create_at=create_at,
            is_me=False,
        )
        return saved

    def process_reaction(
        self,
        reaction: dict[str, Any],
        post: dict[str, Any] | None,
        channel: dict[str, Any] | None,
        sender: dict[str, Any] | None,
        removed: bool = False,
        *,
        now_ms: int | None = None,
    ) -> dict[str, Any] | None:
        if removed:
            return None
        if str(reaction.get("user_id") or "") != self.me_user_id:
            return None

        emoji_name = str(reaction.get("emoji_name") or "").strip().strip(":").lower()
        if not emoji_name:
            return None

        settings = self.settings_store.load()
        rule: EmojiRule | None = None
        for candidate in settings.emoji_rules:
            if candidate.emoji.strip().strip(":").lower() == emoji_name:
                rule = candidate
                break
        if rule is None:
            return None

        now = int(now_ms) if now_ms is not None else _now_ms()
        channel_dict = channel or {}
        channel_type = str(channel_dict.get("type") or "")

        if post is not None:
            post_id = str(post.get("id") or reaction.get("post_id") or "")
            channel_id = str(post.get("channel_id") or channel_dict.get("id") or "")
            unit_key = unit_key_for_post(post, channel_type=channel_type, channel_id=channel_id)
            existing = self.db.get_item(unit_key)
        else:
            post_id = str(reaction.get("post_id") or "")
            if not post_id:
                return None
            existing = self.db.get_item(f"thread:{post_id}")
            if existing is None:
                return None
            unit_key = existing["unit_key"]
            channel_id = existing.get("channel_id", "")
            channel_type = existing.get("channel_type", "")

        if existing is None:
            assert post is not None
            create_at = int(post.get("create_at") or now)
            root_id = str(post.get("root_id") or "")
            post_user_id = str(post.get("user_id") or "")
            team_name = str(channel_dict.get("team_name") or "")
            text = str(post.get("message") or "")
            sender_display = _sender_display_name(sender, fallback_id=post_user_id)
            web_url, desktop_url = build_deep_links(
                self.mm_url,
                post_id=post_id,
                channel_type=channel_type,
                team_name=team_name,
            )
            base: dict[str, Any] = {
                "unit_key": unit_key,
                "state": "reply",
                "prev_state": "reply",
                "needs_reply": 0,
                "waiting_overdue": 0,
                "priority": "normal",
                "tag": "",
                "title": "",
                "note": "",
                "trigger_kind": "emoji",
                "channel_id": channel_id,
                "channel_name": self._display_channel_name(channel_dict, sender),
                "channel_type": channel_type,
                "team_name": team_name,
                "root_id": root_id,
                "latest_post_id": post_id,
                "sender_id": post_user_id,
                "sender_name": sender_display,
                "preview": _make_preview(text),
                "unread_count": 1,
                "trigger_at": create_at,
                "last_activity_at": create_at,
                "snooze_until": None,
                "waiting_since": None,
                "desktop_url": desktop_url,
                "web_url": web_url,
            }
        else:
            base = dict(existing)

        action = rule.action
        if rule.tag:
            base["tag"] = rule.tag
        if rule.priority == "high":
            base["priority"] = "high"
        elif existing is None:
            base["priority"] = rule.priority

        if action == "task":
            base["state"] = "task"
            # Preserve needs_reply when upgrading an existing item to a task.
            base["needs_reply"] = int(existing.get("needs_reply") or 0) if existing else 0
            base["waiting_overdue"] = 0
            base["snooze_until"] = None
        elif action in ("done", "ignore"):
            base["state"] = "done"
            base["needs_reply"] = 0
            base["waiting_overdue"] = 0
            base["unread_count"] = 0
            base["snooze_until"] = None
        elif action == "waiting":
            base["state"] = "waiting"
            base["needs_reply"] = 0
            base["waiting_since"] = now
            base["waiting_overdue"] = 0
            base["snooze_until"] = None
        elif action == "snooze":
            if existing and existing["state"] != "snoozed":
                prev_state = existing["state"]
            elif existing:
                prev_state = existing.get("prev_state") or "reply"
            else:
                prev_state = "reply"
            snooze_hours = int(rule.snooze_hours or settings.default_snooze_hours)
            base["prev_state"] = prev_state
            base["state"] = "snoozed"
            base["snooze_until"] = now + snooze_hours * 3_600_000
            base["waiting_overdue"] = 0
        elif action == "reply":
            base["state"] = "reply"
            base["needs_reply"] = 1
            base["waiting_overdue"] = 0
            base["snooze_until"] = None
        elif action == "fyi":
            base["state"] = "fyi"
            base["needs_reply"] = 0
            base["waiting_overdue"] = 0
            base["snooze_until"] = None
        else:
            return None

        base["updated_at"] = now
        saved = self.db.upsert_item(base)

        if post is not None:
            post_user_id = str(post.get("user_id") or "")
            self.db.add_message(
                unit_key=unit_key,
                post_id=str(post.get("id") or post_id),
                sender_id=post_user_id,
                sender_name=_sender_display_name(sender, fallback_id=post_user_id),
                text=str(post.get("message") or ""),
                create_at=int(post.get("create_at") or now),
                is_me=(post_user_id == self.me_user_id),
            )

        return saved

    def run_maintenance_tick(self, now_ms: int) -> int:
        settings = self.settings_store.load()
        changed = 0

        due_snoozes = self.db.list_due_snoozes(now_ms)
        for item in due_snoozes:
            target = item.get("prev_state") or "reply"
            if target == "snoozed" or target not in STATES:
                target = "reply"
            updates: dict[str, Any] = {
                "state": target,
                "snooze_until": None,
                "updated_at": now_ms,
            }
            if target == "reply":
                updates["needs_reply"] = 1
            self.db.update_item(item["unit_key"], **updates)
            changed += 1

        waiting_cutoff = now_ms - int(settings.waiting_timeout_hours) * 3_600_000
        changed += self.db.mark_overdue_waiting(waiting_cutoff)

        fyi_cutoff = now_ms - int(settings.fyi_auto_archive_days) * 86_400_000
        changed += self.db.auto_archive_old_fyi(fyi_cutoff)

        return changed
