from __future__ import annotations

import json
import os
import re
import tempfile
import threading
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any

VALID_EMOJI_ACTIONS: tuple[str, ...] = (
    "task",
    "done",
    "waiting",
    "snooze",
    "reply",
    "fyi",
    "ignore",
)
VALID_PRIORITIES: tuple[str, ...] = ("normal", "high")
DEFAULT_POLITE_CLOSINGS: tuple[str, ...] = (
    "ok",
    "okay",
    "thx",
    "thanks",
    "ty",
    "got it",
    "roger",
    "lgtm",
    "np",
    "好的",
    "收到",
    "谢谢",
    "感谢",
    "明白",
    "了解",
    "知道了",
    "没问题",
    "👍",
    "👌",
    "🙏",
)

_EMOJI_NAME_RE = re.compile(r"^[a-z0-9_+-]+$")


def _parse_bool(value: str | None, default: bool) -> bool:
    if value is None or not value.strip():
        return default
    return value.strip().lower() in {"1", "true", "yes"}


def _positive_int(value: Any, field_name: str) -> int:
    if isinstance(value, bool):
        raise ValueError(f"{field_name} must be an integer")
    if not isinstance(value, int):
        try:
            value = int(value)
        except (TypeError, ValueError) as exc:
            raise ValueError(f"{field_name} must be an integer") from exc
    if value < 1:
        raise ValueError(f"{field_name} must be >= 1")
    return value


def _clean_str_list(value: Any, field_name: str) -> list[str]:
    if not isinstance(value, list):
        raise ValueError(f"{field_name} must be a list of strings")
    result: list[str] = []
    for item in value:
        if not isinstance(item, str):
            raise ValueError(f"{field_name} entries must be strings")
        stripped = item.strip()
        if stripped:
            result.append(stripped)
    return result


def normalize_emoji(name: str) -> str:
    if not isinstance(name, str):
        raise ValueError("emoji must be a string")
    cleaned = name.strip().strip(":").lower()
    if not cleaned or not _EMOJI_NAME_RE.match(cleaned):
        raise ValueError(f"Invalid emoji name: {name!r}")
    return cleaned


@dataclass
class EnvConfig:
    mm_url: str = ""
    mm_token: str = field(default="", repr=False)
    data_dir: Path = field(default_factory=lambda: Path("./data"))
    host: str = "127.0.0.1"
    port: int = 8787
    demo_mode: bool = False
    verify_ssl: bool = True


def load_env() -> EnvConfig:
    port_raw = os.getenv("MM_PORT", "").strip()
    port = int(port_raw) if port_raw else 8787
    return EnvConfig(
        mm_url=os.getenv("MM_URL", "").strip().rstrip("/"),
        mm_token=os.getenv("MM_TOKEN", "").strip(),
        data_dir=Path(os.getenv("MM_DATA_DIR", "").strip() or "./data"),
        host=os.getenv("MM_HOST", "").strip() or "127.0.0.1",
        port=port,
        demo_mode=_parse_bool(os.getenv("MM_DEMO"), default=False),
        verify_ssl=_parse_bool(os.getenv("MM_VERIFY_SSL"), default=True),
    )


@dataclass
class EmojiRule:
    emoji: str
    action: str
    priority: str = "normal"
    tag: str = ""
    snooze_hours: int = 4

    def __post_init__(self) -> None:
        self.emoji = normalize_emoji(self.emoji)
        if not isinstance(self.action, str):
            raise ValueError("action must be a string")
        self.action = self.action.strip().lower()
        if self.action not in VALID_EMOJI_ACTIONS:
            raise ValueError(f"Invalid emoji action: {self.action!r}")
        if not isinstance(self.priority, str):
            raise ValueError("priority must be a string")
        self.priority = self.priority.strip().lower()
        if self.priority not in VALID_PRIORITIES:
            raise ValueError(f"Invalid priority: {self.priority!r}")
        self.tag = "" if self.tag is None else str(self.tag).strip()
        self.snooze_hours = _positive_int(self.snooze_hours, "snooze_hours")

    def to_dict(self) -> dict[str, Any]:
        return {
            "emoji": self.emoji,
            "action": self.action,
            "priority": self.priority,
            "tag": self.tag,
            "snooze_hours": self.snooze_hours,
        }

    @classmethod
    def from_dict(cls, data: dict[str, Any]) -> EmojiRule:
        if not isinstance(data, dict):
            raise ValueError("emoji rule must be an object")
        return cls(
            emoji=data.get("emoji", ""),
            action=data.get("action", ""),
            priority=data.get("priority", "normal"),
            tag=data.get("tag", ""),
            snooze_hours=data.get("snooze_hours", 4),
        )


def default_emoji_rules() -> list[EmojiRule]:
    return [
        EmojiRule(emoji="pushpin", action="task"),
        EmojiRule(emoji="white_check_mark", action="done"),
        EmojiRule(emoji="hourglass_flowing_sand", action="waiting"),
        EmojiRule(emoji="alarm_clock", action="snooze", snooze_hours=4),
    ]


@dataclass
class UserSettings:
    emoji_rules: list[EmojiRule] = field(default_factory=default_emoji_rules)
    vip_users: list[str] = field(default_factory=list)
    vip_channels: list[str] = field(default_factory=list)
    muted_channels: list[str] = field(default_factory=list)
    ignore_bots: bool = True
    keywords: list[str] = field(default_factory=list)
    polite_closings: list[str] = field(default_factory=lambda: list(DEFAULT_POLITE_CLOSINGS))
    waiting_timeout_hours: int = 24
    fyi_auto_archive_days: int = 3
    default_snooze_hours: int = 4

    def __post_init__(self) -> None:
        if not isinstance(self.emoji_rules, list):
            raise ValueError("emoji_rules must be a list")
        normalized_rules: list[EmojiRule] = []
        for rule in self.emoji_rules:
            if isinstance(rule, EmojiRule):
                normalized_rules.append(EmojiRule.from_dict(rule.to_dict()))
            elif isinstance(rule, dict):
                normalized_rules.append(EmojiRule.from_dict(rule))
            else:
                raise ValueError("emoji_rules entries must be EmojiRule or dict")
        self.emoji_rules = normalized_rules
        self.vip_users = _clean_str_list(self.vip_users, "vip_users")
        self.vip_channels = _clean_str_list(self.vip_channels, "vip_channels")
        self.muted_channels = _clean_str_list(self.muted_channels, "muted_channels")
        if not isinstance(self.ignore_bots, bool):
            raise ValueError("ignore_bots must be a boolean")
        self.keywords = _clean_str_list(self.keywords, "keywords")
        self.polite_closings = _clean_str_list(self.polite_closings, "polite_closings")
        self.waiting_timeout_hours = _positive_int(
            self.waiting_timeout_hours, "waiting_timeout_hours"
        )
        self.fyi_auto_archive_days = _positive_int(
            self.fyi_auto_archive_days, "fyi_auto_archive_days"
        )
        self.default_snooze_hours = _positive_int(
            self.default_snooze_hours, "default_snooze_hours"
        )

    def to_dict(self) -> dict[str, Any]:
        return {
            "emoji_rules": [rule.to_dict() for rule in self.emoji_rules],
            "vip_users": list(self.vip_users),
            "vip_channels": list(self.vip_channels),
            "muted_channels": list(self.muted_channels),
            "ignore_bots": self.ignore_bots,
            "keywords": list(self.keywords),
            "polite_closings": list(self.polite_closings),
            "waiting_timeout_hours": self.waiting_timeout_hours,
            "fyi_auto_archive_days": self.fyi_auto_archive_days,
            "default_snooze_hours": self.default_snooze_hours,
        }

    @classmethod
    def from_dict(cls, data: dict[str, Any]) -> UserSettings:
        if not isinstance(data, dict):
            raise ValueError("settings must be an object")
        kwargs: dict[str, Any] = {}
        if "emoji_rules" in data:
            kwargs["emoji_rules"] = data["emoji_rules"]
        for key in (
            "vip_users",
            "vip_channels",
            "muted_channels",
            "ignore_bots",
            "keywords",
            "polite_closings",
            "waiting_timeout_hours",
            "fyi_auto_archive_days",
            "default_snooze_hours",
        ):
            if key in data:
                kwargs[key] = data[key]
        return cls(**kwargs)


class SettingsStore:
    def __init__(self, data_dir: Path | str) -> None:
        self.data_dir = Path(data_dir)
        self.path = self.data_dir / "settings.json"
        self._lock = threading.RLock()

    def load(self) -> UserSettings:
        with self._lock:
            if not self.path.exists():
                defaults = UserSettings()
                return self.save(defaults)
            raw = json.loads(self.path.read_text(encoding="utf-8"))
            return UserSettings.from_dict(raw)

    def save(self, settings: UserSettings) -> UserSettings:
        validated = UserSettings.from_dict(settings.to_dict())
        payload = json.dumps(validated.to_dict(), ensure_ascii=False, indent=2) + "\n"
        with self._lock:
            self.data_dir.mkdir(parents=True, exist_ok=True)
            tmp_path: str | None = None
            try:
                with tempfile.NamedTemporaryFile(
                    mode="w",
                    encoding="utf-8",
                    dir=self.data_dir,
                    prefix=".settings.",
                    suffix=".tmp",
                    delete=False,
                ) as tmp:
                    tmp_path = tmp.name
                    tmp.write(payload)
                    tmp.flush()
                    os.fsync(tmp.fileno())
                os.replace(tmp_path, self.path)
            except Exception:
                if tmp_path and os.path.exists(tmp_path):
                    os.unlink(tmp_path)
                raise
        return validated
