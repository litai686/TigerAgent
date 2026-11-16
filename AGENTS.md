# tigerAgent — 主约束索引

本文件是仓库的**唯一总入口**：范围划分 + 硬规则 + 命令速查 + 文档地图。子模块有独立指南，
动手前按下表打开对应文件，不要凭记忆猜：

| 作用域 | 指南 | 说明 |
| --- | --- | --- |
| 仓库根（Go 服务端 / CLI / TUI） | **本文件** | 根目录 `main.go` + `internal/` |
| 桌面客户端 | [`desktop/AGENTS.md`](desktop/AGENTS.md) | Tauri 桌面端（vanilla JS 前端 + Rust 后端），**硬规则与文档索引以该文件为准** |

`desktop/` 是客户端桌面版本；根目录的 Go 代码是服务端 / CLI，两者独立构建、独立分发。

## 仓库结构

| 路径 | 内容 |
| --- | --- |
| `main.go`、`internal/` | Go 服务端 + CLI（cobra 入口 `internal/cmd`） |
| `internal/agent/` | LLM 回合循环、工具（`tools/`，含 `mcp/`）、压缩、决策模式、提示词 |
| `internal/server/` | Unix socket / Windows named pipe 上的 HTTP API 与事件流（权威接口见 `docs/server-api.md`） |
| `internal/backend/`、`internal/app/` | 应用生命周期、workspace / session / LSP 装配 |
| `internal/terminal/` | 桌面端「终端」的服务端会话：交互 PTY（内置目标 `local` 用 go-pty 在服务端主机开 shell；`transport=ssh` 时服务端 SSH 到目标机 PTY）；输出环形缓冲、控制权租约、断开回收；HTTP 入口在 `internal/server/terminal.go`，SSH 目标机配置在全局数据目录 `terminal-targets.json`（契约见 `docs/server-api.md` §13） |
| `internal/config/`、`internal/db/`、`internal/session/` | 配置、持久化、会话存储 |
| `internal/skills/` | skill 系统与内置 skill（`builtin/`，嵌入二进制） |
| `desktop/` | Tauri 桌面端；其 `src/`（前端）、`src-tauri/`（Rust）、`doc/`（桌面端文档）；另有服务端一键部署脚本 `install-server.sh` |
| `docs/` | 服务端 / 协议 / hooks 文档（见下方根文档索引） |
| `.agents/skills/` | 仓库级 skill（`shell-builtins`、`builtin-skills` 等） |
| `scripts/` | Go 侧脚本：`eval.sh` / `eval.ps1`、`run-labeler.sh` |
| `build.sh` / `build.ps1` | Go 二进制构建脚本 |
| `sync-release.sh` | 发布镜像：把源仓库（默认 `litai686/TigerAgent`）最近一次 Release 的标题 / 说明 / 全部附件推到目标仓库（默认 `litai686/tiger`）并设为 latest，可重跑；见 [`desktop/doc/build-and-release.md`](desktop/doc/build-and-release.md#发布镜像到公开仓库) |

## 硬规则（违反会返工）

1. **先确认改动目标**：Go 服务端 / CLI = 根目录 `main.go` + `internal/`；桌面端 = `desktop/src/` + `desktop/src-tauri/`。未经明确指示不混改两端。
2. **跨端改动要成对**：服务端行为/契约变化时，同一次改动里同步桌面端消费方与文档，并在提交说明里点出两端对应的文件。
3. **改完 Go 代码需重新编译并单独安装/分发**：桌面端不打包也不启动服务端，只通过 TCP + TLS 连接用户在服务器侧自行启动并手动配置的 `tigerAgent`（见 `desktop/AGENTS.md` 与 `desktop/doc/build-and-release.md`）。
4. **代码改动必须同步更新对应文档**：映射表见 [`desktop/doc/conventions.md`](desktop/doc/conventions.md#文档同步更新强制)；行为/契约变了而文档没跟，视为改动未完成。
5. 桌面端一律用 `pnpm`（禁止 `npm`/`yarn`），前端改动必跑 `pnpm typecheck`；仓库没有 linter / formatter / 前端测试框架，不要新增。
6. 复杂问题排查需要日志时，按 `desktop/doc/conventions.md` 的类型标记写 `tigerAgent_debug.log`。
7. 只读外部依赖：`node_modules/`、构建产物、vendored 代码不改；需要结论先搜源码再动手。

## Go 端命令速查（仓库根执行）

- `go build ./...` — 编译检查
- `go test ./internal/... -count=1` — 全量单测（Windows 上 `internal/shell` 的 shebang 测试依赖 `/bin/bash`，`internal/server`、`internal/backend`（`TestBackend_ReloadSkills`）偶发 TempDir 句柄/文件锁抖动，属环境问题可忽略——均可在未改动的 HEAD 上复现）
- `go test ./internal/agent/ -run 'TestName' -count=1` — 单个测试
- `scripts/eval.sh` / `scripts/eval.ps1` — agent 行为 eval（手动入口，**不接入构建链路**；退出码 0 通过 / 1 回归 / 2 跳过）；判分器自测 `go test ./internal/eval/ -count=1`
- `build.ps1`（Windows）/ `build.sh` — 构建二进制

运行时日志：`%LOCALAPPDATA%\tigerAgent\cache\tigerAgent.log`（Windows）/ `~/.cache/tigerAgent/tigerAgent.log`（macOS、Linux）。单文件、每次启动截断重写（`GlobalLogPath()`），以文件内容为准；注意 Windows 目录列表可能显示 0 字节。panic 栈单独写同目录 `tigerAgent-panic.log`（只追加、超 8MB 轮转 `.prev`；回合 goroutine 的 recover 与 runtime fatal 都进这里），排查“对话突然中断 / 服务异常退出”先看它。排查“对话突然中断”grep `Loop step response|ending turn|nudg`：`text_bytes=0` 但 `output_tokens` 很大 = 模型输出全部漏进 reasoning（典型为本地模型在 40k+ 上下文下退化）。

## 根文档索引（`docs/`）

| 文档 | 内容（什么时候读） |
| --- | --- |
| [`docs/server-api.md`](docs/server-api.md) | 服务端 HTTP API 权威文档（端点、事件、认证） |
| [`docs/subagent-model.md`](docs/subagent-model.md) | 子代理独立 LLM 模型（`subagent_model`）设计；改 `internal/agent/coordinator.go`、`internal/config/config.go` 前读 |
| [`docs/tcp-tls-ecdsa.md`](docs/tcp-tls-ecdsa.md) | TCP + TLS（ECDSA P-256）传输方案；客户端连接、管理界面与安全约束 |
| [`docs/desktop-server-settings.md`](docs/desktop-server-settings.md) | 桌面端纯 UI 化：配置（代理 / vision / provider / MCP / 工作目录）全部落到服务端的设计与实施状态；改 `pages/agent.rs`、`pages/settings.rs`、`internal/backend/settings.go`、`internal/server/settings.go` 前读 |
| [`docs/hooks/README.md`](docs/hooks/README.md) | hooks 机制（`PreToolUse` 等）、示例与扩展规划（`FUTURE.md`）；关联 `internal/hooks/` |
| [`docs/project-management-plan.md`](docs/project-management-plan.md) | 桌面端「项目管理」标签页与服务端文件/Git 接口（workspace 相对路径、status/diff、受控 Git 命令目录/执行、capability）；改 `internal/server/workspace_*.go`、`internal/backend/git_commands.go`、`desktop/src/views/projects*` 前读 |
| [`docs/terminal-management-plan.md`](docs/terminal-management-plan.md) | 桌面端「终端」标签页与服务端交互终端 / 后台作业接口（**C 方案 P1 已落地，非交互命令控制台已移除**）：`internal/terminal`（本机/SSH 交互 PTY）、`/terminals`、`/terminal-targets`、`/shell-jobs`、`terminal_v1` / `terminal_ssh_v1`、`terminal-targets.json`、`options.terminal_enabled`；动这两端前先读 |

## 桌面端

桌面端的开发命令、代码地图、文档映射表与硬规则全部在 [`desktop/AGENTS.md`](desktop/AGENTS.md)。
在 `desktop/` 目录内工作时，除本文件的通用规则外，**必须**先读该文件。
