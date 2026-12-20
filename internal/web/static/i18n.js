(() => {
  "use strict";

  const STORAGE_KEY = "mm_helper_lang";
  const SUPPORTED = ["ja", "en", "zh"];
  const HTML_LANG = { ja: "ja", en: "en", zh: "zh-CN" };
  const MONTHS_EN = ["Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"];

  /* JSON-formatted message table for 100% key-parity verification in tests */
  const MESSAGES = {
    "ja": {
      "page.title": "受信箱 — Mattermost Helper",
      "aria.sidebar": "サイドバー",
      "aria.views": "メッセージビュー",
      "aria.langSwitcher": "表示言語を切り替え",
      "aria.itemList": "メッセージ一覧",
      "aria.drawer": "メッセージ詳細",
      "brand.inbox": "受信箱",
      "sync.connecting": "接続中",
      "sync.connectingTip": "Mattermost に接続中…",
      "sync.connected": "接続済み",
      "sync.connectedTip": "接続済み{who}{synced}",
      "sync.lastSyncSegment": " · 最終同期 {time}",
      "sync.demo": "デモ",
      "sync.demoTip": "デモモード · 通常起動後、設定 → システムから Mattermost に接続できます",
      "sync.unconfigured": "未設定",
      "sync.unconfiguredTip": "Mattermost が未設定です · クリックして設定を開く",
      "sync.reconnectingTip": "Mattermost に再接続中…",
      "sync.reconnectingErrorTip": "再接続中: {error}",
      "sync.streamDisconnected": "リアルタイム接続が切断されました。再接続中",
      "sync.authError": "認証エラー",
      "sync.authErrorTip": "トークンが無効または期限切れです · クリックして設定を開く",
      "sync.authErrorDetailTip": "認証エラー: {error} · クリックして設定を開く",
      "sync.offline": "未接続",
      "sync.offlineTip": "Mattermost に未接続",
      "sync.offlineConfigTip": "Mattermost が未設定です · クリックして設定を開くか --demo で起動してください",
      "sync.offlineErrorTip": "未接続: {error}",
      "sync.nowTip": "今すぐ Mattermost を同期",
      "nav.reply": "要返信",
      "nav.replyTip": "DM・@メンション・参加中スレッドの新着返信",
      "nav.task": "タスク",
      "nav.taskTip": "対応が必要なタスク（返信しても自動で完了になりません）",
      "nav.waiting": "返信待ち",
      "nav.waitingTip": "相手の返答待ち（期限超過でオレンジ表示）",
      "nav.fyi": "共有",
      "nav.fyiTip": "@all / @channel / @here などの全体通知",
      "nav.snoozed": "スヌーズ",
      "nav.snoozedTip": "一時非表示にし、指定時刻に元のリストへ戻す",
      "nav.done": "完了",
      "nav.doneTip": "返信済みまたはアーカイブ済みのメッセージ",
      "footer.settings": "設定",
      "footer.settingsTip": "トリガールール・フィルター・言語・Mattermost 接続を設定",
      "footer.guide": "使い方",
      "footer.guideTip": "ショートカットと有効なトリガールールを表示",
      "search.placeholder": "送信者・チャンネル・本文・タグを検索…",
      "search.aria": "メッセージを検索",
      "search.focusTip": "/ キーで検索にフォーカス",
      "search.clearTip": "検索をクリア",
      "filter.channelTip": "このチャンネルで絞り込む",
      "filter.tagTip": "このタグで絞り込む",
      "filter.removeTip": "フィルターを解除",
      "list.clearFyi": "すべてクリア",
      "list.clearFyiTip": "共有タブの通知をすべてアーカイブ",
      "list.empty": "すべて完了 · 未処理のメッセージはありません",
      "list.emptySearch": "一致するメッセージはありません",
      "channel.groupFallback": "グループ",
      "item.unknownSender": "不明なユーザー",
      "indicator.high": "高優先度",
      "indicator.overdue": "返信待ち期限超過 · フォローアップ推奨",
      "indicator.needsReply": "タスクに相手から新着返信あり",
      "action.openMm": "Mattermost で開く",
      "action.toTask": "タスクにする",
      "action.toWaiting": "返信待ちにする",
      "action.snooze": "スヌーズ",
      "action.toDone": "完了にする",
      "row.snoozeUntilTip": "{time} にリストへ復帰 · クリックで詳細、右ホバーでクイック操作",
      "row.ageTip": "{time} · クリックで詳細、右ホバーでクイック操作",
      "row.dueTip": "期限: {date} · クリックで詳細、右ホバーでクイック操作",
      "row.dueOverdueTip": "期限超過: {date} · クリックで詳細、右ホバーでクイック操作",
      "due.labelTip": "期限を設定",
      "due.today": "今日",
      "due.tomorrow": "明日",
      "due.yesterday": "昨日",
      "due.thisWeek": "今週",
      "due.custom": "日付…",
      "due.customAria": "期限日を選択",
      "due.clearTip": "期限をクリア",
      "drawer.closeTip": "詳細を閉じる",
      "drawer.titlePlaceholder": "クリックしてタイトルを編集…",
      "drawer.titleAria": "タイトル",
      "drawer.openApp": "アプリで開く",
      "drawer.openAppTip": "mattermost:// でデスクトップアプリの元メッセージを開く",
      "drawer.openWeb": "Web で開く",
      "drawer.openWebTip": "ブラウザで元メッセージを開く",
      "drawer.actionReply": "要返信",
      "drawer.actionTask": "タスク",
      "drawer.actionWaiting": "返信待ち",
      "drawer.actionSnooze": "スヌーズ",
      "drawer.actionDone": "完了",
      "drawer.replyTip": "要返信リストに戻す",
      "drawer.taskTip": "タスクにする（返信しても自動で完了になりません）",
      "drawer.waitingTip": "相手の返信待ちにする",
      "drawer.snoozeTip": "スヌーズ時間を選択",
      "drawer.doneTip": "完了にしてアーカイブ",
      "snooze.plus2h": "+2時間",
      "snooze.plus2hTip": "2時間後にリストへ戻す",
      "snooze.plus4h": "+4時間",
      "snooze.plus4hTip": "4時間後にリストへ戻す",
      "snooze.tomorrow": "明朝 9:00",
      "snooze.tomorrowTip": "翌朝 9:00 にリストへ戻す",
      "snooze.soon": "まもなく復帰",
      "snooze.inMinutes": "{n}分後",
      "snooze.inHours": "{n}時間後",
      "snooze.inDays": "{n}日後",
      "drawer.tagPlaceholder": "タグ…",
      "drawer.tagAria": "タグ",
      "drawer.highPriority": "高優先度",
      "drawer.highPriorityTip": "高優先度ピン留めの切り替え",
      "drawer.notePlaceholder": "プライベートメモを追加（⌘/Ctrl + Enter で保存）…",
      "drawer.noteAria": "プライベートメモ",
      "drawer.noteToggle": "メモ",
      "drawer.noteToggleTip": "プライベートメモを表示 / 非表示",
      "drawer.replyPlaceholder": "スレッドに直接返信…",
      "drawer.replyAria": "直接返信",
      "drawer.replySend": "送信",
      "drawer.replySending": "送信中…",
      "drawer.replySendTip": "Mattermost に返信を送信",
      "drawer.rulePreview": "「{token}」に一致 → {action}",
      "drawer.loadThread": "スレッド全体を読み込む",
      "drawer.loadingThread": "読み込み中…",
      "drawer.loadThreadTip": "Mattermost からこのスレッドの全メッセージ履歴を取得",
      "settings.title": "設定",
      "settings.tabEmoji": "トリガールール",
      "settings.tabFilters": "フィルターと期限",
      "settings.tabSystem": "システム",
      "settings.closeAria": "設定を閉じる",
      "settings.colEmoji": "Emoji 名",
      "settings.colEmojiTip": "任意。コロンなしの Mattermost 絵文字名（リアクション・返信内 :emoji: どちらでも有効）",
      "settings.colKeywords": "返信キーワード（または）",
      "settings.colKeywordsTip": "カンマ区切り。自分の返信にいずれかの語句が含まれると自動発動",
      "settings.colAction": "アクション",
      "settings.colActionTip": "Emoji または返信キーワードが一致したときに実行するアクション",
      "settings.colTag": "タグ",
      "settings.colTagTip": "任意。カードに自動で付けるタグ",
      "settings.colPriority": "優先度",
      "settings.colPriorityTip": "任意。高優先度として上部固定",
      "settings.colHours": "スヌーズ(h)",
      "settings.colHoursTip": "アクションが「スヌーズ」のときのみ有効",
      "settings.emojiPlaceholder": "任意 (例: pushpin)",
      "settings.keywordsPlaceholder": "Emoji のみ",
      "settings.tagPlaceholder": "任意",
      "settings.deleteRuleTip": "このルールを削除",
      "settings.addRule": "+ ルールを追加",
      "settings.addRuleTip": "新しいトリガールールを追加",
      "settings.trackOutgoingWaiting": "新規投稿が「返信待ち」ルールに一致したら自動追跡",
      "settings.trackOutgoingWaitingTip": "チャンネルへの新規投稿で「返信待ち」キーワード/Emoji を含む場合、自動で返信待ちカードを作成",
      "settings.vipUsers": "VIP ユーザー",
      "settings.vipUsersTip": "これらのユーザーからのメッセージを自動で高優先度にする",
      "settings.vipChannels": "VIP チャンネル",
      "settings.vipChannelsTip": "これらのチャンネルでのメンションを自動で高優先度にする",
      "settings.mutedChannels": "ミュートチャンネル",
      "settings.mutedChannelsTip": "全体通知ノイズを無視（直接の @メンションは通知）",
      "settings.keywords": "追加キーワード",
      "settings.keywordsTip": "これらのキーワードを含むメッセージを自動で要返信に入れる",
      "settings.politeClosings": "定型あいさつ除外",
      "settings.politeClosingsTip": "「承知しました」「ありがとうございます」等の短い返答で再通知しない",
      "settings.chipPlaceholder": "入力して Enter で追加",
      "settings.chipRemove": "削除",
      "settings.chipRemoveAria": "{value} を削除",
      "settings.ignoreBots": "Bot を無視",
      "settings.ignoreBotsTip": "Bot アカウントからの自動通知を除外",
      "settings.waitingTimeout": "返信待ち期限 (時間)",
      "settings.waitingTimeoutTip": "「返信待ち」がこの時間を超えるとオレンジで強調表示",
      "settings.fyiArchiveDays": "共有アーカイブ (日)",
      "settings.fyiArchiveDaysTip": "「共有」の全体通知をこの日数後に自動アーカイブ",
      "settings.defaultSnooze": "既定スヌーズ (時間)",
      "settings.defaultSnoozeTip": "s キーやクイックスヌーズ時の標準時間",
      "settings.language": "表示言語",
      "settings.languageTip": "UI の表示言語を切り替えます（即時反映・自動保存）",
      "settings.connHeading": "Mattermost 接続",
      "settings.connUrl": "サーバー URL (MM_URL)",
      "settings.connUrlTip": "Mattermost サーバーのベース URL（http または https）",
      "settings.connUrlPlaceholder": "https://mattermost.example.com",
      "settings.connToken": "Personal Access Token (PAT)",
      "settings.connTokenTip": "Mattermost のアカウント設定 → セキュリティ → パーソナルアクセストークンで作成（ローカルに 0600 権限で保存・画面に再表示されません）",
      "settings.connTokenPlaceholder": "Personal Access Token を貼り付け…",
      "settings.connTokenSavedPlaceholder": "保存済み {hint}（空欄のまま維持）",
      "settings.connTokenClearingPlaceholder": "保存時にトークンを削除します…",
      "settings.connClearToken": "トークン削除",
      "settings.connClearTokenTip": "保存済みの Personal Access Token を削除します",
      "settings.connUndoClear": "削除を取り消す",
      "settings.connUndoClearTip": "保存済みのトークンを維持します",
      "settings.connVerifySSL": "TLS 証明書を検証",
      "settings.connVerifySSLTip": "自己署名証明書を使う社内サーバーの場合のみオフにしてください",
      "settings.connSourceSettings": "設定元: システム設定",
      "settings.connSourceEnv": "設定元: .env / 環境変数",
      "settings.connSourceNone": "未設定",
      "settings.connDemoHint": "現在デモモードで起動中です。接続設定は保存され、通常起動時に使用されます。",
      "emojiAction.task": "タスクにする",
      "emojiAction.done": "完了にする",
      "emojiAction.waiting": "返信待ちにする",
      "emojiAction.snooze": "スヌーズ",
      "emojiAction.reply": "要返信に戻す",
      "emojiAction.fyi": "共有にする",
      "emojiAction.ignore": "無視してアーカイブ",
      "priority.normal": "通常",
      "priority.high": "高",
      "guide.title": "使い方とショートカット",
      "guide.closeAria": "使い方を閉じる",
      "guide.shortcutsHeading": "キーボードショートカット",
      "guide.emojiHeading": "有効なトリガールール",
      "guide.editRules": "ルールを編集 →",
      "guide.editRulesTip": "設定を開いてトリガールールを編集",
      "guide.emojiEmpty": "トリガールールが設定されていません",
      "guide.snoozeHours": "スヌーズ {n}時間",
      "guide.highBadge": "高優先",
      "shortcut.move": "上下に移動",
      "shortcut.openDetail": "詳細を開く",
      "shortcut.openMm": "Mattermost で開く",
      "shortcut.toTask": "タスクにする",
      "shortcut.toWaiting": "返信待ちにする",
      "shortcut.snooze": "スヌーズ",
      "shortcut.toDone": "完了にする",
      "shortcut.undo": "元に戻す",
      "shortcut.sendReply": "返信を送信",
      "shortcut.search": "検索にフォーカス",
      "shortcut.switchView": "ビューを切り替え",
      "shortcut.close": "パネルを閉じる",
      "common.close": "閉じる",
      "common.cancel": "キャンセル",
      "common.save": "保存",
      "toast.settingsSaved": "設定を保存しました",
      "toast.connectionSaved": "設定を保存し、再接続を開始しました",
      "toast.replySent": "返信を送信しました",
      "toast.replySentRule": "返信を送信 · {action}",
      "toast.movedReply": "要返信に戻しました",
      "toast.movedTask": "タスクに移動しました",
      "toast.movedWaiting": "返信待ちにしました",
      "toast.movedSnoozed": "スヌーズしました",
      "toast.movedDone": "完了にしました",
      "toast.movedFyi": "共有に移動しました",
      "toast.clearedFyi": "{n} 件の共有通知をクリアしました",
      "toast.undoBtn": "元に戻す",
      "toast.undone": "元に戻しました",
      "toast.threadLoaded": "{n} 件のメッセージを読み込みました",
      "toast.replyOutcomeUnknown": "送信済みで応答未達のため、重複防止のため Mattermost で確認してください",
      "toast.replyPermissionDenied": "このチャンネルまたはスレッドに返信する権限がありません",
      "toast.threadPermissionDenied": "このスレッド全体を読み込む権限がありません",
      "toast.rateLimited": "リクエスト制限中です。しばらく待ってから再試行してください",
      "toast.rateLimitedRetry": "リクエスト制限中です。{n}秒後に再試行してください",
      "error.requestFailed": "リクエストに失敗しました ({status})",
      "time.justNow": "たった今",
      "time.minutes": "{n}分",
      "time.hours": "{n}時間",
      "time.days": "{n}日",
      "time.dateClock": "{month}月{day}日 {hm}"
    },
    "en": {
      "page.title": "Inbox — Mattermost Helper",
      "aria.sidebar": "Sidebar",
      "aria.views": "Message views",
      "aria.langSwitcher": "Switch language",
      "aria.itemList": "Message list",
      "aria.drawer": "Message details",
      "brand.inbox": "Inbox",
      "sync.connecting": "Connecting",
      "sync.connectingTip": "Connecting to Mattermost…",
      "sync.connected": "Connected",
      "sync.connectedTip": "Connected{who}{synced}",
      "sync.lastSyncSegment": " · Synced {time}",
      "sync.demo": "Demo",
      "sync.demoTip": "Demo mode · Configure Mattermost in Settings → System in live mode",
      "sync.unconfigured": "Setup",
      "sync.unconfiguredTip": "Mattermost not configured · Click to open Settings",
      "sync.reconnectingTip": "Reconnecting to Mattermost…",
      "sync.reconnectingErrorTip": "Reconnecting: {error}",
      "sync.streamDisconnected": "Live stream disconnected, reconnecting",
      "sync.authError": "Auth error",
      "sync.authErrorTip": "Invalid or expired token · Click to open Settings",
      "sync.authErrorDetailTip": "Auth error: {error} · Click to open Settings",
      "sync.offline": "Offline",
      "sync.offlineTip": "Disconnected from Mattermost",
      "sync.offlineConfigTip": "Mattermost not configured · Click to open Settings or run with --demo",
      "sync.offlineErrorTip": "Offline: {error}",
      "sync.nowTip": "Sync Mattermost now",
      "nav.reply": "Reply",
      "nav.replyTip": "DMs, @mentions, and new replies in active threads",
      "nav.task": "Tasks",
      "nav.taskTip": "Action items that stay open even after you reply",
      "nav.waiting": "Waiting",
      "nav.waitingTip": "Waiting on a reply — turns amber when overdue",
      "nav.fyi": "FYI",
      "nav.fyiTip": "@all / @channel / @here broadcast announcements",
      "nav.snoozed": "Snoozed",
      "nav.snoozedTip": "Hidden until the reminder time, then returned",
      "nav.done": "Done",
      "nav.doneTip": "Replied or archived messages",
      "footer.settings": "Settings",
      "footer.settingsTip": "Configure trigger rules, filters, language, and Mattermost connection",
      "footer.guide": "Guide",
      "footer.guideTip": "View keyboard shortcuts and active trigger rules",
      "search.placeholder": "Search sender, channel, message, or tag…",
      "search.aria": "Search messages",
      "search.focusTip": "Press / to focus search",
      "search.clearTip": "Clear search",
      "filter.channelTip": "Filter by this channel",
      "filter.tagTip": "Filter by this tag",
      "filter.removeTip": "Remove filter",
      "list.clearFyi": "Clear all",
      "list.clearFyiTip": "Archive all FYI notifications at once",
      "list.empty": "All clear · No pending messages",
      "list.emptySearch": "No matching messages",
      "channel.groupFallback": "Group",
      "item.unknownSender": "Unknown user",
      "indicator.high": "High priority",
      "indicator.overdue": "Waiting overdue — follow up",
      "indicator.needsReply": "New reply on this task",
      "action.openMm": "Open in Mattermost",
      "action.toTask": "Move to Tasks",
      "action.toWaiting": "Mark as Waiting",
      "action.snooze": "Snooze",
      "action.toDone": "Mark as Done",
      "row.snoozeUntilTip": "Returns at {time} · Click for thread or hover right for actions",
      "row.ageTip": "{time} · Click for thread or hover right for actions",
      "row.dueTip": "Due {date} · Click for thread or hover right for actions",
      "row.dueOverdueTip": "Overdue ({date}) · Click for thread or hover right for actions",
      "due.labelTip": "Set due date",
      "due.today": "Today",
      "due.tomorrow": "Tomorrow",
      "due.yesterday": "Yesterday",
      "due.thisWeek": "This week",
      "due.custom": "Date…",
      "due.customAria": "Pick a due date",
      "due.clearTip": "Clear due date",
      "drawer.closeTip": "Close details",
      "drawer.titlePlaceholder": "Click to edit title…",
      "drawer.titleAria": "Item title",
      "drawer.openApp": "Mattermost App",
      "drawer.openAppTip": "Open message in Mattermost desktop app",
      "drawer.openWeb": "Web",
      "drawer.openWebTip": "Open message in browser",
      "drawer.actionReply": "Reply",
      "drawer.actionTask": "Task",
      "drawer.actionWaiting": "Waiting",
      "drawer.actionSnooze": "Snooze",
      "drawer.actionDone": "Done",
      "drawer.replyTip": "Move back to Reply",
      "drawer.taskTip": "Move to Tasks (stays open after replying)",
      "drawer.waitingTip": "Mark as waiting on a reply",
      "drawer.snoozeTip": "Choose snooze duration",
      "drawer.doneTip": "Mark as done and archive",
      "snooze.plus2h": "+2h",
      "snooze.plus2hTip": "Return in 2 hours",
      "snooze.plus4h": "+4h",
      "snooze.plus4hTip": "Return in 4 hours",
      "snooze.tomorrow": "Tomorrow 9:00",
      "snooze.tomorrowTip": "Return tomorrow at 9:00",
      "snooze.soon": "Soon",
      "snooze.inMinutes": "in {n}m",
      "snooze.inHours": "in {n}h",
      "snooze.inDays": "in {n}d",
      "drawer.tagPlaceholder": "Tag…",
      "drawer.tagAria": "Tag",
      "drawer.highPriority": "High priority",
      "drawer.highPriorityTip": "Toggle high-priority pinning",
      "drawer.notePlaceholder": "Add a private note (⌘/Ctrl + Enter to save)…",
      "drawer.noteAria": "Private note",
      "drawer.noteToggle": "Note",
      "drawer.noteToggleTip": "Show / hide private note",
      "drawer.replyPlaceholder": "Reply directly to thread…",
      "drawer.replyAria": "Direct reply",
      "drawer.replySend": "Send",
      "drawer.replySending": "Sending…",
      "drawer.replySendTip": "Send reply to Mattermost",
      "drawer.rulePreview": "Matches \"{token}\" → {action}",
      "drawer.loadThread": "Load full thread",
      "drawer.loadingThread": "Loading…",
      "drawer.loadThreadTip": "Fetch full message history for this thread from Mattermost",
      "settings.title": "Settings",
      "settings.tabEmoji": "Trigger Rules",
      "settings.tabFilters": "Filters",
      "settings.tabSystem": "System",
      "settings.closeAria": "Close settings",
      "settings.colEmoji": "Emoji",
      "settings.colEmojiTip": "Optional Mattermost emoji name without colons (works on reactions and inline replies)",
      "settings.colKeywords": "Reply Keywords (or)",
      "settings.colKeywordsTip": "Comma-separated phrases — auto-triggers when your reply contains any of them",
      "settings.colAction": "Action",
      "settings.colActionTip": "Action triggered when either the emoji or reply keyword matches",
      "settings.colTag": "Tag",
      "settings.colTagTip": "Optional tag automatically applied to the item",
      "settings.colPriority": "Priority",
      "settings.colPriorityTip": "Optional — pin item as high priority",
      "settings.colHours": "Snooze (h)",
      "settings.colHoursTip": "Only applies when Action is set to Snooze",
      "settings.emojiPlaceholder": "Optional, e.g. pushpin",
      "settings.keywordsPlaceholder": "Emoji only",
      "settings.tagPlaceholder": "Optional",
      "settings.deleteRuleTip": "Delete rule",
      "settings.addRule": "+ Add rule",
      "settings.addRuleTip": "Add a new trigger rule",
      "settings.trackOutgoingWaiting": "Auto-track new posts matching a Waiting rule",
      "settings.trackOutgoingWaitingTip": "Automatically create a Waiting item when you start a new post matching a Waiting rule",
      "settings.vipUsers": "VIP Users",
      "settings.vipUsersTip": "Messages from these usernames are automatically high priority",
      "settings.vipChannels": "VIP Channels",
      "settings.vipChannelsTip": "Mentions in these channels are automatically high priority",
      "settings.mutedChannels": "Muted Channels",
      "settings.mutedChannelsTip": "Ignore broadcast noise here (direct @mentions still alert)",
      "settings.keywords": "Extra Keywords",
      "settings.keywordsTip": "Messages containing these keywords go straight to Reply",
      "settings.politeClosings": "Polite Closings",
      "settings.politeClosingsTip": "Short acknowledgments like \"thanks\" or \"got it\" won't reopen Reply",
      "settings.chipPlaceholder": "Type and press Enter",
      "settings.chipRemove": "Remove",
      "settings.chipRemoveAria": "Remove {value}",
      "settings.ignoreBots": "Ignore bots",
      "settings.ignoreBotsTip": "Filter out automated messages from bot accounts",
      "settings.waitingTimeout": "Waiting timeout (h)",
      "settings.waitingTimeoutTip": "Highlight Waiting items in amber after this many hours",
      "settings.fyiArchiveDays": "FYI archive (days)",
      "settings.fyiArchiveDaysTip": "Auto-archive FYI broadcasts after this many days",
      "settings.defaultSnooze": "Default snooze (h)",
      "settings.defaultSnoozeTip": "Default duration when pressing s or quick snooze",
      "settings.language": "Language",
      "settings.languageTip": "Switch interface language (applies immediately and saves)",
      "settings.connHeading": "Mattermost Connection",
      "settings.connUrl": "Server URL (MM_URL)",
      "settings.connUrlTip": "Base URL of your Mattermost server (http or https)",
      "settings.connUrlPlaceholder": "https://mattermost.example.com",
      "settings.connToken": "Personal Access Token (PAT)",
      "settings.connTokenTip": "Create in Mattermost Profile → Security → Personal Access Tokens (saved locally with 0600 perms, never shown again)",
      "settings.connTokenPlaceholder": "Paste Personal Access Token…",
      "settings.connTokenSavedPlaceholder": "Saved {hint} (leave blank to keep)",
      "settings.connTokenClearingPlaceholder": "Token will be cleared on Save…",
      "settings.connClearToken": "Clear token",
      "settings.connClearTokenTip": "Remove the saved Personal Access Token",
      "settings.connUndoClear": "Keep token",
      "settings.connUndoClearTip": "Keep the currently saved token",
      "settings.connVerifySSL": "Verify TLS certificate",
      "settings.connVerifySSLTip": "Disable only for internal servers using self-signed certificates",
      "settings.connSourceSettings": "Source: System Settings",
      "settings.connSourceEnv": "Source: .env / Environment",
      "settings.connSourceNone": "Not configured",
      "settings.connDemoHint": "Running in demo mode. Connection settings are saved for live mode.",
      "emojiAction.task": "Move to Tasks",
      "emojiAction.done": "Mark as Done",
      "emojiAction.waiting": "Mark as Waiting",
      "emojiAction.snooze": "Snooze",
      "emojiAction.reply": "Move to Reply",
      "emojiAction.fyi": "Move to FYI",
      "emojiAction.ignore": "Ignore & Archive",
      "priority.normal": "Normal",
      "priority.high": "High",
      "guide.title": "Guide & Shortcuts",
      "guide.closeAria": "Close guide",
      "guide.shortcutsHeading": "Keyboard Shortcuts",
      "guide.emojiHeading": "Active Trigger Rules",
      "guide.editRules": "Edit rules →",
      "guide.editRulesTip": "Open settings to customize trigger rules",
      "guide.emojiEmpty": "No trigger rules configured",
      "guide.snoozeHours": "Snooze {n}h",
      "guide.highBadge": "High",
      "shortcut.move": "Navigate up / down",
      "shortcut.openDetail": "Open details",
      "shortcut.openMm": "Open in Mattermost",
      "shortcut.toTask": "Move to Tasks",
      "shortcut.toWaiting": "Mark as Waiting",
      "shortcut.snooze": "Snooze",
      "shortcut.toDone": "Mark as Done",
      "shortcut.undo": "Undo",
      "shortcut.sendReply": "Send reply",
      "shortcut.search": "Focus search",
      "shortcut.switchView": "Switch views",
      "shortcut.close": "Close panel",
      "common.close": "Close",
      "common.cancel": "Cancel",
      "common.save": "Save",
      "toast.settingsSaved": "Settings saved",
      "toast.connectionSaved": "Settings saved — reconnecting…",
      "toast.replySent": "Reply sent",
      "toast.replySentRule": "Reply sent · {action}",
      "toast.movedReply": "Moved to Reply",
      "toast.movedTask": "Moved to Tasks",
      "toast.movedWaiting": "Marked as Waiting",
      "toast.movedSnoozed": "Snoozed",
      "toast.movedDone": "Marked as Done",
      "toast.movedFyi": "Moved to FYI",
      "toast.clearedFyi": "Cleared {n} FYI items",
      "toast.undoBtn": "Undo",
      "toast.undone": "Undone",
      "toast.threadLoaded": "Loaded {n} messages",
      "toast.replyOutcomeUnknown": "Reply may have been sent — verify in Mattermost before retrying",
      "toast.replyPermissionDenied": "No permission to reply in this channel or thread",
      "toast.threadPermissionDenied": "No permission to load this thread",
      "toast.rateLimited": "Rate limited — please wait before retrying",
      "toast.rateLimitedRetry": "Rate limited — retry in {n}s",
      "error.requestFailed": "Request failed ({status})",
      "time.justNow": "now",
      "time.minutes": "{n}m",
      "time.hours": "{n}h",
      "time.days": "{n}d",
      "time.dateClock": "{monthShort} {day}, {hm}"
    },
    "zh": {
      "page.title": "收件箱 — Mattermost Helper",
      "aria.sidebar": "侧边栏",
      "aria.views": "消息视图",
      "aria.langSwitcher": "切换语言",
      "aria.itemList": "消息列表",
      "aria.drawer": "消息详情",
      "brand.inbox": "收件箱",
      "sync.connecting": "连接中",
      "sync.connectingTip": "正在连接 Mattermost…",
      "sync.connected": "已连接",
      "sync.connectedTip": "已连接{who}{synced}",
      "sync.lastSyncSegment": " · 上次同步 {time}",
      "sync.demo": "演示",
      "sync.demoTip": "演示模式 · 正常启动后可在「设置 → 系统设置」中连接 Mattermost",
      "sync.unconfigured": "未配置",
      "sync.unconfiguredTip": "尚未配置 Mattermost · 点击配置 Mattermost 连接",
      "sync.reconnectingTip": "正在重连 Mattermost…",
      "sync.reconnectingErrorTip": "正在重连：{error}",
      "sync.streamDisconnected": "实时连接已断开，正在重连",
      "sync.authError": "认证失败",
      "sync.authErrorTip": "Token 无效或已过期 · 点击配置 Mattermost 连接",
      "sync.authErrorDetailTip": "认证失败：{error} · 点击配置 Mattermost 连接",
      "sync.offline": "未连接",
      "sync.offlineTip": "未连接到 Mattermost",
      "sync.offlineConfigTip": "尚未配置 Mattermost · 点击配置 Mattermost 连接，或使用 --demo 启动",
      "sync.offlineErrorTip": "未连接：{error}",
      "sync.nowTip": "立即同步 Mattermost 消息",
      "nav.reply": "待回复",
      "nav.replyTip": "DM、@我、已参与 Thread 的新回复",
      "nav.task": "任务",
      "nav.taskTip": "需要花时间处理的事项（回复消息不会误关）",
      "nav.waiting": "等待对方",
      "nav.waitingTip": "等待对方答复，超时会标橙提醒",
      "nav.fyi": "仅知悉",
      "nav.fyiTip": "@all / @channel / @here 广播通知",
      "nav.snoozed": "已延后",
      "nav.snoozedTip": "暂时隐藏，到点自动回到原列表",
      "nav.done": "已完成",
      "nav.doneTip": "已回复闭环或归档的消息",
      "footer.settings": "设置",
      "footer.settingsTip": "自定义触发规则、降噪过滤、语言与 Mattermost 连接",
      "footer.guide": "用法",
      "footer.guideTip": "查看快捷键与当前触发规则",
      "search.placeholder": "搜索发件人、频道、内容或标签…",
      "search.aria": "搜索消息",
      "search.focusTip": "按 / 快速聚焦搜索",
      "search.clearTip": "清除搜索",
      "filter.channelTip": "点击筛选此频道",
      "filter.tagTip": "点击筛选此标签",
      "filter.removeTip": "移除筛选",
      "list.clearFyi": "清空全部",
      "list.clearFyiTip": "将当前所有仅知悉通知一键归档",
      "list.empty": "暂无待处理消息",
      "list.emptySearch": "没有匹配的消息",
      "channel.groupFallback": "群聊",
      "item.unknownSender": "未知用户",
      "indicator.high": "高优先级",
      "indicator.overdue": "等待已超时，建议跟进",
      "indicator.needsReply": "任务下有对方新回复",
      "action.openMm": "在 Mattermost 中打开",
      "action.toTask": "转为任务",
      "action.toWaiting": "标为等待对方",
      "action.snooze": "延后提醒",
      "action.toDone": "标为已完成",
      "row.snoozeUntilTip": "将于 {time} 回到列表 · 点击查看上下文，或悬停右侧快速处理",
      "row.ageTip": "{time} · 点击查看上下文，或悬停右侧快速处理",
      "row.dueTip": "截止 {date} · 点击查看上下文，或悬停右侧快速处理",
      "row.dueOverdueTip": "已逾期 ({date}) · 点击查看上下文，或悬停右侧快速处理",
      "due.labelTip": "设置截止日期",
      "due.today": "今天",
      "due.tomorrow": "明天",
      "due.yesterday": "昨天",
      "due.thisWeek": "本周",
      "due.custom": "日期…",
      "due.customAria": "选择截止日期",
      "due.clearTip": "清除截止日期",
      "drawer.closeTip": "关闭详情",
      "drawer.titlePlaceholder": "点击编辑事项标题…",
      "drawer.titleAria": "事项标题",
      "drawer.openApp": "客户端打开",
      "drawer.openAppTip": "用 mattermost:// 唤起桌面端定位到原消息",
      "drawer.openWeb": "网页打开",
      "drawer.openWebTip": "在浏览器打开原消息",
      "drawer.actionReply": "待回复",
      "drawer.actionTask": "任务",
      "drawer.actionWaiting": "等待对方",
      "drawer.actionSnooze": "延后",
      "drawer.actionDone": "已完成",
      "drawer.replyTip": "移回待回复列表",
      "drawer.taskTip": "转为任务（回复消息不会误关）",
      "drawer.waitingTip": "标为等待对方答复",
      "drawer.snoozeTip": "选择延后提醒时间",
      "drawer.doneTip": "标为已完成并归档",
      "snooze.plus2h": "+2 小时",
      "snooze.plus2hTip": "2 小时后回到列表",
      "snooze.plus4h": "+4 小时",
      "snooze.plus4hTip": "4 小时后回到列表",
      "snooze.tomorrow": "明早 9:00",
      "snooze.tomorrowTip": "明早 9:00 回到列表",
      "snooze.soon": "即将恢复",
      "snooze.inMinutes": "{n}分钟后",
      "snooze.inHours": "{n}小时后",
      "snooze.inDays": "{n}天后",
      "drawer.tagPlaceholder": "标签…",
      "drawer.tagAria": "标签",
      "drawer.highPriority": "高优先级",
      "drawer.highPriorityTip": "切换高优先级置顶",
      "drawer.notePlaceholder": "添加私密备注（⌘/Ctrl + Enter 保存）…",
      "drawer.noteAria": "私密备注",
      "drawer.noteToggle": "备注",
      "drawer.noteToggleTip": "展开 / 收起私密备注",
      "drawer.replyPlaceholder": "直接回复到原对话…",
      "drawer.replyAria": "直接回复",
      "drawer.replySend": "发送",
      "drawer.replySending": "发送中…",
      "drawer.replySendTip": "发送回复到 Mattermost 原对话",
      "drawer.rulePreview": "命中「{token}」→ {action}",
      "drawer.loadThread": "加载完整讨论串",
      "drawer.loadingThread": "加载中…",
      "drawer.loadThreadTip": "从 Mattermost 拉取该讨论串的完整历史消息",
      "settings.title": "设置",
      "settings.tabEmoji": "触发规则",
      "settings.tabFilters": "过滤与超时",
      "settings.tabSystem": "系统设置",
      "settings.closeAria": "关闭设置",
      "settings.colEmoji": "Emoji 名称",
      "settings.colEmojiTip": "可选，不含冒号的 Mattermost 表情名（贴表情或回复内带 :emoji: 均可触发）",
      "settings.colKeywords": "回复关键词（或）",
      "settings.colKeywordsTip": "逗号分隔，回复消息包含任意关键词即自动触发",
      "settings.colAction": "触发动作",
      "settings.colActionTip": "贴 Emoji 或回复命中关键词后自动执行的动作",
      "settings.colTag": "标签",
      "settings.colTagTip": "可选，自动给卡片打上的标签",
      "settings.colPriority": "优先级",
      "settings.colPriorityTip": "可选，设为高优先级置顶",
      "settings.colHours": "延后(h)",
      "settings.colHoursTip": "仅动作选「延后」时生效",
      "settings.emojiPlaceholder": "可选，如 pushpin",
      "settings.keywordsPlaceholder": "仅 Emoji",
      "settings.tagPlaceholder": "可选",
      "settings.deleteRuleTip": "删除此规则",
      "settings.addRule": "+ 添加规则",
      "settings.addRuleTip": "新增一条触发规则",
      "settings.trackOutgoingWaiting": "主动发帖命中「等待对方」时自动追踪",
      "settings.trackOutgoingWaitingTip": "在频道主动发新帖时，若内容命中「等待对方」规则，自动创建等待对方卡片追踪回复",
      "settings.vipUsers": "VIP 用户",
      "settings.vipUsersTip": "来自这些用户名的消息会自动标为高优先级置顶",
      "settings.vipChannels": "VIP 频道",
      "settings.vipChannelsTip": "这些频道中提及你的消息会自动标为高优先级",
      "settings.mutedChannels": "静音频道",
      "settings.mutedChannelsTip": "忽略这些频道的广播噪音（直接 @你仍会提醒）",
      "settings.keywords": "额外关键词",
      "settings.keywordsTip": "消息包含这些关键词时自动进入待回复列表",
      "settings.politeClosings": "礼貌结束语",
      "settings.politeClosingsTip": "如「好的」「收到」等简短礼貌回复不会重新触发待回复",
      "settings.chipPlaceholder": "输入后按 Enter 添加",
      "settings.chipRemove": "移除",
      "settings.chipRemoveAria": "移除 {value}",
      "settings.ignoreBots": "忽略机器人",
      "settings.ignoreBotsTip": "过滤 Bot 账号发送的自动通知消息",
      "settings.waitingTimeout": "等待超时 (小时)",
      "settings.waitingTimeoutTip": "处于「等待对方」超过该小时数后标橙提醒跟进",
      "settings.fyiArchiveDays": "仅知悉归档 (天)",
      "settings.fyiArchiveDaysTip": "「仅知悉」中的广播消息超过该天数自动归档",
      "settings.defaultSnooze": "默认延后 (小时)",
      "settings.defaultSnoozeTip": "按 s 或点击快捷延后按钮时的默认延后小时数",
      "settings.language": "界面语言",
      "settings.languageTip": "切换界面显示语言（立即生效并保存）",
      "settings.connHeading": "Mattermost 连接",
      "settings.connUrl": "服务器地址 (MM_URL)",
      "settings.connUrlTip": "Mattermost 服务器地址（支持 http 或 https）",
      "settings.connUrlPlaceholder": "https://mattermost.example.com",
      "settings.connToken": "Personal Access Token (PAT)",
      "settings.connTokenTip": "在 Mattermost 账号设置 → 安全 → 个人访问令牌中生成（仅本地 0600 权限保存，不会明文回显）",
      "settings.connTokenPlaceholder": "粘贴 Personal Access Token…",
      "settings.connTokenSavedPlaceholder": "已保存 {hint}（留空保持不变）",
      "settings.connTokenClearingPlaceholder": "保存后将清除已存 Token…",
      "settings.connClearToken": "清除 Token",
      "settings.connClearTokenTip": "清除本地已保存的 Personal Access Token",
      "settings.connUndoClear": "取消清除",
      "settings.connUndoClearTip": "保留当前已保存的 Token",
      "settings.connVerifySSL": "校验 TLS 证书",
      "settings.connVerifySSLTip": "仅当内网 Mattermost 使用自签名证书时关闭",
      "settings.connSourceSettings": "配置来源：系统设置",
      "settings.connSourceEnv": "配置来源：.env 环境变量",
      "settings.connSourceNone": "未配置",
      "settings.connDemoHint": "当前处于演示模式，保存的连接配置将在正常启动时生效。",
      "emojiAction.task": "转为任务",
      "emojiAction.done": "标为已完成",
      "emojiAction.waiting": "等待对方",
      "emojiAction.snooze": "延后提醒",
      "emojiAction.reply": "拉回待回复",
      "emojiAction.fyi": "降为仅知悉",
      "emojiAction.ignore": "忽略归档",
      "priority.normal": "普通",
      "priority.high": "高",
      "guide.title": "用法与快捷键",
      "guide.closeAria": "关闭用法说明",
      "guide.shortcutsHeading": "键盘快捷键",
      "guide.emojiHeading": "当前触发规则",
      "guide.editRules": "自定义规则 →",
      "guide.editRulesTip": "打开设置自定义触发规则",
      "guide.emojiEmpty": "暂未配置触发规则",
      "guide.snoozeHours": "延后 {n} 小时",
      "guide.highBadge": "高优",
      "shortcut.move": "上下选择",
      "shortcut.openDetail": "查看详情",
      "shortcut.openMm": "在 Mattermost 打开",
      "shortcut.toTask": "转为任务",
      "shortcut.toWaiting": "标为等待对方",
      "shortcut.snooze": "延后提醒",
      "shortcut.toDone": "标为已完成",
      "shortcut.undo": "撤销上次操作",
      "shortcut.sendReply": "发送回复",
      "shortcut.search": "聚焦搜索",
      "shortcut.switchView": "切换视图",
      "shortcut.close": "关闭面板",
      "common.close": "关闭",
      "common.cancel": "取消",
      "common.save": "保存",
      "toast.settingsSaved": "已保存设置",
      "toast.connectionSaved": "设置已保存，正在重新连接…",
      "toast.replySent": "已发送回复",
      "toast.replySentRule": "已回复 · {action}",
      "toast.movedReply": "已移回待回复",
      "toast.movedTask": "已转为任务",
      "toast.movedWaiting": "已标为等待对方",
      "toast.movedSnoozed": "已延后提醒",
      "toast.movedDone": "已标为已完成",
      "toast.movedFyi": "已移至仅知悉",
      "toast.clearedFyi": "已清空 {n} 条仅知悉通知",
      "toast.undoBtn": "撤销",
      "toast.undone": "已撤销",
      "toast.threadLoaded": "已加载 {n} 条消息",
      "toast.replyOutcomeUnknown": "回复可能已发出但未收到响应，请先在 Mattermost 核实再决定是否重试",
      "toast.replyPermissionDenied": "没有权限在此频道或讨论串中回复",
      "toast.threadPermissionDenied": "没有权限加载该讨论串",
      "toast.rateLimited": "触发速率限制，请稍后再试",
      "toast.rateLimitedRetry": "触发速率限制，请 {n} 秒后再试",
      "error.requestFailed": "请求失败 ({status})",
      "time.justNow": "刚刚",
      "time.minutes": "{n}分钟",
      "time.hours": "{n}小时",
      "time.days": "{n}天",
      "time.dateClock": "{month}月{day}日 {hm}"
    }
  };

  function normalizeLocale(raw) {
    if (!raw || typeof raw !== "string") return null;
    const lower = raw.trim().toLowerCase();
    if (lower === "ja" || lower.startsWith("ja-")) return "ja";
    if (lower === "zh" || lower.startsWith("zh-")) return "zh";
    if (lower === "en" || lower.startsWith("en-")) return "en";
    return null;
  }

  function getUrlLocale() {
    try {
      const param = new URLSearchParams(window.location.search).get("lang");
      return normalizeLocale(param);
    } catch {
      return null;
    }
  }

  function detectInitialLocale() {
    const fromUrl = getUrlLocale();
    if (fromUrl) return fromUrl;
    try {
      const fromStorage = normalizeLocale(window.localStorage.getItem(STORAGE_KEY));
      if (fromStorage) return fromStorage;
    } catch {
      // ignore storage errors
    }
    const nav =
      (Array.isArray(navigator.languages) && navigator.languages[0]) ||
      navigator.language ||
      "";
    const lower = String(nav).toLowerCase();
    if (lower.startsWith("ja")) return "ja";
    if (lower.startsWith("zh")) return "zh";
    return "en";
  }

  let currentLocale = detectInitialLocale();
  const listeners = [];

  function t(key, vars) {
    const table = MESSAGES[currentLocale] || MESSAGES.en;
    const raw = table[key] ?? MESSAGES.en[key] ?? key;
    if (!vars) return raw;
    return raw.replace(/\{(\w+)\}/g, (_, name) => (vars[name] === undefined || vars[name] === null ? "" : String(vars[name])));
  }

  function pad2(n) {
    return String(n).padStart(2, "0");
  }

  function formatRelativeAge(tsMs) {
    if (!tsMs) return { text: "", tone: "" };
    const diffMs = Math.max(0, Date.now() - tsMs);
    const mins = Math.floor(diffMs / 60000);
    const hours = diffMs / 3600000;
    let text;
    if (mins < 1) text = t("time.justNow");
    else if (mins < 60) text = t("time.minutes", { n: mins });
    else if (hours < 24) text = t("time.hours", { n: Math.floor(hours) });
    else text = t("time.days", { n: Math.floor(hours / 24) });

    let tone = "";
    if (hours >= 48) tone = "age-red";
    else if (hours >= 24) tone = "age-orange";
    else if (hours >= 4) tone = "age-amber";
    return { text, tone };
  }

  function formatSnoozeRemaining(untilMs) {
    if (!untilMs) return "";
    const diffMs = untilMs - Date.now();
    if (diffMs <= 0) return t("snooze.soon");
    const mins = Math.ceil(diffMs / 60000);
    if (mins < 60) return t("snooze.inMinutes", { n: mins });
    const hours = Math.round(mins / 60);
    if (hours < 24) return t("snooze.inHours", { n: hours });
    return t("snooze.inDays", { n: Math.round(hours / 24) });
  }

  function formatClock(tsMs) {
    if (!tsMs) return "";
    const d = new Date(tsMs);
    const now = new Date();
    const hm = `${pad2(d.getHours())}:${pad2(d.getMinutes())}`;
    const sameDay =
      d.getFullYear() === now.getFullYear() &&
      d.getMonth() === now.getMonth() &&
      d.getDate() === now.getDate();
    if (sameDay) return hm;
    return t("time.dateClock", {
      month: d.getMonth() + 1,
      monthShort: MONTHS_EN[d.getMonth()],
      day: d.getDate(),
      hm,
    });
  }

  function formatExactTime(tsMs) {
    if (!tsMs) return "";
    const d = new Date(tsMs);
    return `${d.getFullYear()}-${pad2(d.getMonth() + 1)}-${pad2(d.getDate())} ${pad2(d.getHours())}:${pad2(d.getMinutes())}`;
  }

  function formatExactDate(tsMs) {
    if (!tsMs) return "";
    const d = new Date(tsMs);
    return `${d.getFullYear()}-${pad2(d.getMonth() + 1)}-${pad2(d.getDate())}`;
  }

  function localDayIndex(tsMs) {
    const d = new Date(tsMs);
    return Math.floor(Date.UTC(d.getFullYear(), d.getMonth(), d.getDate()) / 86400000);
  }

  function formatDueDate(dueAtMs) {
    if (!dueAtMs) return { text: "", tone: "", overdue: false, exactDate: "" };
    const diffDays = localDayIndex(dueAtMs) - localDayIndex(Date.now());
    const d = new Date(dueAtMs);
    const exactDate = formatExactDate(dueAtMs);
    const shortMD = `${pad2(d.getMonth() + 1)}/${pad2(d.getDate())}`;
    if (diffDays < 0) {
      return {
        text: diffDays === -1 ? t("due.yesterday") : shortMD,
        tone: "due-overdue",
        overdue: true,
        exactDate,
      };
    }
    if (diffDays === 0) {
      return { text: t("due.today"), tone: "due-today", overdue: false, exactDate };
    }
    if (diffDays === 1) {
      return { text: t("due.tomorrow"), tone: "due-tomorrow", overdue: false, exactDate };
    }
    return { text: shortMD, tone: "due-future", overdue: false, exactDate };
  }

  function applyDOM(root = document) {
    document.documentElement.lang = HTML_LANG[currentLocale] || "en";
    document.title = t("page.title");

    for (const el of root.querySelectorAll("[data-i18n]")) {
      el.textContent = t(el.getAttribute("data-i18n"));
    }
    for (const el of root.querySelectorAll("[data-i18n-placeholder]")) {
      el.placeholder = t(el.getAttribute("data-i18n-placeholder"));
    }
    for (const el of root.querySelectorAll("[data-i18n-tip]")) {
      el.setAttribute("data-tip", t(el.getAttribute("data-i18n-tip")));
    }
    for (const el of root.querySelectorAll("[data-i18n-aria]")) {
      el.setAttribute("aria-label", t(el.getAttribute("data-i18n-aria")));
    }
    for (const btn of root.querySelectorAll(".lang-btn[data-lang]")) {
      const active = btn.dataset.lang === currentLocale;
      btn.classList.toggle("active", active);
      btn.setAttribute("aria-pressed", String(active));
    }
  }

  function setLocale(next, options = {}) {
    const normalized = normalizeLocale(next);
    if (!normalized) return currentLocale;
    const changed = normalized !== currentLocale;
    currentLocale = normalized;

    if (options.persist !== false) {
      try {
        window.localStorage.setItem(STORAGE_KEY, normalized);
      } catch {
        // ignore storage errors
      }
      try {
        const url = new URL(window.location.href);
        if (url.searchParams.has("lang")) {
          url.searchParams.set("lang", normalized);
          window.history.replaceState(null, "", url.toString());
        }
      } catch {
        // ignore history errors
      }
    }

    applyDOM();
    if (changed) {
      for (const fn of listeners) fn(currentLocale);
    }
    return currentLocale;
  }

  function onChange(fn) {
    if (typeof fn === "function") listeners.push(fn);
  }

  window.MMI18n = {
    SUPPORTED,
    getLocale: () => currentLocale,
    hasUrlOverride: () => Boolean(getUrlLocale()),
    setLocale,
    onChange,
    t,
    applyDOM,
    formatRelativeAge,
    formatSnoozeRemaining,
    formatClock,
    formatExactTime,
    formatExactDate,
    formatDueDate,
  };
})();
