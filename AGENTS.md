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
8. **服务端改动优先对齐上游 `admAgent`**：同一问题上游已有实现时按上游提交移植（流程见「上游同步」），不要另造一套；同步后更新基线。
9. **主项目 tigerAgent 与 desktop 都要 git commit**：根目录（Go 服务端 / CLI / `docs/`）的改动提交在仓库根；`desktop/` 是独立 git 仓库（`desktop/.git`），桌面端改动必须在 `desktop/` 内单独提交一笔，根仓库再镜像提交同一批文件。两边有对应改动时不允许只提交其中一个仓库；提交说明只描述本区域内容，跨端改动在两笔提交里互相点出对方对应的文件。

## Go 端命令速查（仓库根执行）

- `go build ./...` — 编译检查
- `go test ./internal/... -count=1` — 全量单测（Windows 上 `internal/shell` 的 shebang 测试依赖 `/bin/bash`，`internal/server`、`internal/backend`（`TestBackend_ReloadSkills`）、`internal/workspace`（`TestClientWorkspace_*`：`SetConfigField` 返回 400、`rail3.db` 句柄占用）偶发 TempDir 句柄/文件锁抖动，属环境问题可忽略——均可在未改动的 HEAD 上复现）
- `go test ./internal/agent/ -run 'TestName' -count=1` — 单个测试
- `scripts/eval.sh` / `scripts/eval.ps1` — agent 行为 eval（手动入口，**不接入构建链路**；退出码 0 通过 / 1 回归 / 2 跳过）；判分器自测 `go test ./internal/eval/ -count=1`
- `build.ps1`（Windows）/ `build.sh` — 构建二进制

运行时日志：`%LOCALAPPDATA%\tigerAgent\cache\tigerAgent.log`（Windows）/ `~/.cache/tigerAgent/tigerAgent.log`（macOS、Linux）。单文件、每次启动截断重写（`GlobalLogPath()`），以文件内容为准；注意 Windows 目录列表可能显示 0 字节。panic 栈单独写同目录 `tigerAgent-panic.log`（只追加、超 8MB 轮转 `.prev`；回合 goroutine 的 recover 与 runtime fatal 都进这里），排查“对话突然中断 / 服务异常退出”先看它。排查“对话突然中断”grep `Loop step response|ending turn|nudg`：`text_bytes=0` 但 `output_tokens` 很大 = 模型输出全部漏进 reasoning（典型为本地模型在 40k+ 上下文下退化）。

## 上游同步（admAgent → 服务端）

根目录 `main.go` + `internal/` 由 admAgent（Go 服务端）移植而来，**上游仍在演进，需要持续同步**：

- 上游仓库：`https://github.com/autoDeploymentModel/admAgent`；本地参考副本 `F:/trae/adm/admAgent`，也可克隆到仓库内 `admAgent/`（已被 `.gitignore` 忽略）。
- **已同步基线：`2e67ecec`（2026-11-20）**，本次含：`050d3152` 系统已安装的托管 LSP 不再下发 `fix`（`fixFor`/`Status` 先做 PATH 探测，`exec.LookPath` 命中即视为可用；catalog/`GET /lsps` 不再出现假的 `install_server`）、`2e67ecec` 托管安装作业脱离请求上下文（安装/回滚/卸载 job 改用独立 ctx，取消只走 `POST /v1/lsp/jobs/{id}/cancel`）＋ npm/pip 镜像回退重试（首次用用户配置，失败且未取消时用公共镜像重试一次、返回首次错误）＋ 托管 Node 发行包/校验和按官方源→镜像回退。两个提交只动 `internal/lsp/managed/`，无分叉冲突；上次基线 `b3748328` 的内容见下：`3d3c3358` 版本号（未采纳，tigerAgent 自有版本线）、`f1e423b1` 写工具未读拒绝单独措辞且不计入熔断、`9474f2b8` 展示型参数回落与枚举 schema、`c4520f07` 托管 LSP 安装/修复/运行时（`internal/lsp/managed/`、`/v1/lsp/*` 接口、`lsp` 子命令；分叉处 `StartNamed` 改为上游 `StartByName`/`RestartByName`，`decodeOptionalJSON` 去重）、`b3748328` 同步骤只读工具分段并行执行（`parallelSafeTools` 里 `TigerAgentInfo/LogsToolName`）。下次从 `2e67ecec..HEAD` 继续。
- 同步步骤（完整可执行手册见仓库级 skill [`.agents/skills/upstream-sync/SKILL.md`](.agents/skills/upstream-sync/SKILL.md)，动手前先加载）：
  1. `git -C <admAgent> log --oneline <基线>..HEAD` 列出新提交；
  2. 每个提交 `git diff <sha>^ <sha> > <n>.patch`，把补丁里的 `github.com/admAgent/admAgent` 全部替换为 `github.com/tigerAgent/tigerAgent`；
  3. `git apply` 到本仓库；`internal/agent/coordinator.go`、`internal/agent/tools/bash.go` 等 tigerAgent 已分叉处（`TigerAgentInfoTool` 命名、shell denylist、ProjectMemory、桌面端相关字段）要手工合并，**不要整文件覆盖**；
  4. 改动文件 `gofmt -w`；跑 `go build ./...` 与 `go test ./internal/agent/... ./internal/config/... ./internal/llm/agent/... -count=1`；
  5. 行为/契约变化按「根文档索引」同步 `docs/`，提交说明注明对应的上游 commit。
- 只同步上游 Go 服务端改动；上游 `src/`、`src-tauri/` 桌面端不搬（本仓库桌面端 `desktop/` 独立实现）。**例外：服务端 API/契约变化时，必须同步 `desktop/` 消费方**（`desktop/src/`、`desktop/src-tauri/`、`desktop/doc/`，手工移植不整文件覆盖），流程见 [upstream-sync skill](.agents/skills/upstream-sync/SKILL.md) 第 8 步；纯 UI 特性仍不搬。
- 服务端行为文档对应 ADM 仓库 `doc/admAgent-server.md`（本仓库 `desktop/doc/agent-server.md`），ADM 桌面仓库里的 `docs(server|agent)` 提交也要同步；文档已同步到 ADM `ff3c2e4`（`9c2992f` 的 fix PATH 判定、`ff3c2e4` 的 job ctx 脱离请求上下文与 npm/pip/Node 镜像回退已补进 `docs/server-api.md` §6.7；桌面端消费方（`desktop/src/views/agent/lsp_fix.js`、`tools.js`、`sse.js`、`template.js`、`src-tauri/src/pages/agent.rs`）已按 ADM `0238b1e`/`9c2992f`/`ff3c2e4` 同步：托管目录 `GET /v1/lsp/catalog` + `POST /v1/lsp/fix` job 轮询、202 响应体透传、失败展示原始 `error`/`log_tail`、`state=1/2` 不展示安装、移除启动失败自动修复开关；`desktop/doc/` 的 `server-api.md`（补 §6.7）、`agent-server.md`、`frontend-agent-conventions.md`、`rust-backend.md` 已同步）。更早的 `e99d471` 含数值边界、读后校验、MCP 资源工具、old_string 匹配、写工具熔断计数、preview 回落与枚举 schema、edit 空操作、同步骤分段并行执行与压缩超时各段；`c4520f07` 托管 LSP 的服务端契约已补进 `docs/server-api.md` §6.7。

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
| [`docs/cloud-integration-plan.md`](docs/cloud-integration-plan.md) | 云服务器 API（`serverAPI/`）对接方案（**设计稿，待审核**）：服务端新增 `internal/cloud` 作为云 `/api/v1` 唯一客户端，对内暴露 `/v1/cloud/*`、capability `cloud_v1`、`cloud.json` 会话存储；改 `internal/server/cloud.go`、`internal/backend/cloud.go`、`internal/cloud/` 或桌面端「云电脑」视图前先读 |

## 桌面端

桌面端的开发命令、代码地图、文档映射表与硬规则全部在 [`desktop/AGENTS.md`](desktop/AGENTS.md)。
在 `desktop/` 目录内工作时，除本文件的通用规则外，**必须**先读该文件。
