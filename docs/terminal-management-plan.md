# 终端管理 — C 方案（服务端 SSH 代理）重构方案

> 状态：**P1 已落地（C0–C2 主要项，2026-11-15）**；**同日二次修订移除了 P0「本地命令控制台」（`kind=local`）**，终端只保留交互 PTY。C 方案的 SSH 目标、PTY、SSE 增量、输入/尺寸/控制权与 xterm 视图已实现；另新增内置本机目标（服务端主机 PTY，无需配置，见 [§16.5](#165-补充内置本机交互终端2026-11-15)）。实现记录与差异见 [§16](#16-实施记录c0c22026-11-15)，移除记录见 [§16.6](#166-移除本地命令控制台kindlocal2026-11-15)。
>
> 范围：**跨端**。服务端 `internal/terminal`、`internal/backend`、`internal/server`、`internal/proto`、`internal/pubsub`；桌面端 `desktop/src/views/terminal/`、`desktop/src/i18n.js`、`desktop/src/index.html`、`desktop/src/vendor/xterm/`。**P1 不改 `desktop/src-tauri/`**（SSE 走已有转发，HTTP 走 `agent_http_request`）。
>
> 导航：[§1 结论](#1-背景与结论) → [§6 API](#6-api-契约) → [§11 实施](#11-分阶段实施与工作量) → [§12 决策](#12-决策结论已拍板)。
>
> **一页结论**：
> 1. 终端只保留**交互 PTY**（`kind=pty`）：内置本机目标 `local` 在服务端主机直接开 PTY，SSH 目标在目标机 PTY 中运行 shell；原 P0「本地命令控制台」（`kind=local`，mvdan/sh 非交互，`exec`/`interrupt`）已移除（§16.6）。
> 2. 目标机由服务端文件 `terminal-targets.json` 配置；创建请求只允许引用 `target_id`，**不接受任意 host/凭据**，避免把服务端变成开放代理。
> 3. 服务端用 `golang.org/x/crypto/ssh` 建连 → `RequestPty` → 目标机 shell；输出走 **SSE**（base64 字节块），输入/尺寸走 **POST**；P1 不新增 Rust 依赖。
> 4. 前端 vendor **xterm.js 6.0.0 + addon-fit 0.11.0 + addon-webgl 0.19.0**（MIT，ESM），所有终端会话统一用 xterm 渲染（WebGL 不可用时回退 DOM；本地命令控制台的输出 pane 已随该功能一起移除）。
> 5. 单控制者租约（5min，前端 60s 心跳），其他客户端只读；断线保留 scrollback；SSH `open` 会话不按空闲回收。
> 6. 新增 capability `terminal_ssh_v1`；桌面端要求 `terminal_v1` + `terminal_ssh_v1` 同时存在，缺失时整页提示升级（不再有只读本地控制台的降级路径）。
>
> **成本**：C0+C1+C2（P1）= **12–16 人日**；最小裁剪（单目标 + 无私钥密码 + 无租约）= 8–10 人日；C3 可选项 +5–8 人日。

## 目录

- [1. 背景与结论](#1-背景与结论)
- [2. 现状与复用边界](#2-现状与复用边界)
- [3. 目标架构](#3-目标架构)
- [4. 领域模型与重构](#4-领域模型与重构)
- [5. 目标机与凭据](#5-目标机与凭据)
- [6. API 契约](#6-api-契约)
- [7. 服务端实现要点](#7-服务端实现要点)
- [8. 桌面端设计](#8-桌面端设计)
- [9. UI / 交互](#9-ui--交互)
- [10. 安全与风险](#10-安全与风险)
- [11. 分阶段实施与工作量](#11-分阶段实施与工作量)
- [12. 决策结论（已拍板）](#12-决策结论已拍板)
- [13. 测试与验收](#13-测试与验收)
- [14. 文档同步](#14-文档同步)
- [15. 修订记录](#15-修订记录)
- [16. 实施记录（C0–C2，2026-11-15）](#16-实施记录c0c22026-11-15)
- [17. 输入延迟打点（2026-11-16）](#17-输入延迟打点2026-11-16)

---

## 1. 背景与结论

### 1.1 C 方案是什么

C 方案不是「让前端说 SSH」，而是：

```
桌面端（HTTP/SSE） → tigerAgent 服务端 → SSH 客户端 → 目标机 sshd → PTY shell
```

SSH 只发生在**服务端到目标机**这一段。桌面端继续使用现有 TCP + TLS 1.3 + SPKI pin + bearer token 连接服务端，因此：

- 不需要在 Rust 侧引入 SSH 客户端、不需要第二套主机密钥/密码/公钥分发；
- 不需要把桌面端改成「SSH 客户端」；
- 目标机不需要能被桌面端直接访问（NAT/防火墙友好），只要服务端可达；
- 但也不会让 OpenSSH / VS Code Remote-SSH 直接连进来——那是 B 方案的能力。

### 1.2 为什么选 C 而不是 B

| 维度 | B：服务端内嵌 SSH server，前端当 SSH 客户端 | C：服务端当 SSH 客户端连目标机 |
| --- | --- | --- |
| SSH 所在段 | 前端 ↔ 服务端 | 服务端 ↔ 目标机 |
| 前端改动 | Rust 加 `russh` + host key pin + Tauri 事件桥 + xterm | 仅前端 xterm + SSE/POST；Rust 零改动 |
| 认证/信任 | 新增 SSH host key + 用户认证，与现有 TLS pin/token 两套 | 复用现有 token/pin；新增目标机凭据 |
| 会话管理 | SSH 协议不提供列表/限额/按 workspace 归属/审计，要在 sshd 上重建 | 直接复用 `terminal.Manager`、workspace 生命周期、限额、审计骨架 |
| 断线保活 | SSH 断开即结束，需要 tmux 或自研 attach | 服务端持有 SSH 连接，可保留缓冲与状态 |
| 标准客户端 | ✅ OpenSSH / PuTTY / VS Code Remote-SSH / scp | ❌ 只有桌面 App 可用 |
| 新增入站端口 | 需要（暴力破解/暴露面） | 不需要（只新增出站 SSH） |
| 成本 | 20–30 人日 | 12–16 人日 |

结论：**C 是「在桌面端管理远程主机」的功能方案，B 是「把服务端变成 SSH 主机」的平台方案。** 当前产品目标是前者；若未来明确要支持外部 SSH 客户端，再单独立项 B，而不是现在把前端传输换掉。

### 1.3 本期范围

| 编号 | 内容 | 端 |
| --- | --- | --- |
| C0 | 目标机文件 + 校验 + 列表/脱敏；SSH 拨号/认证/host key；单元测试 | 服务端 |
| C1 | SSH PTY 会话、输出 SSE、输入/尺寸端点、`terminal_ssh_v1`；xterm 视图 | 服务端 + 桌面端 |
| C2 | 单控制者租约、断线状态、错误 UX、审计、文档、手测 | 跨端 |
| C3（可选） | 目标 CRUD UI、连接测试、ssh-agent、WebSocket、本地 PTY 统一、会话录制 | 另行审核 |

### 1.4 非目标

1. **删除非交互命令控制台**：`kind=local` 及其 `exec`/`interrupt`/轮询路径已移除（2026-11-15，§16.6）；终端只保留交互 PTY。
2. **不做 SSH server / 不接受外部 SSH 客户端**（B 方案，见 §1.2）。
3. **不做端口转发、SFTP、ProxyJump、X11、agent forwarding**：只开 `session` 通道跑 shell，少一个攻击面。
4. **不做任意 host**：创建终端必须引用配置里的 `target_id`；不能由 HTTP 请求临时指定 `user@host`。
5. **不做命令级审计/录制**：交互式 PTY 是字节流，只记录连接元数据（§10）。
6. **不做多用户/ACL**：沿用单 bearer token；token 持有者可打开任意已配置目标（与现有 RCE 等价，§10）。
7. **不改 TUI**：终端页只在桌面端。
8. **P1 不改 `desktop/src-tauri/`**：若后续输入延迟不达标，再按 §8.8 评估 WebSocket。

---

## 2. 现状与复用边界

### 2.1 已落地 P0（代码事实）

| 模块 | 事实 | C 方案处理 |
| --- | --- | --- |
| `internal/terminal/manager.go` | 按 workspace 的会话表、8/32 双上限、janitor 空闲回收、`CloseWorkspace`/`CloseAll` | **保留**，会话增加 `kind` 与 `ssh` 后端 |
| `internal/terminal/session.go` | 持久 `*shell.Shell`、单飞 `Exec`、`runningCommand`、`[exit N]`/`[timeout]` 系统块 | **保留为 `local` 后端**；`Session` 改成门面（§4） |
| `internal/terminal/output.go` | 分块环形缓冲、单调 `seq`、`first_seq`/`truncated`、`stream` 三值 | **保留**；SSH 块增加 `encoding=base64` |
| `internal/terminal/errors.go` | `[terminal:*]` / `[shelljob:*]` sentinel | **扩展**（目标、输入、只读、SSH 错误） |
| `internal/backend/terminal.go` | `List/Create/Exec/Output/Interrupt/Delete` + shell-jobs 三个端点 | **扩展**：目标列表、输入、尺寸、租约；`exec` 仅 local |
| `internal/server/terminal.go` | 6 条终端路由 + 3 条作业路由 | **扩展**：新增 5 条路由（§6） |
| `internal/proto/terminal.go` | `TerminalInfo/Output/Chunk/...` | **扩展**：`kind`、`target_*`、`encoding`、`cols/rows`、controller |
| `internal/server/proto.go` | `handleError` 已映射 `terminal.Err*`（403/404/409） | **扩展** 400/413/429/502 |
| `internal/server/events.go` | `wrapEvent` 是类型 switch，未知类型丢弃并 `slog.Warn` | **新增** `terminal_event` case |
| `internal/pubsub` | `Publish` 有损、`PublishMustDeliver` 有界阻塞；`app.SendEvent` 走 `Publish` | 终端事件按**有损**设计，前端用游标兜底（§7.6） |
| `internal/app/app.go` | shutdown 已 `terminal.GetManager().CloseAll` | **保留** |
| `desktop/src/views/terminal/*` | 轮询（运行 400ms/空闲 2s）、ANSI 剥离、输入行、作业面板 | **拆分**为 console + pty（§8） |
| `desktop/src-tauri/src/pages/agent.rs` | `agent_http_request` 成功判定 2xx；`forward_sse_events` 自带断线重连；`create_workspace` 启动 SSE | **零改动**，直接复用 |
| `desktop/src/index.html` | 底部 TAB 含 `终端`；无 xterm | 加 xterm CSS 链接；TAB 不变 |
| `desktop/src-tauri/tauri.conf.json` | `csp: null` | 无需放行；P1 不改 |
| `desktop/src/vendor/` | 只有 `pdfjs`，用动态 `import()` 加载 `.mjs` | 新增 `xterm/`，沿用同一模式 |
| `desktop/package.json` | 无前端运行时依赖；`pnpm typecheck` | 不新增 npm 依赖；xterm 只 vendor |

依赖变化：服务端新增 `golang.org/x/crypto`（`ssh` + `ssh/knownhosts`）与 `github.com/aymanbagabas/go-pty`（服务端主机 PTY：Unix `creack/pty`、Windows ConPTY），纯 Go、无 CGO；SSH 目标机 PTY 仍由目标机提供。

### 2.2 传输与鉴权（不变）

- 桌面端只通过 TCP + TLS 1.3 连服务端；服务端身份用 ECDSA P-256 SPKI pin，客户端用 `Authorization: Bearer`（`docs/tcp-tls-ecdsa.md`）。
- 桌面端所有 HTTP 走 Rust `agent_http_request`，因为 WebView 不能 pin 自签证书、不能开原始 TCP（`desktop/src-tauri/src/common/agent_http.rs`）。
- SSE 由 Rust 建立并逐条 emit `agent-sse-event`，payload `{type, data:{type,payload}, workspace_id}`；前端必须读 `evt.data.type`。
- 终端会话端点全部在 `isPublicPath` 白名单之外，自动受 token 保护。

### 2.3 现状边界（C 不改变）

- 终端命令/SSH 登录以**服务端进程用户**身份执行；`kind=ssh` 的远端身份是目标机用户，两者都不是沙箱。
- 终端与 agent 是两条执行路径：终端的操作**不进** `filetracker`、不进撤销快照、不写会话消息；SSH 目标机上的改动更是完全在服务端文件系统之外。
- agent 的 `bash` 工具仍套用 deny-list（`internal/shell/denylist.go` 含 `ssh`）；C 方案只改变终端页，不改变 agent 工具权限。
- 服务端重启后本地会话与 SSH 连接全部丢失（不持久化）。

---

## 3. 目标架构

### 3.1 数据流

```
┌──────────────────────────── 桌面端（Tauri WebView） ────────────────────────────┐
│ #/terminal 视图                                                                │
│  ┌─ local 会话 ─────────────────┐   ┌─ ssh 会话 ─────────────────────────────┐ │
│  │ 输出 pane + 输入行            │   │ xterm.js 6 + addon-fit                │ │
│  │ POST exec / GET output 轮询   │   │ POST input/resize + SSE terminal_event│ │
│  └──────────────┬───────────────┘   └───────────────┬───────────────────────┘ │
│                 │ invoke agent_http_request          │ listen agent-sse-event  │
└─────────────────┼────────────────────────────────────┼──────────────────────────┘
                  │ HTTP/1.1 over TLS 1.3（pin + token）│ SSE
┌─────────────────▼────────────────────────────────────▼──────────────────────────┐
│ 服务端 internal/server                                                          │
│  /v1/terminal-targets（全局）   /v1/workspaces/{id}/terminals…（workspace 域）    │
│         │                                │                                      │
│         ▼                                ▼                                      │
│  backend/terminal_targets.go      backend/terminal.go                           │
│  读 terminal-targets.json          ├─ terminal.Manager                          │
│  校验/脱敏/env 展开                │    ├─ Session(kind=local) → shell.Shell     │
│                                    │    └─ Session(kind=ssh) → x/crypto/ssh     │
│                                    │         → target sshd → PTY shell          │
│                                    └─ pubsub terminal_event → workspace SSE     │
└─────────────────────────────────────────────────────────────────────────────────┘
```

### 3.2 关键数据流

1. **创建**：`POST /terminals {kind:"ssh", target_id, cols, rows, client_id}` → 后端读目标配置 → `ssh.Dial` + host key 校验 + 认证 → `RequestPty` → `Shell()` → 返回 201（含 `id/state=open`）。这些步骤同步完成，失败直接返回 502，不产生“半连接”会话。
2. **输出**：PTY stdout/stderr → `ptyWriter`（4KiB 或 16ms flush）→ 环形缓冲 `seq++` → `terminal_event` 推 workspace SSE；前端按 `seq` 去重，断线后用 `GET output?after=` 补齐。
3. **输入**：xterm `onData` → 前端单飞队列（最多一个在途 POST）→ base64 `POST input` → 服务端有界队列 → SSH stdin。
4. **尺寸**：FitAddon/ResizeObserver → 100ms 防抖 → `POST resize` → `ssh.Session.WindowChange(rows, cols)`。
5. **关闭**：`DELETE /terminals/{tid}` → 关 channel/client → 会话移除；workspace teardown 与进程 shutdown 走同一路径。
6. **断线**：SSH 连接错误 → 会话保留 scrollback，`state=disconnected`；P1 的「重连」= 用同一 target/name 新建会话（P2 再做原地重连）。

---

## 4. 领域模型与重构

### 4.1 `Session` 改成门面

现有 `Session` 同时承担「本地 shell 状态 + 输出缓冲 + 单飞执行」。C 方案保留输出缓冲/序号/元数据，把执行部分抽成后端：

```go
// internal/terminal/session.go
type Session struct {
    id, name, workspaceID string
    kind                  Kind // local | ssh
    out                   *outputBuffer
    backend               sessionBackend

    mu        sync.Mutex
    state     string
    controller string
    // ... 现有 createdAt/lastActive/closing 等
}

type sessionBackend interface {
    Kind() Kind
    // Start 只在 Create 时调用：local 为 no-op；ssh 完成拨号/认证/PTY。
    Start(ctx context.Context) error
    // Exec 仅 local。
    Exec(ctx context.Context, command string, stdout, stderr io.Writer, timeout time.Duration) error
    // Write/Resize 仅 ssh。
    Write(p []byte) (int, error)
    Resize(cols, rows int) error
    // Interrupt 仅 local；ssh 的 Ctrl+C 是输入字节。
    Interrupt() bool
    Info() backendInfo
    Close(ctx context.Context) error
}
```

- `localBackend`：把现有 `shell.Shell`、`pendingWriter`、`run()` 原样搬过去，行为不变。
- `sshBackend`：持有 `*ssh.Client`、`*ssh.Session`、stdin writer、输入队列、keepalive goroutine、exit 结果。
- `CreateOptions` 增加 `Kind`、`Target`、`Cols/Rows`、`Notify`；`Manager.Create` 先做配额检查/预占，**在锁外**执行 `backend.Start`，成功后再注册会话，失败释放预占——SSH 拨号（最长 10s）不能持有 manager 全局锁。
- `Session` 的方法按 `kind` 分发；不支持的组合返回 `ErrNotSupported`（HTTP 409），不静默成功。

### 4.2 状态

| kind | 状态 | 说明 |
| --- | --- | --- |
| `local` | `idle` / `running` | 与 P0 一致；`running_command`、`timed_out` 有效 |
| `ssh` | `open` | SSH 连接与远端 shell 存活 |
| `ssh` | `exited` | 远端 shell 退出（`exit_code` 有效），scrollback 保留，等用户关闭 |
| `ssh` | `disconnected` | 传输断开（网络/目标机重启/keepalive 失败），scrollback 保留 |

`Info` 新增字段：

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `kind` | `"local" \| "ssh"` | 默认 `local`（兼容旧桌面） |
| `target_id` | string | 仅 ssh |
| `target_label` | string | `user@host:port`，仅展示，不含密钥 |
| `cols` / `rows` | int | 仅 ssh；最近一次 resize |
| `controller_client_id` | string | 仅 ssh；当前控制者，空表示无人持有 |
| `connected_at` | string? | 仅 ssh |
| `last_exit_code` | int? | ssh 退出码（复用现有字段） |

### 4.3 限额与常量

| 常量 | 值 | 说明 |
| --- | --- | --- |
| `ScrollbackBytes` | 1 MiB | 沿用；超出丢最旧块并置 `truncated` |
| `MaxSessionsPerWorkspace` / `MaxSessionsTotal` | 8 / 32 | 沿用；local 与 ssh 合计 |
| `ChunkBytes`（local） | 16 KiB | 沿用 |
| `PTYChunkBytes` | 4 KiB | SSH 交互块上限，保证低延迟 |
| `PTYFlushInterval` | 16 ms | SSH 输出 flush；本地仍是 200ms |
| `PTYMaxEventsPerSecond` | 30 | 每会话输出事件预算；超预算合并到下一次 flush，避免打爆 workspace SSE |
| `InputQueueBytes` | 64 KiB | 每会话 SSH stdin 待写队列；满则 429 |
| `DialTimeout` | 10s | TCP + SSH 握手 |
| `KeepaliveInterval` | 30s | `keepalive@openssh.com`，连续 3 次失败断开 |
| `ControllerLease` | 5 min | 控制者租约；输入/尺寸/attach 续期，前端每 60s 心跳一次 |
| `ControllerHeartbeat` | 60s | 前端在 SSH 会话激活期间定期 `POST attach` 续期 |
| `IdleTimeout`（janitor） | 30 min | 只回收 `exited`/`disconnected`，`open` 永不回收 |
| `MinOutputLimitBytes` / `MaxOutputLimitBytes` | 16 KiB / 1 MiB | 沿用 |
| `MaxTargets` | 64 | 目标文件规模上限，防止误配巨型文件 |

SSH `open` 会话**不按空闲回收**（用户可能长时间开着 vim/top）；总数上限与手动关闭兜底。`exited`/`disconnected` 才走 janitor。

### 4.4 文件级重构清单

| 文件 | 动作 |
| --- | --- |
| `internal/terminal/session.go` | 改为门面（元数据/输出/租约/状态）；搬走 `run()` |
| `internal/terminal/local.go`（新） | 现有 `shell.Shell` 执行逻辑 |
| `internal/terminal/ssh.go`（新） | 拨号、host key、认证、PTY、输入队列、resize、keepalive、退出 |
| `internal/terminal/target.go`（新） | 纯数据结构 `Target`（不 import config/backend） |
| `internal/terminal/events.go`（新） | `Event{TerminalID, Kind, Chunk, State, ExitCode, Message}` |
| `internal/terminal/errors.go` | 新增 sentinel（§6.7） |
| `internal/backend/terminal_targets.go`（新） | 读 `terminal-targets.json`、校验、env 展开、脱敏 |
| `internal/backend/terminal.go` | 新增 targets/input/resize/attach 方法；`exec` 仅 local |
| `internal/server/terminal.go` | 新增 handler；现有 handler 基本不动 |
| `internal/server/server.go` | 注册 5 条新路由 |
| `internal/server/proto.go` | `handleError` 新增 400/413/429/502 |
| `internal/server/events.go` | `wrapEvent` 新增 `terminal_event` |
| `internal/pubsub/events.go` | 新增 `PayloadTypeTerminalEvent` |
| `internal/proto/terminal.go` | 扩展 DTO（§6） |
| `desktop/src/views/terminal/api.js` | targets/input/resize/attach |
| `desktop/src/views/terminal/store.js` | 拆出 console 状态；kind 分支 |
| `desktop/src/views/terminal/console.js`（新） | 现有命令控制台逻辑 |
| `desktop/src/views/terminal/pty.js`（新） | xterm 生命周期、输入队列、SSE、resize |
| `desktop/src/views/terminal/render.js` | 按 kind 切换渲染器 |
| `desktop/src/views/terminal/template.js` | 目标机选择、SSH 会话行 |
| `desktop/src/views/terminal/ui.js` | 只读/接管/重连/快捷键 |
| `desktop/src/views/shared/clipboard.js` | 补 `readText()`（Web Clipboard → `clipboard_read_text` 原生回退），供 xterm 粘贴复用 |
| `desktop/src/index.html` | 加 xterm CSS 链接；TAB 不变 |
| `desktop/src/vendor/xterm/`（新） | `xterm.mjs`、`xterm.css`、`addon-fit.mjs`、`addon-webgl.mjs`、`LICENSE` |
| `desktop/src/i18n.js` | 中英文词条 |

---

## 5. 目标机与凭据

### 5.1 存储位置

**不复用** `tigerAgent.json`，避免 workspace 级配置（可能被提交进仓库）带入 SSH 密钥/密码。使用全局数据目录下的独立文件：

```
Windows: %LOCALAPPDATA%\tigerAgent\terminal-targets.json
Linux:   ~/.local/share/tigerAgent/terminal-targets.json
macOS:   ~/Library/Application Support/tigerAgent/terminal-targets.json
```

- 目录权限沿用数据目录 0700；文件 **0600**（Windows 上尽力而为，文档说明）。
- 文件不存在 = 没有目标（不是错误）。
- 每次 `GET /v1/terminal-targets` / 创建 SSH 会话时读取（文件很小，不做缓存/热加载复杂度）；P2 CRUD 用临时文件 + rename 原子写。
- 解析失败 → `500 [terminal:targets_invalid]`，错误信息只带行/字段，不带密钥值。

### 5.2 文件格式

```json
{
  "version": 1,
  "targets": [
    {
      "id": "prod-web-1",
      "name": "prod-web-1",
      "host": "10.0.0.11",
      "port": 22,
      "user": "deploy",
      "auth": "key",
      "key_path": "~/.ssh/id_ed25519",
      "key_passphrase": "$PROD_SSH_KEY_PASSPHRASE",
      "host_key": "known_hosts",
      "known_hosts_path": "~/.ssh/known_hosts",
      "connect_timeout_seconds": 10,
      "keepalive_seconds": 30
    },
    {
      "id": "legacy",
      "name": "legacy (password)",
      "host": "192.168.1.20",
      "port": 22,
      "user": "root",
      "auth": "password",
      "password": "$LEGACY_SSH_PASSWORD",
      "host_key": "pin",
      "host_key_fingerprint": "SHA256:xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx",
      "disabled": false
    }
  ]
}
```

### 5.3 字段与校验

| 字段 | 必填 | 规则 |
| --- | --- | --- |
| `id` | 是 | `[a-z0-9][a-z0-9_-]{0,63}`，全局唯一 |
| `name` | 否 | 展示名；默认 `id` |
| `host` | 是 | 主机名/IP；**不含** scheme、端口、路径、`@`、空格/控制字符；IPv6 展示时加方括号 |
| `port` | 否 | 1–65535，默认 22 |
| `user` | 是 | 非空，不含空格/控制字符 |
| `auth` | 否 | `key`（默认）\| `password`；P2 加 `agent` |
| `key_path` | auth=key 时必填 | 支持 `~`；服务端进程用户可读；Unix 上权限过宽只告警不拒绝 |
| `key_passphrase` | 否 | 支持 `$VAR` / `$(cmd)` 展开；不落日志、不回 API |
| `password` | auth=password 时必填 | 同上 |
| `host_key` | 否 | `known_hosts`（默认）\| `pin` \| `insecure` |
| `known_hosts_path` | 否 | 默认 `~/.ssh/known_hosts`；`known_hosts` 模式必填或默认存在 |
| `host_key_fingerprint` | host_key=pin 时必填 | `SHA256:...`；与 `ssh.FingerprintSHA256` 比较 |
| `connect_timeout_seconds` | 否 | 1–60，默认 10 |
| `keepalive_seconds` | 否 | 0（关闭）或 10–300，默认 30 |
| `disabled` | 否 | true 时列表可见、创建返回 403 |

### 5.4 凭据展开与脱敏

- `password` / `key_passphrase` 使用现有 `config.VariableResolver` 语义（与 provider `api_key`、MCP env 一致）：支持 `$ENV` 与 `$(cmd)`；**不要**在文件里写明文长期凭据，推荐环境变量。展开后为空的必填密钥按文件非法处理（500 `[terminal:targets_invalid]`，message 带 target id/字段），避免用空密码反复尝试。
- 目标列表只返回：`id/name/host/port/user/auth/host_key/disabled`；**不返回** `key_path`、`known_hosts_path`、`password`、`key_passphrase`、`host_key_fingerprint`（指纹单独在 P2 的信任接口里给）。
- 审计日志只记录 `target_id`、`host`、`user`、`client_id`；不记录密码/密钥/指纹。
- 错误信息：认证失败只写 `[terminal:ssh_auth] authentication failed for target <id>`，不带上游原始报文（避免把目标机 banner/用户名枚举细节回给客户端；详细原因写服务端日志，脱敏后）。

### 5.5 为什么不做「请求里带 host」

若 `POST /terminals` 接受任意 `host/user/password`，任何 token 持有者都能把服务端当**开放 SSH 代理/跳板**（SSRF/横向移动），而配置文件的修改需要落到服务端主机。P1 只接受 `target_id`，把“能连哪里”收敛到运维可控的文件。

---

## 6. API 契约

### 6.1 capability

- `terminal_v1`：保持现状（本地命令控制台 + shell-jobs）。
- **新增 `terminal_ssh_v1`**：表示 `/v1/terminal-targets`、`kind=ssh`、`input`、`resize`、`attach`、`terminal_event` 全部可用。
- 旧桌面不认 `terminal_ssh_v1` → 只显示本地控制台；新桌面在旧服务端上缺少该 capability → 隐藏「SSH 终端」入口并提示升级，不误报「已关闭」。
- `options.terminal_enabled=false` 时两条 capability 仍返回，但所有终端/目标端点 403 `[terminal:disabled]`（与 P0 一致）。

### 6.2 端点总表

| 方法 | 路径 | 作用 | 状态 |
| --- | --- | --- | --- |
| GET | `/v1/terminal-targets` | 目标机列表（脱敏） | 新增 |
| GET | `/v1/workspaces/{id}/terminals` | 会话列表；`?kind=local\|ssh\|all`，默认 `local` | 扩展 `kind/target/controller` |
| POST | `/v1/workspaces/{id}/terminals` | 创建 local/ssh 会话 | 扩展 |
| POST | `/v1/workspaces/{id}/terminals/{tid}/exec` | 执行命令 | **仅 local**，ssh 409 |
| POST | `/v1/workspaces/{id}/terminals/{tid}/input` | 写入 SSH stdin（base64） | 新增 |
| POST | `/v1/workspaces/{id}/terminals/{tid}/resize` | 窗口尺寸 | 新增 |
| POST | `/v1/workspaces/{id}/terminals/{tid}/attach` | 获取/强制接管控制权 | 新增 |
| DELETE | `/v1/workspaces/{id}/terminals/{tid}/attach` | 释放控制权 | 新增 |
| GET | `/v1/workspaces/{id}/terminals/{tid}/output` | 增量输出（游标） | 扩展 `encoding/state` |
| POST | `/v1/workspaces/{id}/terminals/{tid}/interrupt` | 中断命令 | **仅 local**，ssh 409 |
| DELETE | `/v1/workspaces/{id}/terminals/{tid}` | 关闭会话 | 不变（幂等） |
| GET | `/v1/workspaces/{id}/shell-jobs` | agent 后台作业 | 不变 |
| GET | `/v1/workspaces/{id}/shell-jobs/{jid}` | 作业输出 | 不变 |
| DELETE | `/v1/workspaces/{id}/shell-jobs/{jid}` | 终止作业 | 不变 |

> `kind=local` 的现有请求/响应字段与 P0 一致，权威定义见 `docs/server-api.md` 的「终端与作业接口」章节；本节只展开新增/变化部分。

**兼容性**：`GET /terminals` **默认只返回 `local`**。旧桌面不会看到自己不认识、`exec` 会 409 的 SSH 会话；新桌面在确认 `terminal_ssh_v1` 后用 `?kind=all` 取全部，`?kind=ssh` 只取 SSH。旧服务端会忽略该 query，仍返回 local，不报错。

### 6.3 目标机列表

`GET /v1/terminal-targets` → `200`

```json
{
  "targets": [
    {
      "id": "prod-web-1",
      "name": "prod-web-1",
      "host": "10.0.0.11",
      "port": 22,
      "user": "deploy",
      "auth": "key",
      "host_key": "known_hosts",
      "disabled": false
    }
  ],
  "limits": { "max_targets": 64 }
}
```

- 目标文件不存在 → `{"targets":[],"limits":...}`。
- 目标文件损坏 → `500 [terminal:targets_invalid]`，前端显示“服务端目标机配置有误”。

### 6.4 创建会话

`POST /v1/workspaces/{id}/terminals` → `201`

**SSH**

```json
{
  "kind": "ssh",
  "target_id": "prod-web-1",
  "name": "prod-web-1",
  "cols": 120,
  "rows": 32,
  "client_id": "c-xxxx"
}
```

**本地（兼容旧桌面）**

```json
{ "name": "终端 1", "cwd": "apps/web" }
```

- `kind` 缺省 `local`；`kind=ssh` 必须带 `target_id`，`cwd` 忽略；`kind=local` 带 `target_id` → 400 `[terminal:target_invalid]`。
- `client_id` 可选；带则创建者成为控制者，省略则无人持有（首次 `attach` 决定）。
- `cols/rows` 可选；缺省 80×24，前端挂载后立即 `resize` 校正。

**响应**（两种 kind 共用 `TerminalInfo`）：

```json
{
  "terminal": {
    "id": "t-9",
    "kind": "ssh",
    "name": "prod-web-1",
    "state": "open",
    "target_id": "prod-web-1",
    "target_label": "deploy@10.0.0.11:22",
    "cwd": "",
    "running_command": "",
    "last_exit_code": null,
    "timed_out": false,
    "created_at": "2026-11-15T09:00:00Z",
    "last_active_at": "2026-11-15T09:00:00Z",
    "output_bytes": 0,
    "cols": 120,
    "rows": 32,
    "controller_client_id": "c-xxxx"
  }
}
```

创建 SSH 会话是同步步骤：拨号/认证/PTY 任一失败直接返回错误（§6.7），不会返回一个“连接中”的会话。

### 6.5 输入 / 尺寸 / 控制权

**输入**

```json
POST /v1/workspaces/{id}/terminals/{tid}/input
{ "client_id": "c-xxxx", "encoding": "base64", "data": "G1sySiA=" }
```

- `encoding` 缺省 `utf8`；SSH 前端固定发 `base64`（避免 JSON 破坏非 UTF-8 字节）。
- 解码后单次上限 **64 KiB**；超过 413 `[terminal:input_too_large]`。
- 服务端只入有界队列（64 KiB）就返回 `202 {"accepted":true}`，不等待远端 window；队列满返回 429 `[terminal:input_overflow]`。
- 非控制者 → 409 `[terminal:readonly]`；会话不存在 → 404。

**尺寸**

```json
POST /v1/workspaces/{id}/terminals/{tid}/resize
{ "client_id": "c-xxxx", "cols": 120, "rows": 32 }
```

- `cols/rows` 1–1024；非法 400 `[terminal:resize_invalid]`。
- 非控制者 409 `[terminal:readonly]`；成功 `202 {"cols":120,"rows":32}`。

**控制权**

```json
POST /v1/workspaces/{id}/terminals/{tid}/attach
{ "client_id": "c-xxxx", "force": false }
```

- 空闲或租约过期 → 200 `{ "terminal_id":"t-9", "controller_client_id":"c-xxxx", "expires_at":"..." }`。
- 被他人持有且 `force=false` → 409 `[terminal:readonly]`，message 带当前控制者 id。
- `force=true` → 抢占（不区分用户；token 等价 RCE，见 §10）。
- `DELETE .../attach?client_id=c-xxxx`：控制者释放；非控制者调用返回 204（幂等），不误伤当前控制者。
- 租约 **5 min**，由 `input`/`resize`/`attach` 续期；前端在 SSH 会话激活期间每 **60s** 调一次 `POST attach` 心跳；控制者崩溃后最多 5min 可被接管，`force` 可立即接管。

### 6.6 输出与 SSE

**轮询输出**（兼容/兜底）：

```json
GET /v1/workspaces/{id}/terminals/{tid}/output?after=42&limit_bytes=262144
```

```json
{
  "terminal_id": "t-9",
  "state": "open",
  "running_command": "",
  "exit_code": null,
  "timed_out": false,
  "chunks": [
    { "seq": 43, "stream": "stdout", "encoding": "base64", "data": "G1sySj8yNWg=" }
  ],
  "next_after": 43,
  "first_seq": 1,
  "output_bytes": 1234,
  "truncated": false
}
```

- `kind=local` 的块 `encoding` 缺省 `utf8`（与 P0 兼容）；`kind=ssh` 固定 `base64`。
- `state` 取值见 §4.2；SSH 的 `running_command` 为空、`timed_out=false`。
- `truncated=true`：客户端必须清屏（xterm `reset()`）后从 `first_seq` 重画。

**SSE 事件**（workspace 事件流内）：

```json
{
  "type": "terminal_event",
  "payload": {
    "terminal_id": "t-9",
    "event": "output",
    "chunk": { "seq": 43, "stream": "stdout", "encoding": "base64", "data": "..." }
  }
}
```

```json
{
  "type": "terminal_event",
  "payload": {
    "terminal_id": "t-9",
    "event": "state",
    "state": "disconnected",
    "exit_code": null,
    "message": "connection reset by peer"
  }
}
```

- `data.type = "terminal_event"`，`payload.event = output | state`。
- **实现纠正（2026-11-16）**：实际信封与 `message` / `run_complete` 一致，事件本体在 `data.payload.payload`（外层 `payload` 是 `pubsub.Event{type,payload}`）。本节上面的示例少画了这一层；`server-api.md` §13.6 已改正，客户端按两层读取。读错层级会把 `terminal_id` 读成 `undefined`、静默丢弃全部终端事件，表现为“打字明显延迟”（实际退化成 1s 兜底轮询），见 §17。
- 输出事件走 `Publish`（有损）：订阅者慢时可能丢；客户端按 `seq` 去重 + `after` 补齐。
- 状态事件同样有损，前端用 1.5s 列表轮询兜底（现有 `LIST_POLL`）。
- `state` 事件的 `message` 只放稳定分类文案（`connection lost` / `timeout` / `auth failed` 等），不转发上游原始报文或凭据。
- 前端必须结合 `evt.workspace_id` 过滤，避免多 workspace 串扰。

### 6.7 错误表（新增部分）

| 状态 | 前缀 | 场景 |
| --- | --- | --- |
| 400 | `[terminal:target_invalid]` | 创建请求的 `kind`/`target_id` 组合非法 |
| 400 | `[terminal:input_invalid]` | base64 解码失败/空数据 |
| 400 | `[terminal:resize_invalid]` | cols/rows 越界 |
| 403 | `[terminal:disabled]` | `options.terminal_enabled=false`（沿用） |
| 403 | `[terminal:target_disabled]` | 目标 `disabled=true` |
| 404 | `[terminal:target_not_found]` | `target_id` 不存在 |
| 404 | `[terminal:not_found]` | 会话不存在/已回收（沿用） |
| 409 | `[terminal:busy]` | 本地会话已有命令（沿用） |
| 409 | `[terminal:readonly]` | 非控制者输入/resize/接管失败 |
| 409 | `[terminal:not_supported]` | 对 ssh 调 exec/interrupt，或对 local 调 input/resize/attach |
| 409 | `[terminal:closed]` | 会话正在关闭，拒绝新输入 |
| 409 | `[terminal:limit]` | 会话数上限（沿用） |
| 413 | `[terminal:input_too_large]` | 单次输入 > 64 KiB |
| 429 | `[terminal:input_overflow]` | 输入队列满 |
| 500 | `[terminal:targets_invalid]` | 目标文件无法解析/字段非法/重复 id/密钥展开为空 |
| 502 | `[terminal:ssh_dial]` | TCP 连接失败/超时 |
| 502 | `[terminal:ssh_auth]` | 认证失败 |
| 502 | `[terminal:ssh_hostkey]` | host key 校验失败 |
| 503 | —（沿用 `backend.ErrServerShuttingDown`） | 服务端正在退出 |

错误 message 保留 `[terminal:*]` 前缀；`handleError`（`internal/server/proto.go:1354`）新增 400/413/429/502 映射。

---

## 7. 服务端实现要点

### 7.1 目标加载

- 路径：`filepath.Join(filepath.Dir(config.GlobalConfigData()), "terminal-targets.json")`。
- 每次请求读取 + `json.Decoder`；大小上限 256 KiB；`targets` 最多 64。
- 校验顺序：JSON → 版本（缺失/1）→ 逐项字段 → 唯一 id → auth 必填项 → host_key 必填项。
- 环境变量展开只对 `password` / `key_passphrase`；`key_path` / `known_hosts_path` 做 `~` 展开。
- 返回给前端的结构**只含白名单字段**；任何新增字段默认不返回。

### 7.2 SSH 连接

```go
netConn, err := (&net.Dialer{Timeout: dialTimeout}).DialContext(ctx, "tcp", addr)
cc, chans, reqs, err := ssh.NewClientConn(netConn, addr, &ssh.ClientConfig{
    User:            target.User,
    Auth:            authMethods,
    HostKeyCallback: hostKeyCallback,
    Timeout:         dialTimeout,
})
client := ssh.NewClient(cc, chans, reqs)
```

- host key：
  - `known_hosts`：`knownhosts.New(path)`；文件不存在/无条目 → `[terminal:ssh_hostkey]`，message 带 `host:port` 与 `SHA256:` 指纹，提示运维在 `known_hosts` 添加或改用 `pin`。
  - `pin`：比较 `ssh.FingerprintSHA256(key)`；不一致直接拒绝。
  - `insecure`：`ssh.InsecureIgnoreHostKey()`，每次连接 `slog.Warn`；必须显式配置。
- 认证：
  - `key`：`os.ReadFile` → `ssh.ParsePrivateKey` 或 `ssh.ParsePrivateKeyWithPassphrase`。
  - `password`：`ssh.Password`。
  - P2：`ssh-agent`（Unix `SSH_AUTH_SOCK` / Windows OpenSSH named pipe）、`keyboard-interactive`。
- keepalive：`client.SendRequest("keepalive@openssh.com", true, nil)`；3 次连续失败 → 关闭会话，`state=disconnected`。
- 关闭：`session.Close()` → `client.Close()`；`DELETE` 等待最多 `CloseGrace`，超时强制关闭 TCP。

### 7.3 PTY 与 shell

```go
if err := sess.RequestPty("xterm-256color", rows, cols, ssh.TerminalModes{
    ssh.ECHO:          1,
    ssh.TTY_OP_ISPEED: 14400,
    ssh.TTY_OP_OSPEED: 14400,
}); err != nil { ... }
if err := sess.Shell(); err != nil { ... }
```

- `TERM=xterm-256color` 由 `RequestPty` 传递；`LANG` 不覆盖，用目标机默认。
- stdout/stderr 各自 `io.Copy` 到 `ptyWriter`（PTY 下通常合并到 stdout）。
- `WindowChange(rows, cols)` 处理 resize；保存最近尺寸供重连（P2）使用。
- 退出：`sess.Wait()` 返回 `*ssh.ExitError` → `ExitStatus()`；写 `[exit N]` 系统块，`state=exited`。远端信号退出时 message 带 signal 名。

### 7.4 输出

- `ptyWriter`：4 KiB 或 16 ms flush；与本地 `pendingWriter` 共用环形缓冲，但 `stream` 固定 `stdout`（PTY 合并）。
- 事件预算：每会话最多 30 个输出事件/秒；超出时把待发数据合并到下一次 flush（单块上限 16 KiB），首块仍然 16ms 内发出，保证交互回显延迟。
- `Session` 输出块内部按**字节**保存；API 层对 `kind=ssh` 做 base64；不得先转成 UTF-8 字符串再编码（会破坏 GBK/二进制字节）。
- 系统块（连接/退出/断线）为 UTF-8，`encoding=utf8`，`stream=system`。
- 超过 1 MiB 丢最旧块并置 `truncated`；xterm 侧清屏重画。

### 7.5 输入

- 每会话一个 `inputQueue`（环形/切片 + cond 或 channel），上限 64 KiB。
- `POST input` 只做：控制权检查 → base64 解码 → 非阻塞入队；成功 202，满 429。
- 写协程：`queue → ssh.Session.StdinPipe()`；远端 window 满时阻塞在写协程，不阻塞 HTTP。
- 会话关闭：先关队列，写协程退出，再关 SSH session/client。
- 不做输入日志（可能包含 sudo 密码、粘贴的密钥）。

### 7.6 事件发布

- `terminal.CreateOptions` 增加回调：
  ```go
  Notify func(Event) // 由 backend 注入
  ```
- `backend.CreateTerminal` 注入闭包：`ws.SendEvent(pubsub.Event[terminal.Event]{Type: pubsub.UpdatedEvent, Payload: ev})`。
- `wrapEvent` 新增：
  ```go
  case pubsub.Event[terminal.Event]:
      return envelope(pubsub.PayloadTypeTerminalEvent, pubsub.Event[proto.TerminalEvent]{...})
  ```
- `pubsub.PayloadTypeTerminalEvent = "terminal_event"`；`proto.TerminalEvent` 见 §6.6。
- 输出事件按有损设计；状态事件也走同一条有损通道，前端用列表/输出轮询兜底。**不**为此新增 must-deliver API。

### 7.7 生命周期

| 场景 | 行为 |
| --- | --- |
| 创建失败（dial/auth/host key/PTY） | 同步返回 502；不注册会话，不泄漏 goroutine |
| 前端离开页面 | 不关闭会话（与 P0 一致）；SSH 继续运行 |
| workspace teardown | `CloseWorkspace` 关闭该 workspace 的全部 local/ssh 会话 |
| 服务端 shutdown | `CloseAll`；SSH `client.Close()` |
| janitor | 只回收 `disconnected`（30min）与 local 空闲（30min）；不回收 `open` |
| 控制者失联 | 租约 5min 过期；其他客户端可接管；会话不关闭 |
| 远端 shell 退出 | `state=exited`，保留 scrollback，等用户关闭 |

### 7.8 审计

`terminal created` / `terminal ssh connected` / `terminal ssh disconnected` / `terminal ssh exited` / `terminal closed` / `terminal input rejected` 写 `slog.Info`，字段：

```
workspace, terminal, kind, target, host, user, client_id, bytes_in, bytes_out, reason
```

- 不记录输入内容、密码、密钥、指纹全文（指纹只记前 16 字符）。
- 本地控制台仍保留 `terminal command executed`（命令原文脱敏），SSH 无命令级审计（§10）。

---

## 8. 桌面端设计

### 8.1 视图拆分

`views/terminal/` 从「单一命令控制台」拆成「公共外壳 + 两种渲染器」：

| 文件 | 职责 |
| --- | --- |
| `terminal.js` | 视图入口：挂载/卸载、TAB 生命周期 |
| `template.js` | 左栏（工作区、会话、作业）+ 右栏容器 + 新建对话框 |
| `store.js` | 公共状态：workspace、列表、limits、选择、错误、轮询 |
| `console.js` | local 会话：输入行、历史、ANSI 剥离、输出拼接（从现 store 抽出） |
| `pty.js` | ssh 会话：xterm 实例、SSE、输入队列、resize、租约 |
| `render.js` | 按 `kind` 切换输出区；左栏/状态条统一渲染 |
| `ui.js` | 事件绑定、快捷键、对话框、提示条 |
| `api.js` | 新增 targets/input/resize/attach |

现有 `store.js` 的 618 行里，轮询、历史、ANSI、输出拼接属于 local；SSH 不需要这些。拆分时**保持 local 行为不变**（验收项）。

列表请求：确认 `terminal_ssh_v1` 后 `GET /terminals?kind=all`；否则**不带 query**（服务端默认只返回 local）。不要为了“保险”两种请求各拉一次。

### 8.2 xterm 选型与 vendoring

| 项 | 值 |
| --- | --- |
| 包 | `@xterm/xterm@6.0.0`（MIT） |
| 适配 | `@xterm/addon-fit@0.11.0`、`@xterm/addon-webgl@0.19.0`（MIT） |
| 构建 | 官方包提供 `lib/xterm.mjs` / `lib/addon-fit.mjs` / `lib/addon-webgl.mjs`（ESM），与 `vendor/pdfjs/*.mjs` 一样用动态 `import()` |
| CSS | `css/xterm.css`，在 `index.html` 加 `<link rel="stylesheet" href="./vendor/xterm/xterm.css">` |
| 文件 | 只保留 `xterm.mjs`、`xterm.css`、`addon-fit.mjs`、`addon-webgl.mjs`、`LICENSE`；不引入 source map |
| CSP | 当前 `tauri.conf.json` 的 `csp` 为 `null`，无需额外放行 |

加载方式（与 `views/agent/pdf.js` 一致）：

```js
const { Terminal } = await import("../../vendor/xterm/xterm.mjs");
const { FitAddon } = await import("../../vendor/xterm/addon-fit.mjs");
```

不新增 npm 依赖、不引入打包器；`pnpm typecheck` 不因动态 import 报错（模块无类型时按 `any`）。

**OSC 52**：实现时确认 xterm 6 是否默认处理剪贴板写序列；若会写系统剪贴板，注册 handler 拦截（或要求用户手势），避免远端 `cat` 恶意序列改写本地剪贴板。OSC 8 超链接同理，P1 不启用 link addon。

### 8.3 SSH 会话渲染

- 每个 SSH 会话一个 xterm 实例，按 `tid` 缓存；切换会话只 `display` 切换，不销毁；关闭会话/离开视图时 `term.dispose()`。
- 每个会话同时保存自己的 `nextAfter`（SSE 与兜底轮询共用），切换回来时先按该游标补齐，不能共用一个全局游标。
- 主题：背景/前景/光标用 CSS 变量，与现有深色输出 pane 对齐；`fontFamily` 用现有等宽字体栈；`scrollback: 5000`。
- 输出：`term.write(uint8array)`，**不要**先 `TextDecoder` 成字符串（跨块 UTF-8 会碎）。
- 初始 backfill：挂载后 `GET output?after=0&limit_bytes=1048576` → 按 `seq` 写入 → 记录 `nextAfter`；随后 SSE 增量。
- `truncated=true`：`term.reset()`，从 `first_seq` 重画，顶部提示“更早输出已丢弃”。
- 自动贴底：xterm 自带；用户上滚时不强制。

### 8.4 SSE 接入

- 复用 `agent-sse-event`（Rust 已按 workspace 转发并自动重连）；不再新增流。
- 事件过滤：
  ```js
  const env = evt.data || {};
  if (env.type !== "terminal_event" || evt.workspace_id !== wsId) return;
  const p = env.payload;
  if (p.terminal_id !== activeId) return;
  ```
- 输出按 `chunk.seq <= nextAfter` 丢弃；`nextAfter = seq`。
- **缺口检测**：若 `chunk.seq > nextAfter + 1`（SSE 丢事件），先 `GET output?after=nextAfter` 补齐再写当前块，不能直接跳到新 seq。
- 事件按 `terminal_id` 分发给已存在的 xterm 实例；非激活会话写入隐藏实例并更新游标，切回来无需重放。若 xterm 尚未创建，事件丢弃，挂载时用 `GET output?after=0` 全量补齐。
- 状态事件更新 `state/exit_code`；`disconnected` → 显示重连条。
- **兜底轮询**：SSH 会话激活时，每 **1000ms** `GET output?after=nextAfter`（只取增量）一次，防止事件丢失导致卡屏；空闲时可降到 2s。现有 local 轮询保持 400ms/2s。
- 兜底轮询失败时由通用错误条提示；没有单独的“实时通道异常”横幅（C3 打磨项）。

### 8.5 输入

- `term.onData(data => queueInput(data))`。
- `queueInput`：
  1. UTF-8 编码（`TextEncoder`）→ base64（分块 `btoa`，避免大字符串栈溢出）。
  2. 若没有在途请求，立即 `POST input`；否则追加到 `pending`。
  3. 响应回来后再发 `pending`（**单飞**）：既保证低延迟，又避免每键一个并发请求。
- 单次 payload ≤ 64 KiB；超过则切片顺序发送。
- `409 [terminal:readonly]`：停止发送，输入框/终端置灰，显示「只读，点击接管」。
- `429 [terminal:input_overflow]`：200ms 退避重试并**保留待发数据**（不要丢键）；积压超过 1 MiB 时才丢最旧数据并提示“输入积压，可能丢失部分按键”。
- 不做本地回显：PTY `ECHO` 已回显，本地再写会双字符。

### 8.6 尺寸

- `FitAddon.fit()` + `ResizeObserver`（容器尺寸变化）；窗口 `resize` 事件不需要单独监听。
- 100ms 防抖 → `POST resize`；仅控制者发送。
- 创建时带 `cols/rows`；挂载后 fit 结果若不同再发一次。
- `term.onResize` 可用于校验，但以 `fit()` 为准。

### 8.7 控制权与断线

- 进入 SSH 会话：若 `controller_client_id` 为空或等于本端 `clientId` → `POST attach`（非 force）；否则只读。
- **`clientId` 必须取 `create_workspace` 返回的 `info.client_id`**：同一 workspace 已有活 SSE 任务时，Rust 会复用原 `client_id`（`desktop/src-tauri/src/pages/agent.rs` 的 `create_workspace`），与本端生成的 UUID 可能不同；直接用本地 UUID 当控制者 id 会与复用连接的身份不一致。现有 `views/terminal/store.js` 只取了 `workspace_id`，重构时补上。
- 只读状态：xterm 仍可滚动/选择/复制；键盘输入不发送；顶部「只读」徽标 + 「接管控制」按钮（`force=true`）。
- 离开视图：`DELETE attach?client_id=` 释放（失败忽略）；不关闭会话；`unmount` 必须 `unlisten` SSE、`dispose` 全部 xterm、`clearInterval` 全部定时器，避免离开后继续写已卸载的 DOM。
- 会话激活期间每 60s 调一次 `POST attach` 续约（`force=false`；若已被他人接管则转为只读）。
- `disconnected`：保留最后画面 + 顶部条「连接已断开」；P1 按钮「重连」= 以相同 target/name 新建会话并关闭旧会话（明确提示 shell 状态会丢失）；P2 做原地重连。
- `exited`：显示 `[exit N]`，输入禁用，只保留关闭/复制。

### 8.8 为什么 P1 用 SSE + POST 而不是 WebSocket

| 方案 | 改动 | 延迟 | 结论 |
| --- | --- | --- | --- |
| SSE 输出 + POST 输入 | 服务端 pubsub + 前端 xterm；Rust 零改动 | 输入 = 1 个 HTTP RTT；单飞队列避免排队 | **P1 采用** |
| WebSocket | 服务端 `gorilla/websocket`（已是间接依赖）+ Rust `tokio-tungstenite` + 事件桥 | 输入 = 帧延迟，最低 | P2 备选 |
| SSH 前端直连（B） | Rust `russh` + host key/认证 + xterm | 最低 | 否决（§1.2） |

切换门槛（写进验收）：在 100ms RTT 的链路上，vim 连续输入主观可接受且无丢键；若实测输入 P95 > 80ms 或出现频繁 429，P2 再上 WebSocket（保持同一套 `input` 语义，只换传输）。

### 8.9 不改 Rust 的具体依据

- HTTP：`agent_http_request` 已支持任意 `method/path/body`，成功判定为 2xx（`201/202` 正常解析）。
- SSE：`create_workspace` 已启动 `forward_sse_events`，逐条 emit `agent-sse-event`，断线自愈；终端视图已经调用 `create_workspace` 保活。
- 因此 P1 的 `desktop/src-tauri/` 零改动；`types.d.ts` 也不新增命令。

---

## 9. UI / 交互

### 9.1 布局

```
┌ 终端   工作区 [ /srv/app ▾ ]                              [+ 新建终端] ┐
├───────────────────────┬────────────────────────────────────────────────┤
│ 会话                   │ t-9  prod-web-1  deploy@10.0.0.11  ● open      │
│ ● prod-web-1   SSH     │────────────────────────────────────────────────│
│ ○ 终端 1       本地     │  (xterm 区域：vim/top/彩色输出)                 │
│                        │                                                │
│ 后台作业                │                                                │
│ ▶ npm run dev  运行中   │                                                │
├───────────────────────┴────────────────────────────────────────────────┤
│ 控制者: 本机  |  120×32  |  [只读] [接管控制] [重连] [关闭]             │
└────────────────────────────────────────────────────────────────────────┘
```

- 左栏沿用现有工作区下拉、会话/作业列表；会话行增加 `kind` 徽标与 `target_label`。
- 右栏按 `kind` 切换：local 保留现有输出 pane + 输入行；ssh 使用 xterm + 底部状态条。
- 底部 TAB 文案不变（`终端` / `Terminal`），位置不变。

### 9.2 新建对话框

| 字段 | 行为 |
| --- | --- |
| 类型 | `本地控制台`（默认）/ `SSH 终端` |
| 目标机 | 仅 SSH；来自 `GET /v1/terminal-targets`；空列表时给配置提示 |
| 名称 | 默认：本地 `终端 N`；SSH `target.name` |
| 工作目录 | 仅本地；沿用现有工作区相对路径校验 |
| 初始尺寸 | 取当前窗口 fit 结果 |

零 SSH 目标时，`SSH 终端` 选项置灰并提示“在服务端 `terminal-targets.json` 配置目标机”；不自动创建本地会话以外的资源。

### 9.3 状态与提示

| 场景 | UI |
| --- | --- |
| 无 `terminal_ssh_v1` | 隐藏 SSH 选项；提示“服务端版本过低，请升级后使用 SSH 终端” |
| `[terminal:disabled]` | 整页“服务端已关闭终端功能”，停止轮询/SSE 处理 |
| 目标文件为空 | 对话框提示配置路径（服务端数据目录） |
| 目标文件损坏 | 顶部错误条“服务端目标机配置有误，请检查 terminal-targets.json” |
| `[terminal:target_disabled]` | 对话框内提示该目标已禁用 |
| `[terminal:ssh_dial]` | “无法连接目标机（超时/网络不可达）”，保留对话框 |
| `[terminal:ssh_auth]` | “SSH 认证失败，请检查密钥/密码配置” |
| `[terminal:ssh_hostkey]` | “主机密钥校验失败”，展示指纹与处理建议 |
| 创建 SSH 中 | 对话框按钮置灰 + “正在连接目标机…”；15s 无响应提示检查网络/防火墙 |
| `[terminal:readonly]` | 只读徽标 + 接管按钮 |
| `[terminal:input_overflow]` | 轻提示“输入积压，正在重试”；不直接丢弃按键 |
| `disconnected` | 顶部条“连接已断开”，重连/关闭 |
| `exited` | 状态 `exited` + `[exit N]`，输入禁用 |
| `truncated` | xterm 清屏重画 + “更早输出已丢弃” |

### 9.4 快捷键

| 场景 | 行为 |
| --- | --- |
| SSH / xterm | 所有键原样发送（含 `Ctrl+C` → `\x03`、`Ctrl+L` 由远端 shell 清屏） |
| SSH / 复制粘贴 | `Ctrl+Shift+C` / `Ctrl+Shift+V`（macOS `Cmd+C/V`）；通过现有剪贴板能力 |
| SSH / 只读 | 键盘不发送；复制/滚动仍可用 |
| local | 沿用现有：`Enter` 发送、`↑↓` 历史、`Ctrl+C` 中断、`Ctrl+L` 清屏 |
| 关闭 | 关闭 SSH `open` 会话需二次确认（避免误杀 vim/top） |

---

## 10. 安全与风险

1. **凭据托管**：`terminal-targets.json` 含密钥路径/密码引用；文件 0600，推荐 `$ENV`。服务端被攻破 = 目标机被攻破（与 P0 的本地 shell 同级，但横向范围更大）。文档必须写明。
2. **host key**：默认 `known_hosts`，未知主机直接失败；`pin` 适合首次连接即固定；`insecure` 必须显式且每次告警。禁止静默降级。
3. **出站/横向移动**：目标只来自服务端文件，不接受请求里的任意 host；但仍建议运维用防火墙/安全组限制服务端可访问的目标网段。
4. **审计弱化**：SSH 是字节流，无法可靠拆出命令；只记连接元数据与字节数。需要命令级审计时用非交互 `ssh host cmd` 或目标机 auditd，不在本方案内。
5. **输入含敏感信息**：sudo 密码、粘贴的 token 会经过 HTTP/TLS 进入服务端内存；不落日志、不落盘；崩溃转储不包含输入缓冲（Go panic 栈不含堆内容）。
6. **scrollback 含敏感信息**：输出环形缓冲在内存中，1 MiB/会话；不持久化；关闭即释放。
7. **多客户端**：控制权租约防止同时输入；但所有 token 持有者都能读取输出，无 per-target ACL（与现有单 token 模型一致）。
8. **资源**：会话 8/32、输出 1 MiB、输入队列 64 KiB、连接/keepalive 超时、目标数 64；防止 `yes` 类输出与死连接吃内存。终端事件与 agent 事件共用 workspace SSE：输出按 30 事件/秒/会话限流；若实测 agent 事件被挤掉，P2 把终端迁到独立 SSE 端点（需要小改 Rust 转发器），而不是继续挤同一条流。
9. **Windows**：服务端作为 SSH 客户端纯 Go 可跑；目标是 Windows 时需 OpenSSH Server（`RequestPty` 走 ConPTY），列为 P2 验证项。`known_hosts`/私钥路径按 `%USERPROFILE%` 展开。
10. **与 agent 并发**：SSH 改的是目标机文件，完全在 `filetracker`/撤销/同目录写保护之外；同一目标机上 agent 与终端可能互相覆盖。UI 与文档提示。
11. **不做端口转发/SFTP/ProxyJump**：避免把服务端变成通用隧道；需要时单独立项并做目标/端口白名单。
12. **无沙箱**：本地控制台以服务端进程用户执行，SSH 以目标用户执行；两者都不是权限边界。
13. **远端转义序列**：xterm 只渲染，不执行 JS；但 OSC 52（剪贴板）若被实现需按 §8.2 拦截，避免远端改写本地剪贴板。OSC 8 链接 addon P1 不启用。

---

## 11. 分阶段实施与工作量

| 阶段 | 内容 | 工作量 | 依赖 |
| --- | --- | --- | --- |
| C0-a | `terminal-targets.json` 加载/校验/脱敏/env 展开 + 单测 | 1–1.5 人日 | 无 |
| C0-b | `sshBackend`：拨号/host key/认证/keepalive/关闭 + 进程内 SSH 测试服务器 | 2–2.5 人日 | C0-a |
| C1-a | `Session` 门面重构（local 行为不变）+ 输出块 base64 + 事件类型 | 1.5–2 人日 | C0-b |
| C1-b | PTY/输入队列/resize/状态机 + 5 条新路由 + capability + 错误映射 | 2.5–3 人日 | C1-a |
| C1-c | xterm vendoring + `pty.js` + SSE + 输入单飞 + 目标选择 UI + i18n | 3–4 人日 | C1-b |
| C2 | 控制租约、只读/接管、断线/退出 UI、审计、文档、手测矩阵 | 2–3 人日 | C1-c |
| C3（可选） | 目标 CRUD UI + 连接测试 + ssh-agent + WebSocket + 本地 PTY 统一 + 录制 + 独立终端 SSE 端点 | 5–8 人日 | C2 |

合计 P1：**12–16 人日**（不含 C3）。早前粗估 8–12 人日；细化控制权租约、断线与手测矩阵后上调。

**最小可用裁剪**（先验证需求）：单目标、仅密钥认证、无租约/无重连、只做 `open` 状态，约 **8–10 人日**；后续再补 C2。

**风险缓冲**：若首次接入真实 OpenSSH 目标就遇到 `RequestPty`/窗口尺寸/终端类型兼容问题，C1-b 可能 +1–2 人日；若输入延迟实测不达标，WebSocket 迁移 +1.5–2 人日（C3）。

---

## 12. 决策结论（已拍板）

> 实施时不再逐项确认；若与代码事实冲突，按 §15 更新本节并写明原因。

| # | 决策 | 结论 | 理由 / 影响 |
| --- | --- | --- | --- |
| C-D1 | 终端形态 | **只保留交互 PTY**（`kind=pty`）；`kind=local` 命令控制台已于 2026-11-15 移除（§16.6） | 交互能力已覆盖安装软件/启动服务；减少一套执行与轮询路径 |
| C-D2 | 目标存储 | 全局数据目录 `terminal-targets.json`，0600 | 避免 workspace 配置把密钥带进仓库；隔离于 agent 配置 |
| C-D3 | 目标选择 | 只接受 `target_id` | 防止开放代理/SSRF；目标由运维文件控制 |
| C-D4 | 认证方式 | P1 私钥（可选 passphrase）+ 密码；P2 ssh-agent/keyboard-interactive | `x/crypto/ssh` 直接支持；agent 跨平台成本高 |
| C-D5 | host key | 默认 `known_hosts`；`pin` 可选；`insecure` 显式且告警 | 默认拒绝 MITM；不静默降级 |
| C-D6 | 交互传输 | SSE 输出 + POST 输入/尺寸；P1 不加 Rust 依赖 | 复用现有 SSE/HTTP；WebSocket 作为 P2 备选（§8.8） |
| C-D7 | 多客户端 | 单控制者租约 5min（前端 60s 心跳）；输入/resize/attach 续期；其他只读；`force` 可接管 | 避免两个客户端同时打字造成输出错乱 |
| C-D8 | 回收 | `open` 不按空闲回收；`disconnected` 30min；local 仍 30min | 交互会话可能长时间挂着（vim/top） |
| C-D9 | 协议范围 | 只开 `session`（shell）；不做端口转发/SFTP/ProxyJump/X11/agent forwarding | 减少隧道滥用与实现面 |
| C-D10 | 输出编码 | PTY 块 `base64`；内部按字节保存（local 的 `utf8` 分支已随命令控制台移除） | JSON 不能安全携带非 UTF-8 PTY 输出 |
| C-D11 | 断线 | 保留 scrollback，`state=disconnected`；P1 重连=新建同 target 会话 | 先保证可用；原地重连 P2 |
| C-D12 | 审计 | SSH 只记连接元数据/字节数；无命令级审计 | PTY 字节流不可可靠拆命令；文档声明 |
| C-D13 | Rust | P1 `desktop/src-tauri/` 零改动 | `agent_http_request` + `agent-sse-event` 已够用 |
| C-D14 | Windows | 服务端只作为 SSH 客户端；Windows 目标 P2 验证 | `x/crypto/ssh` 纯 Go；目标 ConPTY 另测 |
| C-D15 | capability | 新增 `terminal_ssh_v1`；`terminal_v1` 语义不变 | 旧桌面降级清晰；开关关闭时仍返回 capability |

---

## 13. 测试与验收

### 13.1 Go 单测

- `internal/terminal`：
  - 进程内 SSH server（生成 host key、password/public key 认证、`pty-req`/`shell`/`window-change`/`exit`），验证连接、PTY、输入回显、resize、退出码、认证失败、host key 不匹配、keepalive 超时。
  - 输出块 base64 往返；非 UTF-8 字节（`0xff`）不丢失；环形缓冲淘汰与 `truncated`。
  - 输入队列：满 → 429；关闭 → `[terminal:closed]`；非控制者 → readonly。
  - 租约：过期/续期/force 接管。
  - 状态：`open → exited`、`open → disconnected`、关闭幂等。
- `internal/backend`：
  - 目标文件：缺失/空/非法 JSON/重复 id/必填缺失/未知 auth/host_key；env 展开；脱敏字段。
  - 创建 SSH：未知目标 404、禁用 403、dial/auth/hostkey 502。
  - 列表/输出/输入/尺寸/attach 的 workspace 归属与 404。
- `internal/server`：
  - 新路由 handler 测试（沿用 `newE2EHarness`）；`terminal_ssh_v1` 出现在 `VersionInfo().Capabilities`。
  - `terminal_enabled=false` 时目标列表与 SSH 端点 403，capability 仍返回。
  - `terminal_event` 出现在 workspace SSE（`wrapEvent` case）。
- 回归：`go test ./internal/terminal/ ./internal/backend/ ./internal/server/ -count=1`；现有 local 用例全部通过。

### 13.2 前端

- `pnpm typecheck` 通过；不得新增 `@ts-nocheck`。
- 手工矩阵：

| 场景 | 期望 |
| --- | --- |
| 服务端无 `terminal_ssh_v1` | 隐藏 SSH 选项，无 JS 异常 |
| `terminal_enabled=false` | 整页提示关闭，轮询/SSE 处理停止 |
| 目标文件为空/损坏 | 对话框提示配置/错误条，不影响 local |
| 密钥认证连 Linux 目标 | 1s 内出现 shell，颜色/UTF-8 正常 |
| 密码认证 | 同上；错误密码提示认证失败 |
| host key 不匹配 | 拒绝连接，展示指纹与建议，不静默继续 |
| `vim` / `top` / `htop` | 全屏、方向键、`:q` 正常；resize 后重绘 |
| `Ctrl+C` / `Ctrl+D` | 中断前台进程/退出 shell；状态 `exited` |
| 粘贴 100KB 文本 | 不卡死、不丢字节；必要时切片 |
| 拖动窗口改变尺寸 | `resize` 生效，无乱码 |
| 中文输入法 | 组合输入正常 |
| 输出 `seq 1 200000` | 不爆内存，出现截断提示，xterm 可继续滚动 |
| 两个客户端同开会话 | 第二个只读；接管后可输入，第一个变只读 |
| 断网/杀目标机 | `disconnected`，保留画面；重连提示 |
| 服务端重启 | 会话列表清空，无幽灵 running；SSE 重连后本地控制台正常 |
| local 控制台回归 | 执行、轮询、中断、历史、作业面板与 P0 一致 |

### 13.3 真实目标机矩阵

- Linux OpenSSH：密钥、密码、`known_hosts`、`pin`、非 22 端口、非 root 用户。
- 高延迟链路（≥100ms RTT）：输入延迟、SSE 兜底轮询、`Ctrl+C`。
- Windows 目标机（P2）：OpenSSH Server + ConPTY；P1 不阻塞发布。

---

## 14. 文档同步

实施时（不是现在）必须同步：

| 文档 | 更新内容 |
| --- | --- |
| `docs/server-api.md` + `desktop/doc/server-api.md` | 新增目标/输入/尺寸/attach 端点、`terminal_ssh_v1`、`terminal_event`、错误表、限额 |
| `desktop/doc/frontend-architecture.md` | 终端视图拆分（console/pty）、xterm vendoring、SSE/输入/租约策略 |
| `desktop/doc/agent-server.md` | 终端与 agent 边界、SSH 目标与凭据、命令级审计缺失、并发写风险 |
| `desktop/doc/rust-backend.md` | P1 无代码改动；说明 `terminal_event` 复用 `agent-sse-event` |
| `desktop/src/i18n.js` | 中英文词条（SSH 终端/目标机/只读/接管/重连/主机密钥等） |
| `AGENTS.md`（根） | 仓库结构补充 `internal/terminal`、`terminal-targets.json`；文档索引 |
| `schema.json` | 本方案不新增 `tigerAgent.json` 字段，无需重新生成；若最终改为配置内目标，需 `go run . schema > schema.json` |
| 本文状态行 | 落地后改为「已落地（C0/C1/C2，日期）」并记录与方案的差异 |

---

## 15. 修订记录

- **v1（2026-11-15，C 方案重构评审稿）**
  - 由原「P0 本地命令控制台 + 真 PTY 备选」方案改写为 **C 方案**：服务端作为 SSH 客户端连目标机，前端仍走 HTTP/SSE。
  - 保留 P0 本地控制台，新增 `kind=ssh`、`terminal-targets.json`、`terminal_ssh_v1`、输入/尺寸/控制权端点。
  - 明确不选 B（SSH server / 前端 SSH 客户端）的理由与成本对比（§1.2）。
  - 输出采用 base64 字节块 + SSE；输入/尺寸走 POST；P1 不改 Rust。
  - 补充目标机校验、host key 策略、控制权租约、断线/回收语义、安全风险与测试矩阵。
- **v2（2026-11-15，移除本地命令控制台）**
  - 终端只保留交互 PTY（`kind=pty`）；`kind=local`、`/exec`、`/interrupt`、轮询输出 pane 与输入行全部移除，详见 §16.6。
  - `terminal_v1` 语义调整为「终端与后台作业接口」；桌面端要求 `terminal_v1` + `terminal_ssh_v1`。

---

## 16. 实施记录（C0–C2，2026-11-15）

> 本方案落地后不随实现演进改写；行为变化写进 `docs/server-api.md`、`desktop/doc/frontend-architecture.md` 等主题文档。本节只记录「实际做了什么、和方案差在哪」。

### 16.1 服务端

- `internal/terminal/`：
  - `target.go`：`Kind` / `Target` / `TargetInfo`；`Label()` 支持 IPv6 方括号。
  - `ssh.go`：`golang.org/x/crypto/ssh` 拨号、`known_hosts`/pin/insecure host key、私钥/密码认证、`RequestPty`/`Shell`、stdin 有界队列、`WindowChange`、keepalive、退出/断线状态。
  - `session.go`：`Session` 增加 `kind`/`target`/控制权租约/SSH 状态与 `Input`/`Resize`/`Attach`/`Release`；local 逻辑保持原样。
  - `manager.go`：`CreateOptions.Kind/Target/Cols/Rows/ControllerID/Notify`；SSH 配额预占 + 锁外拨号；local 与 ssh 共用 8/32 上限。
  - `events.go`：`terminal_event` 的 `output` / `state`。
  - `errors.go`：目标、SSH、只读、输入、尺寸 sentinel。
- `internal/backend/terminal_targets.go`：读全局数据目录 `terminal-targets.json`、字段校验、`$ENV`/`$(cmd)` 密钥展开、脱敏列表、`target_id` 解析。
- `internal/backend/terminal.go`：`kind` 分支创建、SSH 发布事件、输入/尺寸/attach/release、输出 base64、错误映射所需 sentinel；`GET /terminals` 默认只返回 local。
- `internal/server/terminal.go` + `server.go`：新增 `GET /v1/terminal-targets`、`POST input/resize/attach`、`DELETE attach`；`proto.go` 增加 400/413/429/502 映射；`events.go` 增加 `terminal_event`；`VersionInfo` 增加 `terminal_ssh_v1`。
- 测试：`internal/terminal/ssh_test.go` 用进程内 SSH server 覆盖 PTY、输入回显、resize、认证失败、host key 不匹配、只读、退出码；`internal/backend/terminal_targets_test.go` 覆盖文件校验/脱敏/环境变量；`internal/server/terminal_test.go` 覆盖目标列表、SSH 错误码、local 不支持操作、capability。

### 16.2 桌面端

- 新增 `desktop/src/vendor/xterm/`（`@xterm/xterm@6.0.0` 的 `xterm.mjs` + `xterm.css`、`@xterm/addon-fit@0.11.0` 的 `addon-fit.mjs`、`@xterm/addon-webgl@0.19.0` 的 `addon-webgl.mjs`、LICENSE；ESM 动态 import，沿用 pdfjs 模式；WebGL 加载失败时保持 DOM 渲染）。
- 新增 `views/terminal/pty.js`：xterm 实例缓存、SSE `terminal_event`、1s 兜底轮询、`seq` 缺口检测、base64 解码、输入单飞队列、resize 防抖、5min 控制租约 + 60s 心跳、只读/接管/释放、OSC 52 拦截。
- `views/terminal/store.js`：`caps` 改为 `{terminal, ssh}`；加载 `/v1/terminal-targets`；`?kind=all` 列表；SSH 创建/关闭/重连/接管；local 轮询逻辑保留；`client_id` 使用 `create_workspace` 返回值。
- `template.js` / `render.js` / `ui.js`：新增「新建 SSH 终端」对话框、SSH 状态条/只读徽标/接管/重连、xterm 容器与本地输出 pane 切换、SSH 关闭二次确认。
- `views/shared/clipboard.js`：新增 `readText()`（Web Clipboard → `clipboard_read_text` 回退），供 xterm 粘贴复用。
- `i18n.js`：中英文词条。
- `src-tauri/` 零改动；SSE 复用 `agent-sse-event`，HTTP 复用 `agent_http_request`。

### 16.3 与方案的差异

1. **没有实现 30 事件/秒的输出事件限流**：当前按 4 KiB / 16 ms 的块直接发布；共用 workspace SSE 的限流与「独立终端 SSE 端点」留作 C3。前端有 1s 兜底轮询与 `seq` 缺口检测。
2. **目标机管理只有只读 API**：`terminal-targets.json` 由运维手写；目标 CRUD UI、连接测试、`known_hosts` 自动信任/指纹 pin 界面未做（C3）。
3. **SSH 事件名为 `terminal_event`**（`event=output|state`），不是分两个 event type；更贴近 `proto.TerminalEvent` 的单结构。
4. **没有实现 agent 认证、WebSocket、会话录制**；本地 PTY 已以内置目标 `local` 形式实现（见 §16.5）；`known_hosts`/pin/insecure 三种 host key 策略已实现。
5. **`GET /terminals` 默认返回全部交互会话**：`kind=local` 与旧桌面兼容逻辑已随命令控制台移除（§16.6）；`pty` / `ssh` / `all` 当前等价。
6. **SSH 会话 `open` 不按空闲回收**；`exited`/`disconnected` 30min 回收，local 仍 30min。
7. **控制权租约 5min + 60s 心跳**；`force` 可立即接管。

### 16.4 验证

- `go build ./...`
- `go test ./internal/terminal/ ./internal/backend/ ./internal/config/ -count=1`
- `go test ./internal/server/ -run 'TestTerminal|TestVersionCapabilities' -count=1`
- `cd desktop && pnpm typecheck`
- 已知 Windows 环境问题：`internal/server` 的 `TestE2E_TwoClientsReceiveSameMessage` 偶发 TempDir 文件锁清理失败，与本次改动无关。

### 16.5 补充：内置本机交互终端（2026-11-15）

> 需求：「服务端默认目标机就是当前部署的系统」。目标是零配置即可拿到交互式终端，因此不复用 SSH（不要求服务端有 sshd 或自签凭据），而是在服务端进程内直接开 PTY。

- **内置目标**：`GET /v1/terminal-targets` 永远返回 `id=local`、`transport=local`、`host=<服务端主机名>`、`user=<服务端进程用户>` 的目标，且排在第一；`terminal-targets.json` 不存在时列表也不为空。`local` 是保留 id（目标文件里出现即 `500 [terminal:targets_invalid]`）。
- **会话 kind 改为 `pty`**：`kind=local`（命令控制台）/ `kind=pty`（交互 PTY，transport 为 `local` 或 `ssh`）；`ssh` 作为旧别名继续被 `POST /terminals` 与 `GET /terminals?kind=` 接受。`GET /v1/terminal-targets` 的条目新增 `transport` 字段；`terminal_ssh_v1` capability 语义不变（覆盖所有交互能力）。`kind=local` 随后已移除（见 §16.6）。
- **本地 PTY 后端**：`internal/terminal/localpty.go` 用 `github.com/aymanbagabas/go-pty`（Unix `creack/pty`、Windows ConPTY）启动 `$SHELL -l` / `%COMSPEC%`，复用 `inputQueue`、4 KiB/16 ms flush、resize、状态机与输出事件；起始目录为 workspace 根（不存在则服务端用户 home）。启动失败返回 `500 [terminal:pty_start]`。
- **桌面端默认会话**：首次进入某工作区且没有任何会话时，自动用内置 `local` 目标新建交互终端（本机 PTY）；服务端没有 `terminal_ssh_v1` 或目标列表不可用时回退本地命令控制台（回退已在 §16.6 移除，现在改为整页提示升级/配置）。
- **打字延迟排查（2026-11-15）**：实测输入 POST 服务端耗时 2–3ms、输入→回显 SSE 5–38ms（均值 ~12ms）；延迟主要来自：① debug 模式下 agent SSE 分发器把每个 `terminal_event` 当“未知事件”写日志（每条 2 次 `console.log` + Tauri IPC + 文件写入）；② `agent_http_request` 每次请求重建 HTTP 客户端（每次按键都重新 TCP + TLS 握手）；③ PTY 输出固定 16ms flush，按键回显平均多等 8ms。修复：终端事件在 `views/agent/sse.js` 任何日志/分发前直接返回；`agent_http::shared_client` 复用 keep-alive 连接池；终端 `input`/`resize`/`attach` 不写调试日志；服务端 PTY flush 改为自适应（小缓冲 2ms 内下发、120 次/秒预算，大块保持 4KiB/16ms 批量）；桌面端同一帧内多块输出用 rAF 合并渲染。无需 WebSocket。
- **渲染**：xterm 6 默认 DOM 渲染之外加入 `@xterm/addon-webgl@0.19.0`（GPU 渲染，大量输出/滚动时降低主线程压力）；WebGL2 不可用或 `onContextLoss` 时自动 `dispose` 并回退 DOM，不影响输入/输出链路。
- **安全**：本机目标以服务端进程用户运行，是便捷性而非新权限；不新增入站端口、不引入凭据文件。
- **验证：**`go test ./internal/terminal/ -run TestLocalPTY -count=1`、`internal/server` 的 `TestTerminalCreateLocalPTY`、`pnpm typecheck`。

### 16.6 移除本地命令控制台（kind=local，2026-11-15）

> 需求：「删除新建非交互终端功能，只保留交互终端功能」。这次改动删除了 P0 的非交互命令控制台，服务端与客户端同步收口。

**服务端**

- `internal/terminal`：删除 `KindLocal`、`Manager.createLocal`、`Session.Exec/Interrupt/Wait` 与本地 `shell.Shell` 后端；`Session` 只剩 PTY；`CreateOptions` 去掉 `Kind`/`Cwd`；删除 `NormalizeTimeout`、`ChunkBytes`/`FlushInterval`、`ErrCwdOutside`/`ErrCwdInvalid`/`ErrEmptyCommand`/`ErrBusy`/`ErrNotSupported` 与命令脱敏工具（只服务 exec 审计）。
- `internal/backend/terminal.go`：`CreateTerminal` 只接受 `kind=pty`（`ssh` 旧别名）；删除 `ExecTerminal`/`InterruptTerminal`/`createLocalTerminal`；`ListTerminals` 的 kind 过滤只接受 `pty`/`ssh`/`all`（无 local 会话可过滤）。
- `internal/server`：删除 `POST /terminals/{tid}/exec`、`POST /terminals/{tid}/interrupt` 路由；`proto.go` 移除对应错误映射。
- `internal/proto`：`TerminalInfo` 去掉 `cwd`/`running_command`/`timed_out`；`TerminalOutput` 去掉 `running_command`/`timed_out`；删除 `TerminalExecRequest/Response`。输出块固定 `base64`（`system` 块除外）。
- 保留：`GET /terminals`、`POST /terminals`、`output`/`input`/`resize`/`attach`/`DELETE`、`/terminal-targets`、`/shell-jobs`、`options.terminal_enabled`、`terminal_v1`/`terminal_ssh_v1`。

**桌面端**

- `views/terminal/store.js`：删除本地输出轮询、命令输入/历史、`createTerminal`/`sendCommand`/`interruptActive` 与 `runState`/`output` 等状态；首次进入只用内置 `local` 目标创建本机交互终端，没有可用目标时提示配置。
- `template.js`/`render.js`/`ui.js`：删除本地控制台的新建按钮、「中断」/「发送」/输入行与提示条；顶部「新建终端」直接打开交互终端对话框；输出 pane 只保留给后台作业与错误提示。
- `api.js`：删除 `execTerminal`/`interruptTerminal`；`i18n.js` 删除对应词条。
- 桌面端改为要求 `terminal_v1` + `terminal_ssh_v1`，缺少任一即提示升级服务端。

**验证**：`go build ./...`；`go test ./internal/terminal/ ./internal/server/ -run 'TestTerminal|TestShellJobs|TestVersion|TestOutput|TestPendingWriter|TestManager|TestLocalPTY' -count=1`；`cd desktop && pnpm typecheck`。

---

## 17. 输入延迟打点（2026-11-16）

> 需求：终端打字有明显延迟，先量化再决定「改传输」还是「做本地回显」。结论：服务端 + 本机传输合计只有约 2ms（最坏约 8ms），打字手感取决于链路 RTT 与桌面端事件循环，不在服务端处理路径。

**打点位置**（每键一次往返实际经过三段）：

| 段 | 起点 → 终点 | 归属 |
| --- | --- | --- |
| `input_to_echo`（服务端） | `Session.Input` → PTY 产出首批回显字节 | 输入队列 + PTY 写入 + shell/ConPTY 回显 |
| `echo_to_event`（服务端） | 回显字节 → chunk 交给 workspace 事件 broker | `pendingWriter` 的 flush 批量窗口（小缓冲 2ms 快刷） |
| `input_to_echo`（桌面端） | `POST input` 发出 → 首个 SSE 回显块到达 | 网络往返 + Tauri IPC + Rust HTTP + SSE 转发 |
| `queue`（桌面端） | 按键入队 → POST 发出 | 输入单飞队列的等待（上一请求未返回时连打的排队） |

- **服务端（选开）**：`TIGERAGENT_TERMINAL_LATENCY=1` 时 `internal/terminal/latency.go` 为每个会话累积上述两段，每 5s 写一行 Info：`terminal echo latency`（`input_to_echo_*` / `echo_to_event_*`，含 `_samples/_avg/_p50/_p95/_max`）。未设置变量时热路径只多一次 nil 判断：不建对象、不打点、不打日志。
- **桌面端（跟随调试模式）**：`views/terminal/pty.js` 记录 `queue`、`input_to_echo` 与 `xterm_parse`（回显块交给 xterm 到解析完成），每 20 个样本或 5s 写一行 `UI: [TERM][info] input_to_echo … queue … xterm_parse … terminal=t-N` 到 `tigerAgent_debug.log`（设置 → 调试模式 才写）；会话初始化完成时另写一行 `UI: [TERM][info] probe ready terminal=t-N`，用来确认运行中的前端确实包含打点代码。桌面端 `input_to_echo` 减去服务端两段，剩下的就是链路 RTT + 本地事件循环/IPC；若它很小而 `xterm_parse` 很大，瓶颈在渲染而非链路。
- **测量入口**（都不改行为，只在 `-v` 时输出数字）：
  - `go test ./internal/terminal/ -run TestEchoLatencyProbe -count=1 -v`：服务端两段拆分，真实本机 PTY。
  - `go test ./internal/server/ -run TestTerminalEchoLatencyE2E -count=1 -v`：`POST /input` → `terminal_event` 全链路（httptest，loopback）。

**2026-11-16 实测**（Windows 11，服务端本机 `cmd.exe` PTY，loopback）：

| 指标 | avg | p50 | p95 | max |
| --- | --- | --- | --- | --- |
| 服务端 `input_to_echo` | 0.6–0.9ms | 0.03ms | 5.5–7.1ms | 6.4–7.5ms |
| 服务端 `echo_to_event` | 1.54–1.69ms | 1.54–1.55ms | 2.07–2.13ms | 2.16–2.30ms |
| 服务端 `input → event` 合计 | 2.2–2.5ms | 1.6ms | 7.5–8.1ms | 7.7–9.6ms |
| POST → SSE 全链路（含 HTTP） | 2.25ms | 1.63ms | 7.54ms | 8.34ms |
| POST 自身响应时间 | 0.04ms | 0.01ms | 0.11ms | 0.11ms |

- `input_to_echo` 的 p50 只有 0.03ms、p95 却到 5–7ms：ConPTY 偶发一次读阻塞，属 OS 侧抖动，不是代码路径。
- `echo_to_event` 的 p50 ≈ 1.5ms 是 2ms 快刷节拍（`PTYFastFlushInterval`）的必然下限；批量输出仍走 16ms 窗口。
- **结论**：服务端 + 本机传输 ≈ 2ms。桌面端主观卡顿只可能来自 ① 客户端 ↔ 服务端的 RTT（每键一次往返，再叠加单飞队列的 `queue` 等待）② 桌面端主线程（agent 流式输出、整页 `render()`、调试日志都会和按键处理抢帧）。若 `TERM input_to_echo` 只有几毫秒而体感仍慢，问题在本地渲染或按键到 POST 之间的 JS 事件循环，不在链路，也不值得上 WebSocket。

**复查结论（2026-11-16，桌面端实测日志）**：真实原因是客户端读错了 SSE 信封层级 —— `pty.js` 取 `data.payload`，而 `wrapEvent` 对终端事件同样套了 `pubsub.Event`，`proto.TerminalEvent` 在 `data.payload.payload`。结果 `sessions.get(undefined)` 命中不到会话，**所有终端 SSE 输出/状态事件被静默丢弃**，回显只能等 1s 兜底轮询（`startPolling` 每个 `LIST_POLL` 一次 `GET output`），主观就是“打字明显延迟”；服务端与链路一直是 ~2ms，所以服务端打点里看不到问题。修复：`pty.js` 按 `data.payload.payload` 读取（同时兼容拍平信封），`server-api.md` §13.6 的示例补上信封层。判断同类问题最快的信号：日志里从未出现 `terminal_event` 相关处理，且 `TERM input_to_echo` 一直为空、输入后只看到 1s 一跳的输出。
