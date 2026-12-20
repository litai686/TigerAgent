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
- 已同步基线 **`7586833d`（2026-12-19）**，之后逐个提交判断。本次移植：`436474b1` 后台任务配额只统计运行中任务（运行/已完成拆分、已完成 8 小时 128 条保留、尾部环形输出缓冲按需增长、配额报错仅列本会话、删除会话终止本会话任务）；`a7906d83` 会话级复读/空转闸门（按 session 持久 8 步窗口、assistant 输出与工具输入签名、恢复阶梯）；`6bb9fc14` 自适应思考模型降级到低推理档而非失败；`50ef8f57` 无写守卫按工作区 git 指纹判定进展并支持时间预算；`97e2abc5` 确定性等待测试；`931966b5` 后台等待预算/快速轮询提醒、守卫错误码统一、`no_write_*`/`job_wait_*` 配置；`80b436ff` 精简系统提示与 bash 描述（`text/template`、`git push` 硬限制与 attribution 规则同步）；`cd633a78` 复读停轮前提醒并解释上次停轮原因；`fa30b487` 固定 YOLO（删除 `/permissions/skip` 与 `yolo` 字段、权限信息恒 `mode = yolo`）、空转预算只计空闲（扣模型生成与工具耗时、负值禁用）、浏览器校验后按需启动并补会话生命周期日志；`d812660f` 后台任务工作区归属隔离（`shellOwnerID`、`StartForOwner`/`GetOwned`/`KillOwned`/`KillOwner`）；`27195d03` 下载超时不再提前截断并清理失败残留；`24a09f94` 模型正文停止即终稿（移除未完成待办续跑/假完成检测，保留轮首与运行中提醒和 `run_complete.incomplete_todos`）；`b45c62fb` 压缩续跑稳定性（分层切点对齐工具块、摘要只读构建、取消优先返回、续跑跳过中间完成通知、配置源指纹未变跳过重载；LSP 自动重启文件跳过）；`c25163a0` 回合结束日志补齐步数与输出/工具计数（含决策与 panic 路径）、工作区变化重置降为 info、工具错误按固定词表归类+内容哈希、浏览器说明模板精简（LSP 总开关与 LSP 日志部分跳过）。分叉处理：`admAgent_info.go`/`_test.go` 映射为 `tigerAgent_info.go`/`_test.go`（权限段恒输出 `mode = yolo`）；本服务端固定无头，`browser.Manager.Get` 保持 3 参不引入 `headlessOverride`、`BrowserConfig` 无 `headless`，`browser.md.tpl` 保留“无桌面/无头”表述；Web UI `views/agent/permission.js` 移除 `/permissions/skip` 同步改为 no-op，`agent.js`/`skills.js` 创建工作区不再传 `yolo`；`internal/workspace`、`internal/client`、`internal/swagger`、`internal/ui`、`internal/cmd/eval.go`、`cmd/root.go --yolo` 本仓库不存在，跳过；`schema.json` 按当前配置结构重新生成。本次未采纳：`c6b0afe0`/`cf265a11`/`007d4ede`/`d62f4177`/`7586833d` 版本号 bump（保留本地版本线）、全部 LSP 相关文件与接口（`internal/lsp/**`、`lsp_restart`、`options.auto_lsp` 等）；此前未采纳：`ccc417fd` 上游双仓库提交约定（本仓库单仓库）。
- 上游行为文档已核对到 ADM `b33f9e1`（2026-12-18）：`a04de88`/`c9247d1`/`6b099f9` 复读/无写/后台等待改为可继续的暂停提示与守卫错误码、`f5fd9a7` 复读暂停文案改为换一种做法、`6b11071` 固定 YOLO 与旧服务端权限请求兜底、`1f66477` 守卫语义/前缀瘦身/schema 验证、`fddae36` 下载超时与失败清理、`900b60c` 后台任务工作区归属隔离、`095d459` 未完成待办不再续跑（`incomplete_todos` 语义）、`d501be6` 配置未变跳过重载与压缩续跑（LSP 自动重启段跳过）。`b33f9e1` LSP 开关与桌面日志/渲染属桌面端 LSP 与 UI 特性未搬；`8a54582`/`2710e4d`/`37848d7`/`85f38ca`/`39ed19c`/`cf1516b` 属桌面端/构建/发布说明无服务端契约变化。其余 `doc/` 提交属桌面端/UI/CI 文档，无 Go 服务端契约变化，未搬。本仓库无 `desktop/`，要点已并入本节、`docs/server-api.md` 与 README 核心能力。
- **LSP 已整体删除**：`internal/lsp/**`、LSP 工具、`/v1/lsp/*`、`/lsps*`、`lsp` 子命令与配置键均不存在；仅 LSP 相关的上游提交一律跳过。
- 完整手册：加载 `.agents/skills/upstream-sync/SKILL.md`。最小流程：`git -C <admAgent> log --oneline <基线>..HEAD` → 逐提交 `git diff <sha>^ <sha>` → 补丁内 `github.com/admAgent/admAgent` 全替换为 `github.com/tigerAgent/tigerAgent` → `git apply`。
- 分叉处手工合并，禁止整文件覆盖：`internal/agent/coordinator.go`、`internal/agent/tools/bash.go` 等（`TigerAgentInfo*` 命名、shell denylist、ProjectMemory、Web UI 字段）。
- 收尾：改动的 Go 文件 `gofmt -w`；`go build ./...` + 相关单测；契约变化同步 `docs/`；提交说明注明上游 commit；同步后更新基线。
- 只同步 Go 服务端；上游 `src/`、`src-tauri/`、纯 UI 特性不搬。

## 运行时日志

- `%LOCALAPPDATA%\tigerAgent\cache\tigerAgent.jsonl`（Windows）/ `~/.cache/tigerAgent/tigerAgent.jsonl`（macOS、Linux）：单文件 JSONL，只追加不清空，每行一条事件（`evt`/`msg` + 结构化字段），健康检查与「日志」页读的是同一文件；`TIGERAGENT_CACHE_DIR` 可改目录。
- panic 栈：同文件内 `evt=proc.panic`（含 `stack`），fatal runtime 输出留在 stderr，不再单独写 `tigerAgent-panic.log`；排查「对话突然中断 / 服务异常退出」先按该事件找。
- 排查「对话突然中断」grep `Loop step response|ending turn|nudg`：`text_bytes=0` 且 `output_tokens` 很大 = 模型输出全漏进 reasoning（本地模型 40k+ 上下文退化的典型症状）。
