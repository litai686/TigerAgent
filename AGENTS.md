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
| Release 发布 | `.github/workflows/build.yml`（推送 `v*` 标签自动编译并发布到本仓库 Releases） |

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
- 已同步基线 **`690dd178`（2026-12-02）**，之后逐个提交判断。本次移植：`0115469e` 压缩摘要改固定六小节（1 目标 / 2 已确认 / 3 改动 / 4 检查 / 5 死路 / 6 下一步）并按档位动态控篇幅、摘要请求显式关闭思考、`maxAgentSteps` 256→1000、`25bdd0aa` 同一数据目录的代理共享 Rail 3 召回索引并退休被替换的子代理、`314fb88c` 索引惰性加载且失败可重试。此前改动已落地、本次核对确认：`46ac20ba` JSON Lines 附件、`a897994f` JSONL 日志与恢复推断、`a15b5e37` 读后写守卫覆盖度与内容指纹（`a897994f` 的桌面日志源与 `cmd diagnose/logs` 未搬，本仓库以 `/v1/logs` API 与 Web UI 替代）。未采纳：`690dd178` 版本号 bump（保留本地版本线）、全部 LSP 相关文件。
- 上游行为文档已核对到 ADM `1c3d9d7`（`5d69614` Rail 3 索引共享与子代理释放、`1c3d9d7` 摘要六小节与步数预算）；本仓库无 `desktop/doc`，要点已并入本节与 README 核心能力。
- **LSP 已整体删除**：`internal/lsp/**`、LSP 工具、`/v1/lsp/*`、`/lsps*`、`lsp` 子命令与配置键均不存在；仅 LSP 相关的上游提交一律跳过。
- 完整手册：加载 `.agents/skills/upstream-sync/SKILL.md`。最小流程：`git -C <admAgent> log --oneline <基线>..HEAD` → 逐提交 `git diff <sha>^ <sha>` → 补丁内 `github.com/admAgent/admAgent` 全替换为 `github.com/tigerAgent/tigerAgent` → `git apply`。
- 分叉处手工合并，禁止整文件覆盖：`internal/agent/coordinator.go`、`internal/agent/tools/bash.go` 等（`TigerAgentInfo*` 命名、shell denylist、ProjectMemory、Web UI 字段）。
- 收尾：改动的 Go 文件 `gofmt -w`；`go build ./...` + 相关单测；契约变化同步 `docs/`；提交说明注明上游 commit；同步后更新基线。
- 只同步 Go 服务端；上游 `src/`、`src-tauri/`、纯 UI 特性不搬。

## 运行时日志

- `%LOCALAPPDATA%\tigerAgent\cache\tigerAgent.jsonl`（Windows）/ `~/.cache/tigerAgent/tigerAgent.jsonl`（macOS、Linux）：单文件 JSONL，只追加不清空，每行一条事件（`evt`/`msg` + 结构化字段），健康检查与「日志」页读的是同一文件；`TIGERAGENT_CACHE_DIR` 可改目录。
- panic 栈：同文件内 `evt=proc.panic`（含 `stack`），fatal runtime 输出留在 stderr，不再单独写 `tigerAgent-panic.log`；排查「对话突然中断 / 服务异常退出」先按该事件找。
- 排查「对话突然中断」grep `Loop step response|ending turn|nudg`：`text_bytes=0` 且 `output_tokens` 很大 = 模型输出全漏进 reasoning（本地模型 40k+ 上下文退化的典型症状）。
