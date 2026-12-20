# Mattermost Helper 使用手册 (End-User Guide / ユーザーガイド)

本地优先的 Mattermost 行动收件箱：将私信、@提及、讨论串回复、广播和自定义规则统一收口为 6 个键盘驱动视图。

> **Quick Start (EN):** Windows: double-click `mm-helper.exe`. macOS/Linux: run `./mm-helper` and open `http://127.0.0.1:8787`. Click the top-left status badge (or **Settings → System**) to switch language (`日本語 / EN / 中文`) and enter your Mattermost URL + PAT, or run with `--demo` to preview offline.
>
> **クイックスタート (JA):** Windows は `mm-helper.exe` をダブルクリック、macOS/Linux は `./mm-helper` を実行して `http://127.0.0.1:8787` を開きます。左上のステータスバッジ（または **設定 → システム**）から言語切替と Mattermost URL / PAT の設定ができます。`--demo` でオフライン体験も可能です。

---

## 1. 启动方式 / Launching

### Windows (`mm-helper.exe`)

- 直接双击 `mm-helper.exe` 启动 **Wails v2 桌面窗口 + Windows 系统托盘**（基于系统内置 WebView2，无需安装额外运行库）。
- 点击窗口关闭按钮会自动最小化到系统托盘，后台保持实时 WebSocket 监听：
  - **左键托盘图标**：恢复主窗口
  - **右键托盘图标**：立即同步 (`Sync Now` / `今すぐ同期`)、静音模式 (`Quiet Mode` / `サイレントモード`，隐藏未读红点)、退出 (`Quit` / `終了`)
- 支持命令行参数（在 PowerShell / CMD 中运行）：

```powershell
.\mm-helper.exe --demo                  # 离线演示模式（内置多语言示例数据，零网络请求）
.\mm-helper.exe --headless              # 无桌面窗口，仅启动本地 Web 服务
.\mm-helper.exe --port 8787             # 指定本地监听端口（桌面模式默认自动分配空闲端口）
.\mm-helper.exe --data-dir D:\mm-data   # 指定本地数据与配置目录
```

### macOS / Linux (`./mm-helper`)

解压后在终端中运行，然后在浏览器打开 `http://127.0.0.1:8787`：

```bash
./mm-helper                             # 默认监听 http://127.0.0.1:8787
./mm-helper --demo                      # 离线演示模式
./mm-helper --port 9090 --data-dir ./my-data
```

- **macOS Gatekeeper 提示无法打开时**，先移除隔离属性再运行：

```bash
xattr -d com.apple.quarantine ./mm-helper
```

常用 CLI 参数：`--demo`、`--headless`（仅 Windows 桌面版）、`--host`（默认 `127.0.0.1`）、`--port`（默认 `8787`）、`--data-dir`（默认程序同目录 `data/`）。

---

## 2. 配置连接与语言 / Configuration

### 方式 A：界面配置（推荐 / Recommended）

1. 在 Mattermost 网页/客户端中生成 **Personal Access Token (PAT)**：`Profile → Security → Personal Access Tokens → Create Token`（如未开启，请联系管理员在 System Console 启用）。
2. 启动本程序后，点击左上角状态徽章，或打开 **设置 → 系统设置** (`Settings → System` / `設定 → システム`)：
   - 切换界面语言：**日本語 / EN / 中文**（实时生效并自动保存）
   - 填入 **服务器地址 (`MM_URL`)** 与 **Personal Access Token (`PAT`)** 并保存
3. 凭据以 `0600` 权限保存在本地 `data/connection.json` 中，保存后立即热重载连接，无需重启程序。

### 方式 B：`.env` 文件配置（适合代理 / 证书 / 固定参数）

将压缩包内附带的 `.env.example` 复制为程序同目录下的 `.env` 并按需修改（若同时在界面「系统设置」中保存过连接，界面配置优先于 `.env`）：

| 变量 | 说明 | 示例 |
| --- | --- | --- |
| `MM_URL` | Mattermost 服务器地址 | `https://mattermost.example.com` |
| `MM_TOKEN` | Personal Access Token | `your-pat-token` |
| `HTTP_PROXY` / `HTTPS_PROXY` / `NO_PROXY` | 企业代理设置（Go HTTP/WebSocket 客户端自动识别） | `http://proxy.internal:8080` |
| `SSL_CERT_FILE` | 内网自签 CA 根证书路径（PEM） | `/etc/ssl/certs/corp-ca.pem` |
| `MM_VERIFY_SSL` | 是否校验 TLS 证书（默认 `true`，仅最后手段设为 `false`） | `true` |
| `MM_HOST` / `MM_PORT` | 监听地址与端口（默认 `127.0.0.1:8787`） | `8787` |
| `MM_DATA_DIR` | 本地数据库与配置目录（默认 `./data`） | `./data` |
| `MM_DEMO` | 设为 `1`/`true` 启动离线演示模式 | `0` |

---

## 3. 核心工作流 / Core Workflows

### 6 个收件箱状态 (Inbox States)

| # | 中文 | English | 日本語 | 用途 |
| --- | --- | --- | --- | --- |
| `1` | **待回复** | Reply | 要返信 | 私信、@提及、已参与讨论串的新回复 |
| `2` | **任务** | Tasks | タスク | 需要持续处理的事项（回复消息后不会自动关闭） |
| `3` | **等待对方** | Waiting | 返信待ち | 等待他人答复；超过设定超时时间自动标橙提醒 |
| `4` | **仅知悉** | FYI | 共有 | `@all`/`@channel`/`@here` 广播通知，支持一键清空与自动归档 |
| `5` | **已延后** | Snoozed | スヌーズ | 暂时隐藏（`+2h` / `+4h` / 明早 9:00），到点自动回到原列表 |
| `6` | **已完成** | Done | 完了 | 已回复闭环或手动归档的消息 |

### 统一触发规则 (Trigger Rules)

在 Mattermost 给消息贴 **Emoji 反应**，**或**在自己的回复中包含**关键词 / 行内 `:emoji:`**（无论在 Mattermost 还是本程序内回复），均可自动流转卡片。可在 **设置 → 触发规则** 中自定义：

| Emoji（反应或行内 `:emoji:`） | 回复关键词（满足任一即可） | 默认动作 |
| --- | --- | --- |
| `:pushpin:` | `我看下`、`確認します` | 转为 **任务** (`task`) |
| `:hourglass_flowing_sand:` | `麻烦确认`、`お願いします` | 移至 **等待对方** (`waiting`) |
| `:alarm_clock:` | `明天再看`、`明日確認` | **延后** 4 小时 (`snooze`) |
| `:white_check_mark:` | — | 标为 **已完成** (`done`) |

- **主动发帖自动追踪**：默认开启「主动发帖命中『等待对方』时自动追踪」——在频道发起新消息并命中 `Waiting` 规则时，会自动创建「等待对方」卡片。
- **回复框实时预览**：在详情抽屉输入回复时，若内容命中规则会即时显示提示（如 `命中「我看下」→ 转为任务`）。

### 高效操作要点

- **直接回复与完整讨论串**：在右侧详情抽屉按 `⌘/Ctrl + Enter` 直接发送到 Mattermost 原对话（内置零重试防重复发送保护）；点击 **加载完整讨论串** (`Load full thread` / `スレッド全体を読み込む`) 可按需拉取完整历史消息。
- **任务截止日期**：在任务详情中一键选择 **今天 / 明天 / 本周** 或自定义日期，任务列表按「已逾期优先 → 截止日期」自动排序。
- **内联筛选与搜索**：点击列表或抽屉中的 `#频道` 或 `标签` 芯片即可即时筛选，按 `/` 快速全文搜索。
- **5 秒一键撤销**：单条状态切换或批量清空「仅知悉」后，底部提示栏支持 5 秒内点击撤销或按 `z` 恢复。

---

## 4. 键盘快捷键 / Keyboard Shortcuts

| 按键 | 中文 | English | 日本語 |
| --- | --- | --- | --- |
| `j` / `k` 或 `↑` / `↓` | 上下选择 | Navigate up / down | 上下に移動 |
| `Enter` | 查看详情 | Open details | 詳細を開く |
| `o` | 在 Mattermost 打开 | Open in Mattermost | Mattermost で開く |
| `t` | 转为任务 | Move to Tasks | タスクにする |
| `w` | 标为等待对方 | Mark as Waiting | 返信待ちにする |
| `s` | 延后提醒（默认时长） | Snooze | スヌーズ |
| `e` | 标为已完成 | Mark as Done | 完了にする |
| `z` | 撤销上次操作（5 秒内） | Undo (within 5s) | 元に戻す (5秒以内) |
| `⌘/Ctrl + Enter` | 发送回复 / 保存私密备注 | Send reply / Save note | 返信送信・メモ保存 |
| `/` | 聚焦搜索框 | Focus search | 検索にフォーカス |
| `1` – `6` | 切换 6 个收件箱视图 | Switch inbox views | ビューを切り替え |
| `?` | 打开用法与快捷键弹窗 | Open guide & shortcuts | 使い方とショートカット |
| `Esc` | 关闭弹窗、搜索或详情面板 | Close modal / drawer | パネルを閉じる |

---

## 5. 数据与隐私安全 / Data & Privacy

- **纯本地运行**：服务默认仅绑定 `127.0.0.1` 并启用同源 CSRF 防护与严格 CSP；所有前端资源内嵌在单文件中，**无任何外部 CDN、字体或遥测上报**，除您配置的 Mattermost 服务器外不发起任何外网请求。
- **本地文件位置**（默认位于程序同目录 `data/`，可通过 `--data-dir` / `MM_DATA_DIR` 修改）：
  - `data/mm_helper.db` — SQLite 本地消息、状态、标签、截止日期与私密备注数据库
  - `data/settings.json` — 触发规则、VIP/静音过滤、超时配置与界面语言
  - `data/connection.json` — 界面保存的 Mattermost 服务器地址与 PAT（权限 `0600`）
- **安全提醒**：请勿将 `.env` 或 `data/connection.json` 分享给他人或提交至代码仓库（两者包含您的个人访问令牌）。
