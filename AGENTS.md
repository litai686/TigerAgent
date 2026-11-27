# tigerAgent — AI 实施规格

两个独立交付物：根目录 Go 服务端 / CLI（`main.go` + `internal/`）与 `desktop/` Tauri 桌面端（独立 git 仓库）。独立构建、独立分发；桌面端不打包、不启动服务端。

本文件约束仓库根。改动涉及 `desktop/` 时先读 [`desktop/AGENTS.md`](desktop/AGENTS.md)，桌面端硬规则与文档索引以该文件为准。

## 命令

| 目的 | 命令 |
| --- | --- |
| 编译 | `go build ./...` |
| 全量单测 | `go test ./internal/... -count=1` |
| 单测 | `go test ./internal/<pkg>/ -run 'TestName' -count=1` |
| 构建二进制 | `build.ps1`（Windows）/ `build.sh` |
| agent 行为 eval | `scripts/eval.ps1` / `scripts/eval.sh`（手动，不接入构建；退出码 0 通过 / 1 回归 / 2 跳过） |
| 判分器自测 | `go test ./internal/eval/ -count=1` |

已知环境抖动（未改动的 HEAD 上可复现，可忽略）：Windows 上 `internal/shell` 的 shebang 测试依赖 `/bin/bash`；`internal/server`、`internal/backend`（`TestBackend_ReloadSkills`）、`internal/workspace`（`TestClientWorkspace_*`）偶发 TempDir 句柄 / `rail3.db` 文件锁失败。

## 代码地图

| 改动对象 | 位置 |
| --- | --- |
| CLI 入口与子命令（cobra） | `internal/cmd` |
| 回合循环、工具、压缩、决策模式、提示词 | `internal/agent`（工具 `internal/agent/tools`，MCP `tools/mcp`） |
| HTTP API 与事件流 | `internal/server`（契约见 `docs/server-api.md`） |
| 生命周期、workspace / session 装配 | `internal/backend`、`internal/app` |
| 配置、持久化、会话 | `internal/config`、`internal/db`、`internal/session` |
| skill 系统与内置 skill | `internal/skills`（`builtin/` 嵌入二进制；先加载 `.agents/skills/builtin-skills`） |
| shell 内置命令 | `internal/shell`（先加载 `.agents/skills/shell-builtins`） |
| hooks | `internal/hooks`（说明见 `docs/hooks/README.md`） |
| 行为 eval 定义 | `internal/eval` |
| 服务端部署脚本 | `desktop/install-server.sh`（nohup）、`desktop/install-server-systemd.sh`（systemd，仅 Linux） |
| 发布镜像 | `sync-release.sh`（源 `litai686/TigerAgent` → 目标 `litai686/tiger`，可重跑；见 `desktop/doc/build-and-release.md`） |

## 硬规则

1. **单一作用域**：Go 服务端 / CLI 只改 `main.go` + `internal/`；桌面端只改 `desktop/`。未经明确指示不在一笔改动里混改两端。
2. **跨端成对**：服务端行为 / 契约变化时，同笔改动同步桌面端消费方（`desktop/src/`、`desktop/src-tauri/`、`desktop/doc/`）与文档，并在提交说明点出两端对应文件。
3. **文档同笔更新**：代码改动必须同步对应文档（映射表 `desktop/doc/conventions.md#文档同步更新强制`）；行为 / 契约变了文档没跟 = 改动未完成。
4. **构建与测试**：每次 Go 改动后跑 `go build ./...` 与相关单测，失败先修再继续。改完需重新编译并单独安装 / 分发。
5. **前端**：桌面端一律用 `pnpm`（禁止 `npm` / `yarn`），前端改动必跑 `pnpm typecheck`；仓库无 linter / formatter / 前端测试框架，不要新增。
6. **只读**：`node_modules/`、构建产物、vendored 代码不改；需要结论先搜源码。
7. **排查日志**：需要日志时按 `desktop/doc/conventions.md` 的类型标记写 `tigerAgent_debug.log`。
8. **对齐上游**：服务端问题优先按上游 admAgent 提交移植（见「上游同步」），不另造实现。
9. **双仓库提交**：根仓库改动提交在仓库根；`desktop/` 改动先在 `desktop/` 内提交一笔，根仓库再镜像提交同一批文件。不得只提交一边；每笔说明只描述本区域，跨端改动互相点名。

## 文档

| 改动前读 | 触发场景 |
| --- | --- |
| [`docs/server-api.md`](docs/server-api.md) | 改 `internal/server`、事件、认证（API 权威文档） |
| [`docs/tcp-tls-ecdsa.md`](docs/tcp-tls-ecdsa.md) | 改 TCP + TLS（ECDSA P-256）传输、客户端连接、管理界面 |
| [`docs/desktop-server-settings.md`](docs/desktop-server-settings.md) | 改 `desktop/src-tauri/src/pages/agent.rs`、`pages/settings.rs`、`internal/backend/settings.go`、`internal/server/settings.go` |
| [`docs/hooks/README.md`](docs/hooks/README.md) | 改 `internal/hooks/`（扩展规划见 `FUTURE.md`） |
| [`docs/project-management-plan.md`](docs/project-management-plan.md) | 改 `internal/server/workspace_*.go`、`desktop/src/views/projects*` |
| [`docs/cloud-integration-plan.md`](docs/cloud-integration-plan.md) | 改 `internal/cloud/`、`internal/server/cloud.go`、`internal/backend/cloud.go` 或桌面端「云电脑」视图（设计稿，待审核） |
| [`desktop/doc/agent-server.md`](desktop/doc/agent-server.md) | 改服务端行为（loop、压缩、提示词、工具与权限边界）；对应上游 `doc/admAgent-server.md` |

## 上游同步（admAgent → 服务端）

- 上游 `https://github.com/autoDeploymentModel/admAgent`；本地副本 `F:/trae/adm/admAgent`，或克隆到已忽略的 `admAgent/`。
- 已同步基线 **`b35124af`（2026-11-27）**，之后逐个提交判断。本次移植：`5c1a1551` 会话列表 `limit/offset` 与消息 `limit/before` 游标分页（server 契约 + swagger + `docs/server-api.md`）、`4c519073` 提示词策略修正（ISO 日期沿用本地带 UTC 偏移的 `formatDate`、git 子目录探测、status 在 Go 内截断、子 agent 输出契约、`prefixBudgetTokens` 9400；`<lsp>` 门控部分剔除）、`0a9d8a6c` 推理强度被模型模板拒绝时自动降级（`internal/llm/client.go`）、`76b8dcda` 工作区切换性能（延迟构建 coordinator、`/agent/init` 幂等且先 `Close`、`ConfigStore.Revision`、技能快照 `WithSkillSnapshot`、git 快照缓存、MCP 单例引用计数、`/config/reload`、`SetCompactMode` 同值跳过、multiedit 参数兼容）、`b0b96a48` `job_output` 默认 120s 长等待（重复调用豁免上限 8）。未采纳：`66ee74b0`/`b35124af` 版本号（自有版本线）、`70cdf4e1`/`266bdb51`（LSP）。
- 文档已同步到 ADM **`b6eeb9b`（2026-11-27）**：补齐 `job_output` 长等待说明、工作区生命周期与切换性能、multiedit 参数兼容；`docs/server-api.md` 与 `desktop/doc/server-api.md` 记录分页参数、`/config/reload`、`/agent/init` 延迟构建语义。LSP 相关文档段落不同步。桌面端消费方已同步：`desktop/src/views/agent/workspace.js` 切工作区改用只读 `/config/reload`（旧版服务端兜底回写 `providers.<key>.name`，不写 api_key）。
- **LSP 已整体删除**：`internal/lsp/**`、LSP 工具（`lsp_*` / `diagnostics` / `references`）、`/v1/lsp/*`、`/lsps*`、`lsp` 子命令与配置键均不存在；仅 LSP 相关的上游提交一律跳过。
- 完整手册：加载 `.agents/skills/upstream-sync/SKILL.md`。最小流程：`git -C <admAgent> log --oneline <基线>..HEAD` → 逐提交 `git diff <sha>^ <sha>` → 补丁内 `github.com/admAgent/admAgent` 全替换为 `github.com/tigerAgent/tigerAgent` → `git apply`。
- 分叉处手工合并，禁止整文件覆盖：`internal/agent/coordinator.go`、`internal/agent/tools/bash.go` 等（`TigerAgentInfo*` 命名、shell denylist、ProjectMemory、桌面端字段）。
- 收尾：改动的 Go 文件 `gofmt -w`；`go build ./...` + `go test ./internal/agent/... ./internal/config/... ./internal/llm/agent/... -count=1`；契约变化同步 `docs/` 与桌面端消费方；提交说明注明上游 commit；同步后更新基线。
- 只同步 Go 服务端；上游 `src/`、`src-tauri/` 不搬（桌面端独立实现），纯 UI 特性也不搬。

## 运行时日志

- `%LOCALAPPDATA%\tigerAgent\cache\tigerAgent.log`（Windows）/ `~/.cache/tigerAgent/tigerAgent.log`（macOS、Linux）：单文件，每次启动截断重写，以内容为准（Windows 目录列表可能显示 0 字节）。
- panic 栈：同目录 `tigerAgent-panic.log`（只追加，超 8MB 轮转 `.prev`）；排查「对话突然中断 / 服务异常退出」先看它。
- 排查「对话突然中断」grep `Loop step response|ending turn|nudg`：`text_bytes=0` 且 `output_tokens` 很大 = 模型输出全漏进 reasoning（本地模型 40k+ 上下文退化的典型症状）。
