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
- 已同步基线 **`c9762d54`（2026-12-09）**，之后逐个提交判断。本次移植：`35835b0f` 可选内置 `browser` 工具（`internal/browser` + `internal/agent/tools/browser.go`，多 action、按工作区/会话隔离、host 白名单、空闲回收与并发上限、超时/错误契约）及 `4f83f488`、`c9762d54` 两个修复（启动/动作超时、无头启动、连接 deadline 不留在 rod 实例上）；`02b814ed` 归一化变体复读检测（80 rune 窗口近期 ≥6 次即退化）与 `llm.output.degraded` 事件、`reasoning_bytes` 实际字节数；`ccc81604` 工具失败日志只在 `error=true` 时记 `error_kind`/`error_hash`；`d9d12d07` Release 更新内容改为区间全部提交。分叉处理：上游 `internal/config/admin.go`、`internal/server/config_admin.go` 及 `GET/PATCH /v1/config/browser` 不搬（本仓库无桌面配置管理 API），改为在现有 `GET/POST /v1/settings` 的 `browser` 对象读写，`enabled` 变化时重建已初始化工作区工具集；**本服务端为云端部署、无 GUI，`browser` 固定无头运行**，不搬 `browser.headless` 配置/桌面开关与 headed 分支；浏览器环境变量改 `TIGERAGENT_BROWSER_EXE` / `TIGERAGENT_BROWSER_TEST`；`schema.json` 按当前配置结构重新生成（顺带清掉旧 `ServerOptions` 残留）。本次未采纳：`ccc417fd` 上游双仓库提交约定（本仓库单仓库）、`b2697af8` / `c6b0afe0` 版本号 bump（保留本地版本线）。此前已核对：`fd033c45` executil 隐藏控制台窗口、`0115469e` 摘要六小节与步数预算、`25bdd0aa` Rail 3 索引共享与子代理回收、`314fb88c` 索引惰性加载与重试、`46ac20ba` JSON Lines 附件、`a897994f` JSONL 日志与恢复推断、`a15b5e37` 读后写守卫覆盖度与内容指纹。未采纳：`690dd178` 版本号 bump、全部 LSP 相关文件。
- 上游行为文档已核对到 ADM `338ec9a`（2026-12-09）：`2cc9706` 推理退化检测与 `reasoning_bytes` 日志契约、`366442b` `error_kind` 只记失败结果、`7a97d50` 内置 browser 工具（opt-in、生命周期、安全边界、错误契约）、`b744f60` 临时 profile 清理（无头模式开关未搬，服务端固定无头）、`338ec9a` `element_not_found` 与超时语义；本仓库无 `desktop/doc`，要点已并入本节、`docs/server-api.md` 与 README 核心能力。其余 `doc/` 提交属桌面端/UI/CI 文档（`28fec82` executil 约定、`93d2c6e` 切换工作目录回收连接、`0b19740` Release 正文、`245fe34`/`0e73221`/`885d9f0`/`7baea57`/`4bae496` 桌面交互），无 Go 服务端契约变化，未搬。
- **LSP 已整体删除**：`internal/lsp/**`、LSP 工具、`/v1/lsp/*`、`/lsps*`、`lsp` 子命令与配置键均不存在；仅 LSP 相关的上游提交一律跳过。
- 完整手册：加载 `.agents/skills/upstream-sync/SKILL.md`。最小流程：`git -C <admAgent> log --oneline <基线>..HEAD` → 逐提交 `git diff <sha>^ <sha>` → 补丁内 `github.com/admAgent/admAgent` 全替换为 `github.com/tigerAgent/tigerAgent` → `git apply`。
- 分叉处手工合并，禁止整文件覆盖：`internal/agent/coordinator.go`、`internal/agent/tools/bash.go` 等（`TigerAgentInfo*` 命名、shell denylist、ProjectMemory、Web UI 字段）。
- 收尾：改动的 Go 文件 `gofmt -w`；`go build ./...` + 相关单测；契约变化同步 `docs/`；提交说明注明上游 commit；同步后更新基线。
- 只同步 Go 服务端；上游 `src/`、`src-tauri/`、纯 UI 特性不搬。

## 运行时日志

- `%LOCALAPPDATA%\tigerAgent\cache\tigerAgent.jsonl`（Windows）/ `~/.cache/tigerAgent/tigerAgent.jsonl`（macOS、Linux）：单文件 JSONL，只追加不清空，每行一条事件（`evt`/`msg` + 结构化字段），健康检查与「日志」页读的是同一文件；`TIGERAGENT_CACHE_DIR` 可改目录。
- panic 栈：同文件内 `evt=proc.panic`（含 `stack`），fatal runtime 输出留在 stderr，不再单独写 `tigerAgent-panic.log`；排查「对话突然中断 / 服务异常退出」先按该事件找。
- 排查「对话突然中断」grep `Loop step response|ending turn|nudg`：`text_bytes=0` 且 `output_tokens` 很大 = 模型输出全漏进 reasoning（本地模型 40k+ 上下文退化的典型症状）。
