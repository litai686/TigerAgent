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
- 已同步基线 **`25190df5`（2026-12-24）**，之后逐个提交判断。本次移植：`055611bd` 配置并入服务端 `desktop` 段与统一设置/租约接口（`config/desktop_settings.go`、全局 raw 事务、`backend/settings_apply.go`、客户端租约与空闲退出、`/v1/settings` PATCH/import/workdirs、`/v1/config/*`、删除客户端返回 204、`shell` find/xargs 与执行链 panic 恢复、分层压缩「早期历史要点」、终稿待办回写补充步）；`fa97fb16` 文档路径引用；`67bdb413` 子代理并行执行与 usage 记账；`17fa0f37` 未完成待办按进度去重；`7754b3da` 压缩工具组原子归档、任务代理重建、失败计数按当前工具清理、会话 proto 转换移入 `proto`、tokencount 共享、`llm.Error` 统一错误、清理无调用方代码/注释、移除内置 hooks 技能；`574d5614` 上游流中断按可重试流中断处理；`9ad47a70` 统计总览 `/v1/stats/overview` 与只读 SQLite 封装、每步工具调用超限提醒、内置视觉模型名归一化为 `tigerAgent/auto-model`（旧名 `adm-models`/`admImage-model` 自动归一化）、桌面设置默认上下文 128000、前缀预算基线 8800、全仓注释清理；`a2d45abb` 统计总览单遍解析、增量缓存与启动预热。分叉处理：LSP 已整体删除，跳过全部 `internal/lsp`、`lsp_*` 工具/日志与 `options.auto_lsp` 配置字段（设置视图默认 false 的兼容字段保留）；本仓库无 `internal/ui`、`internal/client`、`internal/workspace`、`internal/cmd/eval.go` 等文件，相关改动跳过；`admAgent_info.go`/`_test.go` 映射为 `tigerAgent_info.go`/`_test.go`；内置 provider 保持 `tigerAgent`、模型名 `auto-model`；`internal/server/settings.go` 本地 Web 设置 API 与上游桌面设置 API 冲突：GET `/v1/settings` 合并返回 Web 设置视图与桌面设置视图，POST 保留 Web 语义，PATCH/import/workdirs/统计/配置管理/租约按上游新增并沿用本机访问校验；`internal/config/default.go` 首启仍写内置池模型（`tigerAgent/auto-model`）；`backend` 保留本地 `autoExitOnIdle` 开关，租约空闲退出仅在 `--auto-exit` 开启时生效；测试环境名与数据库名适配为 `TIGERAGENT_*` / `tigerAgent.db` / `.tigerAgent`；`schema.json` 重新生成（新增 `desktop` 段）。本次未采纳：`25190df5` 版本号 bump（保留本地版本线）；此前未采纳：`c6b0afe0`/`cf265a11`/`007d4ede`/`d62f4177`/`7586833d` 等版本号 bump、全部 LSP 相关文件与接口、`ccc417fd` 上游双仓库提交约定。
- 上游行为文档已核对到 ADM `2f20d60`（2026-12-24）：`d084778` 子代理并行执行与 usage 记账、`7b3840d` 未完成待办按进度去重、`97fad61` 模型输出流中断单独归类并提示重试、`2f20d60` 统计总览增量缓存与启动预热、`f05589d`/`603a4e8`/`feac36f` 桌面配置走服务端设置与统计页（LSP 默认关闭部分跳过）、`f20fa63` 文档目录重组（本仓库文档按 `docs/` 适配）。本仓库 `docs/server-api.md` 与 README 已同步新增设置/统计/租约/配置管理接口、内置模型名 `auto-model` 与 hooks 技能改项目级说明；LSP 开关段未搬。此前已核对到 `b33f9e1`（2026-12-18）：`a04de88`/`c9247d1`/`6b099f9` 复读/无写/后台等待暂停提示与守卫错误码、`f5fd9a7` 复读暂停文案、`6b11071` 固定 YOLO 与旧服务端权限请求兜底、`1f66477` 守卫语义/前缀瘦身/schema 验证、`fddae36` 下载超时与失败清理、`900b60c` 后台任务工作区归属隔离、`095d459` 未完成待办不再续跑、`d501be6` 配置未变跳过重载与压缩续跑（LSP 自动重启段跳过），`b33f9e1` LSP 开关与桌面日志/渲染未搬，其余桌面端/UI/CI 文档无 Go 服务端契约变化。本仓库无 `desktop/`，要点并入本节、`docs/server-api.md` 与 README 核心能力。
- **LSP 已整体删除**：`internal/lsp/**`、LSP 工具、`/v1/lsp/*`、`/lsps*`、`lsp` 子命令与配置键均不存在；仅 LSP 相关的上游提交一律跳过。
- 完整手册：加载 `.agents/skills/upstream-sync/SKILL.md`。最小流程：`git -C <admAgent> log --oneline <基线>..HEAD` → 逐提交 `git diff <sha>^ <sha>` → 补丁内 `github.com/admAgent/admAgent` 全替换为 `github.com/tigerAgent/tigerAgent` → `git apply`。
- 分叉处手工合并，禁止整文件覆盖：`internal/agent/coordinator.go`、`internal/agent/tools/bash.go` 等（`TigerAgentInfo*` 命名、shell denylist、ProjectMemory、Web UI 字段）。
- 收尾：改动的 Go 文件 `gofmt -w`；`go build ./...` + 相关单测；契约变化同步 `docs/`；提交说明注明上游 commit；同步后更新基线。
- **不同步上游 tag**：同步上游代码只按 commit 取，不拉取、不保留、不推送上游 tag（`git fetch` 一律带 `--no-tags`，如 `git fetch --no-tags <admAgent> HEAD:refs/adm-upstream`）；误带入的本地上游 tag 立即 `git tag -d` 清理。
- **上游前端同步（`F:\trae\adm\src` → `internal/server/webui`）**：桌面仓库 `F:\trae\adm` 的 Go 服务端在 `admAgent/`，前端 `src/` 按提交单独同步（已同步到 `946aaf7`，含 `f05589d`、`77d7978`、`603a4e8`、`7b3840d`、`97fad61`、`feac36f`、`946aaf7`）。只搬 Web 可用页面与共享件（Agent 视图与子模块、模型管理 `cloud_models.js → views/models.js`、技能、统计页 `/stats`、统一设置访问层 `settings.js`、`icons.js`、`i18n.js` 增量键）；不搬 `titlebar.js`/`app-icon.png`/`model_list.js`（Tauri 窗口与本地模型）、不恢复 LSP 前端（`lsp_fix.js`、工具 LSP tab、设置 LSP 行）与 iLink/微信 Bot。Web 本地适配必须保留：`window.__agent_invoke` / `__agent_listen` / `__agent_state`（上游 `__adm_*` 一律映射回来）、`platform/web-ipc.js` 命令补充（`ensure_agent_server`、`check_adm_agent`、`agent_debug_log_batch`、项目记忆读写、`git-info`，桌面命令 no-op/明确报错）、内置视觉模型键 `tigerAgent/auto-model`（旧键 `tigerAgent/adm-models`/`admImage-model` 兼容）、工作目录创建弹窗与本地 Web 设置/日志/账户页（`views/settings.js` 保留 Web 版；主题/语言写回 `tiger-theme`/`tiger_lang`）；壳层底部导航与静态图标在 `index.html` 通过 `data-agent-icon`（上游 `data-adm-icon` 映射）调用 `icons.js` 注入，不要保留 emoji 图标。改动 `.js` 后逐个 `node --input-type=module --check < file`，并跑 `go build ./...`、相关单测；`docs/server-api.md` / README 契约有变时同步更新。

## 运行时日志

- `%LOCALAPPDATA%\tigerAgent\cache\tigerAgent.jsonl`（Windows）/ `~/.cache/tigerAgent/tigerAgent.jsonl`（macOS、Linux）：单文件 JSONL，只追加不清空，每行一条事件（`evt`/`msg` + 结构化字段），健康检查与「日志」页读的是同一文件；`TIGERAGENT_CACHE_DIR` 可改目录。
- panic 栈：同文件内 `evt=proc.panic`（含 `stack`），fatal runtime 输出留在 stderr，不再单独写 `tigerAgent-panic.log`；排查「对话突然中断 / 服务异常退出」先按该事件找。
- 排查「对话突然中断」grep `Loop step response|ending turn|nudg`：`text_bytes=0` 且 `output_tokens` 很大 = 模型输出全漏进 reasoning（本地模型 40k+ 上下文退化的典型症状）。
