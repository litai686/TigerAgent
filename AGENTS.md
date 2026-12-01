# tigerAgent — AI 实施规格

单一交付物：根目录 Go 服务端 / CLI（`main.go` + `internal/`）。服务端通过 `go:embed` 内嵌 `internal/server/webui`，浏览器访问 `http://<server>:<port>/app/` 使用；不再有桌面端、Admin 页面或 TLS/Bearer 连接串模式。

## 命令

| 目的 | 命令 |
| --- | --- |
| 编译 | `go build ./...` |
| 全量单测 | `go test ./internal/... -count=1` |
| 单测 | `go test ./internal/<pkg>/ -run 'TestName' -count=1` |
| 构建二进制 | `build.ps1`（Windows）/ `build.sh` |

已知环境抖动（未改动的 HEAD 上可复现，可忽略）：Windows 上 `internal/shell` 的 shebang 测试依赖 `/bin/bash`；`internal/server`、`internal/backend`（`TestBackend_ReloadSkills`）、`internal/workspace`（`TestClientWorkspace_*`）偶发 TempDir 句柄 / `rail3.db` 文件锁失败。

## 代码地图

| 改动对象 | 位置 |
| --- | --- |
| CLI 入口与子命令（cobra） | `internal/cmd` |
| 回合循环、工具、压缩、决策模式、提示词 | `internal/agent`（工具 `internal/agent/tools`，MCP `tools/mcp`） |
| HTTP API 与事件流 | `internal/server`（契约见 `docs/server-api.md`） |
| Web UI 与登录/会话 | `internal/server/webui`、`internal/server/web.go`、`internal/server/websession.go` |
| 生命周期、workspace / session 装配 | `internal/backend`、`internal/app` |
| 配置、持久化、会话 | `internal/config`、`internal/db`、`internal/session` |
| skill 系统与内置 skill | `internal/skills`（`builtin/` 嵌入二进制；先加载 `.agents/skills/builtin-skills`） |
| shell 内置命令 | `internal/shell`（先加载 `.agents/skills/shell-builtins`） |
| hooks | `internal/hooks`（说明见 `docs/hooks/README.md`） |
| 行为 eval 定义 | `internal/eval` |
| 服务端部署脚本 | `install.sh`（根目录，一键 systemd）、`scripts/install-server.sh`（nohup）、`scripts/install-server-systemd.sh`（systemd，仅 Linux） |
| 发布镜像 | `sync-release.sh`（源 `litai686/TigerAgent` → 目标 `litai686/tiger`，可重跑） |

## 硬规则

1. **单一作用域**：只改 `main.go` + `internal/` + `docs/` + `scripts/` + CI；不存在 `desktop/`，不要恢复桌面端、`src-tauri` 或独立前端仓库。
2. **文档同笔更新**：行为 / 契约变了，同笔更新 `docs/` 与 README；文档没跟 = 改动未完成。
3. **构建与测试**：每次 Go 改动后跑 `go build ./...` 与相关单测，失败先修再继续。改完需重新编译并单独安装 / 分发。
4. **前端**：`internal/server/webui` 是原生 HTML/CSS/JS，无构建步骤、无 `pnpm` / `node_modules`；不要新增打包器、linter 或前端测试框架。改完至少跑一次 `node --check` 检查被改的 `.js`。
5. **只读**：构建产物、vendored 代码不改；需要结论先搜源码。
6. **排查日志**：需要日志时写 `tigerAgent_debug.log`，不要用代码注释和用户沟通。
7. **对齐上游**：服务端问题优先按上游 admAgent 提交移植（见「上游同步」），不另造实现。
8. **提交**：根仓库单仓库提交；提交说明描述本仓库改动，注明上游 commit（如有）。

## 文档

| 改动前读 | 触发场景 |
| --- | --- |
| [`docs/server-api.md`](docs/server-api.md) | 改 `internal/server`、事件、认证（API 权威文档） |
| [`docs/hooks/README.md`](docs/hooks/README.md) | 改 `internal/hooks/`（扩展规划见 `FUTURE.md`） |
| [`docs/project-management-plan.md`](docs/project-management-plan.md) | 改 `internal/server/workspace_*.go`、`internal/server/webui/views/projects*` |
| [`docs/cloud-integration-plan.md`](docs/cloud-integration-plan.md) | 改 `internal/cloud/`、`internal/server/cloud.go`、`internal/backend/cloud.go` 或 Web「云电脑」视图（设计稿，待审核） |

## 上游同步（admAgent → 服务端）

- 上游 `https://github.com/autoDeploymentModel/admAgent`；本地副本 `F:/trae/adm/admAgent`，或克隆到已忽略的 `admAgent/`。
- 已同步基线 **`b35124af`（2026-11-27）**，之后逐个提交判断。本次移植：`5c1a1551` 会话列表 `limit/offset` 与消息 `limit/before` 游标分页、`4c519073` 提示词策略修正、`0a9d8a6c` 推理强度被模型模板拒绝时自动降级、`76b8dcda` 工作区切换性能、`b0b96a48` `job_output` 默认 120s 长等待。未采纳：版本号与 LSP 相关提交。
- **LSP 已整体删除**：`internal/lsp/**`、LSP 工具、`/v1/lsp/*`、`/lsps*`、`lsp` 子命令与配置键均不存在；仅 LSP 相关的上游提交一律跳过。
- 完整手册：加载 `.agents/skills/upstream-sync/SKILL.md`。最小流程：`git -C <admAgent> log --oneline <基线>..HEAD` → 逐提交 `git diff <sha>^ <sha>` → 补丁内 `github.com/admAgent/admAgent` 全替换为 `github.com/tigerAgent/tigerAgent` → `git apply`。
- 分叉处手工合并，禁止整文件覆盖：`internal/agent/coordinator.go`、`internal/agent/tools/bash.go` 等（`TigerAgentInfo*` 命名、shell denylist、ProjectMemory、Web UI 字段）。
- 收尾：改动的 Go 文件 `gofmt -w`；`go build ./...` + 相关单测；契约变化同步 `docs/`；提交说明注明上游 commit；同步后更新基线。
- 只同步 Go 服务端；上游 `src/`、`src-tauri/`、纯 UI 特性不搬。

## 运行时日志

- `%LOCALAPPDATA%\tigerAgent\cache\tigerAgent.log`（Windows）/ `~/.cache/tigerAgent/tigerAgent.log`（macOS、Linux）：单文件，每次启动截断重写，以内容为准。
- panic 栈：同目录 `tigerAgent-panic.log`（只追加，超 8MB 轮转 `.prev`）；排查「对话突然中断 / 服务异常退出」先看它。
- 排查「对话突然中断」grep `Loop step response|ending turn|nudg`：`text_bytes=0` 且 `output_tokens` 很大 = 模型输出全漏进 reasoning（本地模型 40k+ 上下文退化的典型症状）。
