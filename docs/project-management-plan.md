# 项目管理（含 Git 命令管理）标签页 — 开发方案（待审核）

> 状态：**已落地（S1–S5，2026-11-15）**。服务端接口、桌面端视图、i18n、文档同步与单测均已完成；§12 决策点按「推荐」执行，P1/P2 项未实施。
>
> 后续变更（2026-11-14）：项目管理视图已移除 `Git 命令` 面板，右侧 TAB 收敛为 `预览 / 差异`，默认显示源文件内容（差异 TAB 仅对有 Git 变更的文件出现）；受控执行能力当时只保留在源码管理视图（该视图后于 2026-11-20 一并移除，见下条）。主题文档见 [`desktop/doc/frontend-architecture.md`](../desktop/doc/frontend-architecture.md)。
>
> 后续变更（2026-11-20）：新增文件下载到本机——服务端 `GET /v1/workspaces/{id}/files/raw`（原始字节、无大小上限，契约见 [`docs/server-api.md`](server-api.md) §12.2.1），桌面端「预览」旁新增「下载」按钮与文件树右键「下载到本地」（Rust `download_workspace_file` 先弹保存对话框再流式传输，按 `workspace-download-progress` 事件在按钮上显示百分比进度）；项目管理视图空白区禁用浏览器默认右键菜单。
>
> 后续变更（2026-11-21）：项目管理新增**新建与上传**——服务端 `POST /v1/workspaces/{id}/files/create`（`{path, name, is_dir}`，新建空文件/文件夹，同名 409，`.git`/`.tigerAgent` 保留名 403）与 `POST /v1/workspaces/{id}/files/upload`（原始字节体 + `path`/`name`/`overwrite` 查询参数，流式落盘、不设大小上限，契约见 [`docs/server-api.md`](server-api.md) §11.2.5/§11.2.6），capability `workspace_files_create`；桌面端文件区「＋」与目录行右键「新建文件 / 新建文件夹 / 上传文件」，新建走视图内名称输入弹窗，上传走 Rust `upload_workspace_files` 原生多选对话框（流式请求体，按 64 KiB 块读盘，不整文件读入内存、不设大小上限；上传期间预览按钮栏显示实时进度，切换页面不中断）。
>
> 后续变更（2026-11-21）：项目文件树固定隐藏 `.tigerAgent` 目录（tigerAgent 自己的数据目录：配置快照、会话库、撤销快照），与 `.git` 一样由服务端目录列表直接过滤（`internal/backend.IsProjectDataDirName`，契约见 [`docs/server-api.md`](server-api.md) §11.1）。
>
> 后续变更（2026-11-21）：项目管理新增**删除能力**——服务端 `POST /v1/workspaces/{id}/files/delete`（`{path}`，空串即项目根目录；目录连同整棵子树一次性删除；文件系统根目录与服务端用户 home 目录返回 `403`；符号链接只删链接本身），capability `workspace_files_delete`（契约见 [`docs/server-api.md`](server-api.md) §11.2.4）；桌面端文件树右键「删除」、文件头「删除」按钮与工作目录下拉每行的「✕」（或右键该行）「删除项目根目录」，全部先弹视图内确认遮罩（Enter 删除 / Esc 取消）；**项目根目录是物理删除**（整个目录及其中所有文件，当前选中的项目也可删，删完自动切到下一个项目），成功后调用 Rust `remove_workdir` 同步移除 Agent 工作目录列表；服务端 `GET /v1/workspaces` 新增 `exists` 字段（目录已删但工作区未销毁时为 `false`），项目管理只并入 `exists≠false` 的工作区，避免删完根目录切页回来又出现打不开的项目。Agent 页自身的「移除」只从列表移除、不删磁盘文件，当前选中（`is_default`）不能移除。项目管理里只剩最后一个工作目录时不允许删除（✕ 置灰），保证始终有一个可用工作目录。删除项目根目录时优先复用 `GET /v1/workspaces` 里已知的 `workspace.id`（`project.wsId`）直接删；列表里没有时才 `create_workspace`，并在删除成功后用 Rust `stop_workspace_session` 停掉这条为删除临时建立的会话，避免常驻 SSE 指向已删目录。
>
> 后续变更（2026-11-26）：修复「点项目报 `加载项目失败: 创建工作区失败: HTTP 请求失败: client error (Connect)`」。`create_workspace` 原先单独 `build_client` 新开 TCP + TLS 连接（项目页其它请求都走共享 keep-alive 连接池），服务端在 NAT / 反向代理 / 隧道后或重启中时新连接最容易失败；现改为走 `agent_http::shared_client`、传输层失败在同一连接池重试一次（服务端按 path 幂等），传输错误经 `agent_http::describe_error` 带完整原因链（拒绝连接 / 超时 / TLS），失败原因按 `CreateWorkspaceFailure`（Timeout / Transport / Http）分类决定是否补「服务端未运行、恢复后重新点击」提示（不再匹配错误文案）。前端只显示行内错误、点击重试，不额外重试以免叠加连接尝试与延迟。服务端行为未改，详见 [`../desktop/doc/rust-backend.md`](../desktop/doc/rust-backend.md)。
>
> 后续变更（2026-11-20）：项目管理新增**写能力**——服务端 `POST /v1/workspaces/{id}/files/rename`（同父目录改名，文件/目录，目录改名带整棵子树）与 `PUT /v1/workspaces/{id}/files/content`（覆盖已存在的文本文件，`expected_mtime`/`expected_size` 乐观锁，保留 UTF-8 BOM，临时文件 + rename 落盘），capability `workspace_files_write`（契约见 [`docs/server-api.md`](server-api.md) §11.2.2/§11.2.3）；桌面端文件树右键或右侧文件头「重命名」进入内联改名（Enter 提交、Esc 取消），预览头「编辑」进入 textarea 编辑（Ctrl/Cmd+S 保存，409 提示刷新后重试，保存成功后保留编辑态与光标/滚动位置），二进制与被截断文件不可编辑。
>
> 后续变更（2026-11-20）：服务端首次启动（从未配置过 `work_directories`）自动创建 `~/home` 并初始化为默认工作目录（`config.EnsureDefaultWorkDir`，契约见 [`docs/server-api.md`](server-api.md) §1.5）；「项目管理」进入时默认选中默认工作目录（当前工作目录），不再恢复上次浏览的项目，且下拉里不展示服务端 cwd 占位 `.` 的工作区（`isServerCwdPath` 过滤，见 `desktop/src/views/projects/store.js`）。桌面端行为见 [`desktop/doc/frontend-architecture.md`](../desktop/doc/frontend-architecture.md)。
>
> 后续变更（2026-11-20）：**桌面端「源码管理」视图与对应服务端接口已整体移除**——桌面端删除 `desktop/src/views/scm*`、底部 TAB 与路由；服务端删除 `internal/backend/git_commands.go`、`GET /v1/workspaces/{id}/git/commands`、`POST /v1/workspaces/{id}/git/exec`、proto 命令结构与 capability `workspace_git_exec`。本文件中与 Git 命令面板 / 命令目录 / 受控执行相关的段落（含 §4.6、§4.7 及索引、决策点、文件清单）均为历史设计记录；项目管理视图保留文件浏览、Git 状态与差异（§4.1–§4.5）。
>
> 范围：**跨端**。桌面端（`desktop/src/`）新增视图与底部 TAB；服务端（仓库根 `internal/`）新增只读文件/Git 查询接口 + **受控 Git 命令执行接口**（白名单 + 结构化参数）。
> 仓库约定：`internal/`（Agent 源码）当前为**只读**，服务端改动需先审核再实施（`desktop/doc/conventions.md` 第一条）。
> 审核时请重点看 [§12 需审核的决策点](#12-需审核的决策点) 与 [§4 服务端 API](#4-服务端-api需审核)。
>
> **一页结论**：新增 6 个服务端接口（文件树/内容/status/diff + 命令目录 + 受控执行）与 3 个 capability；桌面端新增 `#/projects` 视图（项目列表 / 懒加载文件树 / 预览 / 差异 / Git 命令面板），**不改 Rust**；服务端 `internal/` 改动需审核后再实施。

---

## 目录

- [1. 需求与范围](#1-需求与范围)
- [2. 现状调研（设计依据）](#2-现状调研设计依据)
- [3. 总体方案](#3-总体方案)
- [4. 服务端 API（需审核）](#4-服务端-api需审核)
- [5. 服务端实现要点](#5-服务端实现要点)
- [6. 桌面端设计](#6-桌面端设计)
- [7. UI / 交互规范](#7-ui--交互规范)
- [8. 前端状态模型与关键算法](#8-前端状态模型与关键算法)
- [9. 精准改动清单（文件级）](#9-精准改动清单文件级)
- [10. 测试计划](#10-测试计划)
- [11. 文档同步清单](#11-文档同步清单)
- [12. 需审核的决策点](#12-需审核的决策点)
- [13. 实施阶段与排期](#13-实施阶段与排期)
- [附录 A：接口 JSON 示例](#附录-a接口-json-示例)
- [附录 B：Git 输出样例与解析规则](#附录-bgit-输出样例与解析规则)
- [附录 C：新增 i18n 文案](#附录-c新增-i18n-文案)
- [附录 D：参考代码位置](#附录-d参考代码位置实现时按符号搜索)

---

## 1. 需求与范围

### 1.1 需求原文拆解

用户原话：

> 底部 TAB 栏，增加一个"项目管理"，项目管理页面布局可以参考 VSCode，左边是当前加载过项目目录列表，选中后列出当前项目目录所有文件夹和文件目录，文件可以点击在右边查看，如果该项目有 git 管理，不同 git 状态文件夹和文件名称不同颜色高亮，点开后，右侧还可以查看 git 变更对比。

拆成可验收的功能点：

| # | 功能点 | 说明 |
| --- | --- | --- |
| F1 | 底部 TAB 新增「项目管理」 | 与现有 Agent / 技能管理 / 设置 并列，路由 `#/projects` |
| F2 | VS Code 式左右布局 | 左侧项目列表 + 文件树，右侧文件内容区 |
| F3 | 项目列表 = 当前已加载的项目目录 | 桌面端工作目录列表 ∪ 服务端当前 workspace |
| F4 | 选中项目后展示该目录下全部文件夹/文件 | 目录懒加载（展开时拉取子项），不受 agent 工具的忽略规则影响 |
| F5 | 点击文件在右侧查看 | 只读预览：文本 + 行号；二进制/超大文件给明确提示 |
| F6 | Git 项目的文件/文件夹按状态着色 | 未跟踪/新增/修改/删除/重命名/冲突 区分颜色 + 字母徽标 |
| F7 | 点开变更文件可看 Git 差异 | 右侧「预览 / 差异」切换；支持「工作区 / 暂存」对比 |
| F8 | Git 常用命令面板（执行与管理） | 在项目页内按分组执行常用 Git 命令（状态/日志/拉取/提交/分支/撤销等），输出与退出码可见；命令可收藏、搜索、查看历史；见 §4.6/§4.7 与 §7.9 |

### 1.2 本期范围（P0）

- 上述 F1–F8 全部。
- 只支持**文本文件预览**（UTF-8 / UTF-8 BOM）。图片、PDF、Office 预览不在本期。
- 文件内容保持**只读**；Git 写操作仅通过**受控命令面板**执行（服务端白名单 + 结构化参数 + 危险命令二次确认），不提供任意 shell / 任意 git 参数。

### 1.3 非目标（明确不做，避免返工）

1. **不做文件编辑与保存**：本期右侧是查看器。写入涉及并发写保护（同目录多会话并行）、撤销快照、权限审批，超出「查看」需求。
2. **不做服务端文件系统实时监听（fs watcher）**：服务端目前没有 watcher，新增 watcher 属于独立工程（inotify/FSEvents/ReadDirectoryChangesW 跨平台 + 事件合并）。本期用「事件提示 + 手动刷新 + 低频轮询」替代，见 §8.4。
3. **不新增前端依赖**：仓库无打包器、无框架、无高亮库；不引入 syntax highlighting / monaco / codemirror。
4. **不修改客户端本地文件系统访问**：桌面端可能连远程服务端，项目文件在服务端主机上，所有文件/Git 数据必须走服务端 HTTP（见 §2.2）。
5. **不改鉴权模型**：新接口复用现有 Bearer token / TLS 链路，不新增权限体系。
6. **不在项目页内做工作目录的增删**：P0 只读使用现有工作目录列表（Agent 页已有的增删入口）。P1 再评估「添加项目」按钮（复用目录浏览弹窗，见 §13）。
7. **不做任意命令执行**：Git 命令面板只接受服务端内置命令 id + 结构化参数；不允许用户输入任意 flag 或 shell 片段。自定义命令（受限模板）列为 P1，需单独审核（§12 Q10）。
8. **Git 命令不纳入 Agent 撤销快照**：`reset --hard`、`clean -fd`、`restore` 等造成的数据丢失无法通过 Agent 的撤销入口恢复；UI 必须强提示（§7.9）。

### 1.4 验收标准

| 编号 | 验收项 |
| --- | --- |
| AC1 | 底部出现「项目管理」TAB，点击进入 `#/projects`；刷新/重启后 hash 路由可直达 |
| AC2 | 左栏展示全部已加载工作目录与服务端已有 workspace（按路径去重），默认选中上次使用的项目 |
| AC3 | 选中项目后展示根目录条目；展开目录按需加载子项；目录/文件排序规则为「目录优先、名称不区分大小写」 |
| AC4 | 点击文件，右侧显示内容与行号；二进制、读取失败、超出大小上限均有明确占位提示 |
| AC5 | Git 仓库项目：修改=黄色、未跟踪/新增=绿色、删除=红色（删除线）、重命名=蓝色、冲突=紫红色加粗；**文件与文件夹名称都按状态着色**（目录取子树最高优先级）；文件行带字母徽标 |
| AC6 | 非 Git 项目：不显示任何 Git 颜色，状态栏提示「非 Git 仓库」，差异入口禁用 |
| AC7 | 变更文件右侧可切到「差异」：正确渲染 hunk、`+/-` 行底色；未跟踪文件以「全新增」形式展示；二进制差异有提示 |
| AC8 | 「工作区 / 暂存」切换可用（仅在有对应变更时高亮可选）；切换后请求 `staged` 参数正确 |
| AC9 | 所有新增文案中/英双语；默认暗色与 `light` 主题下颜色对比度可读（见 §7.6） |
| AC10 | Agent 运行中点击该 TAB 与现状一致：被 `navigateTo` 拦截并提示（P0 沿用现有规则，见 §12 Q3） |
| AC11 | `go build ./...`、`go test ./internal/server/ ./internal/backend/ -count=1`、`pnpm typecheck` 全部通过；`docs/server-api.md` 两份同步更新 |
| AC12 | Git 项目右侧出现「Git 命令」TAB，命令按「查看 / 同步 / 变更 / 危险操作」分组；非 Git 或未安装 git 时整面板禁用并给出原因 |
| AC13 | 执行只读命令（status/log/branch/remote/tag/diff --stat/stash list）输出正确，退出码、耗时、截断提示可见；命令预览与实际 argv 一致 |
| AC14 | 写操作（add/commit/fetch/pull/push/stash/switch/merge）成功后，状态栏、文件树颜色、当前预览/差异自动刷新；并发执行返回 409 并提示 |
| AC15 | 危险命令（reset --hard / clean -fd / branch -d / restore 丢弃改动）必须强确认（输入目标名或勾选红色确认），未确认请求被服务端拒绝；`git` 非 0 退出以 `200 + exit_code` 返回而不是 HTTP 错误 |

---

## 2. 现状调研（设计依据）

> 以下均为当前代码事实，实施前若代码已变化，以代码为准并同步修正本方案。

### 2.1 桌面端外壳与视图约定

| 事实 | 位置 |
| --- | --- |
| 底部 TAB 当前固定为 **Agent \| 技能管理 \| 设置**，DOM 在 `#hardware-bar` | `desktop/src/index.html` |
| TAB 样式选择器为 `#settings-btn, #agent-btn, #skills-btn`（基础 / hover / active / active 图标共 4 组规则） | `desktop/src/index.html` |
| hash 路由表 `routes`，未知路由回退 `/agent` | `desktop/src/index.html` `renderRoute()` |
| 导航高亮 `setActiveNav()` 内部硬编码 `["agent-btn","skills-btn","settings-btn"]` | `desktop/src/index.html` |
| Agent 运行中禁止离开 Agent 页：`navigateTo()` 与 `renderRoute()` 双重拦截（`window.__agent_state.agentBusy`） | `desktop/src/index.html`；状态由 `desktop/src/views/agent/store.js` 的 `syncAgentBusy` 维护 |
| 视图为独立 ESM，默认导出 `{ template, mount(root, params), unmount() }`；样式内联、选择器带视图前缀；新代码不得加 `@ts-nocheck` | `desktop/doc/frontend-architecture.md` |
| 视图通过 `window.__agent_invoke` 调 IPC；HTTP 统一走 `invoke("agent_http_request", { method, path, body })` | `desktop/src/views/agent/api.js` |
| SSE 事件通过 Tauri 事件 `agent-sse-event` 转发，payload `{ type, data, workspace_id }`；`data` 是服务端 pubsub 信封 `{type,payload}` | `desktop/src-tauri/src/pages/agent.rs` `forward_sse_events`；`desktop/src/views/agent/sse.js` |
| 工作目录：Rust 命令 `get_workdirs` 返回 `[{path,is_default}]`，与服务端 `settings.work_directories` 同步 | `desktop/src-tauri/src/pages/agent.rs`；`desktop/src/views/agent/workspace.js` |
| 创建工作区并启动该 workspace 的 SSE 转发：Rust 命令 `create_workspace({path, clientId})`；已存在同 path 时服务端返回原 workspace，Rust 复用活 SSE 任务 | `desktop/src-tauri/src/pages/agent.rs` `create_workspace` |
| 切换「当前激活 workspace」：`switch_workspace` 设置 `active_workspace_id`，`start_agent_server` 首次启动时也会设置；**`create_workspace` 不设置** | `desktop/src-tauri/src/pages/agent.rs` |
| i18n：原文即 key，EN 词典在 `desktop/src/i18n.js`；视图内用 `import { t as _t }` 拼模板（参考 `skills.js`） | `desktop/src/i18n.js`、`desktop/src/views/skills.js` |
| 类型检查：`pnpm typecheck`（`jsconfig.json` 的 `checkJs`，`src/**/*.js`）；无 linter/formatter/前端测试框架 | `desktop/jsconfig.json`、`desktop/AGENTS.md` |

### 2.2 为什么文件/Git 数据必须来自服务端

桌面端只有一种连接方式：**连用户自行启动的 TCP + TLS 服务端**（`desktop/AGENTS.md` 硬规则 2）。工作目录、workspace、文件全部位于**服务端主机**，客户端可能完全在另一台机器：

- 桌面端在本地 `fs` 读路径会得到「客户端机器上的同名路径」，远程部署时必然错。
- 现有 `GET /v1/workspaces/{id}/git-info` 的设计注释已经写明这一教训（“running git rev-parse on the desktop would answer about the wrong machine”），必须沿用同一原则。
- 因此文件/Git 查询都做成**服务端 HTTP 只读接口**，写操作集中到受控的 Git 命令执行接口（§4.7），桌面端只做展示与参数收集。

### 2.3 服务端现有能力盘点（决定「新增什么」）

| 现有接口/能力 | 结论 |
| --- | --- |
| `GET /v1/workspaces` / `GET /v1/workspaces/{id}` | 可拿到 workspace 的 `id`、`path`，用于项目列表与服务端 workspace 对齐 |
| `GET /v1/workspaces/{id}/git-info` | 仅 `{path, exists, git_installed, is_repo}`，**不够**：无分支/状态/差异 |
| `GET /v1/fs/list?path=` | 仅单层、且按「允许根目录」（用户主目录、服务端工作目录、配置的工作目录）放行，面向工作目录选择器。直接复用会把项目页的访问面扩大到整个主目录，且不含文件内容，不适合 |
| `POST /v1/fs/validate` | 路径存在/可写校验，与浏览无关 |
| `GET /v1/version` | 返回 `capabilities` 数组（如 `settings_v1`、`fs_list`），已有「老服务端降级提示」的先例，可直接扩展 |
| `GET /v1/workspaces/{id}/filetracker/*` | 记录 Agent 读过哪些文件，不是文件内容接口 |
| SSE 事件 `file`（`pubsub.PayloadTypeFile`） | Agent 改动文件后的事件，可作为项目页刷新提示（不是完整 fs 事件） |
| 服务端 workspace 生命周期 | 最后一个客户端 SSE 流断开且无 hold 时，`Backend.teardown` 会销毁该 workspace（`internal/backend/backend.go` `detachStream`/`teardown`）。**项目页要浏览某个项目，必须确保它有活跃 SSE 会话，否则接口会 404** |
| `internal/fsext` | 已有 `commonIgnoredDirs`、`FastGlobWalker.ShouldSkip/ShouldSkipDir`、`ListDirectory`（目录优先排序、limit、truncate），可在服务端复用其忽略/排序语义 |
| `internal/backend/git.go` | 已有 `GitInfo` 探针（`git rev-parse --is-inside-work-tree`，10s 超时，区分「git 未安装」与「不是仓库」），新 Git 接口沿用同一实现风格 |
| `internal/diff` | `GenerateDiff` 只对「两份内容」生成 unified diff；Git 差异需要相对索引/HEAD 的语义（staged、重命名、二进制、过滤器），直接复用需要先自行取两份内容再算，语义与 git 不一致；本期用 `git diff` 原生输出 |
| `POST /v1/workspaces/{id}/agent/sessions/{sid}/shell` | 已有「会话内 shell」：任意命令字符串、PTY、输出写入会话消息，且需要 `sid`。**不复用**：无 git 白名单、无参数校验、会污染对话历史、无命令级超时；直接拿它做命令面板等于开放任意远程 shell |
| `internal/agent/tools/safe.go` | 已有 `gitReadOnlySubcommands`（blame/diff/log/status 等）作为 Agent bash 自动放行的分级先例；命令面板的「只读 / 写入 / 危险」分级参考同一思路，但执行实现不复用 |
| `internal/shell` | 嵌入式 shell（mvdan/sh 语法），面向 Agent bash 工具；Git 命令面板**不走它**（直接 `exec.Command` 参数数组，不经 shell 解释） |

**结论：需要新增 4 个只读查询接口（目录/内容/status/diff）+ 1 个命令目录接口 + 1 个受控执行接口，以及 3 个 capability 标记（`workspace_files` / `workspace_git` / `workspace_git_exec`）。**

### 2.4 实测记录（Windows + Git 2.x，实施前建议在 Linux/macOS 复验）

| 结论 | 验证方式 |
| --- | --- |
| 子目录执行 `git status --porcelain=v1`，路径相对**仓库根**，`status.relativePaths` 对 porcelain 无效 | 仓库 `sub/` 下修改/新增文件，输出 `sub/...`；`git rev-parse --show-prefix` = `sub/` |
| `git diff --relative -- <path>` 的 `<path>` 按**当前目录**解释 | 在 `sub/` 传 `sub/deep/a.txt` 得到空 diff；传 `deep/a.txt` 正常 |
| 子目录直接 `git add -A` 会暂存**整个仓库**；`git add -A -- .` 只暂存当前子树 | 在 `sub/` 分别执行两条命令后看 `git status` |
| `git stash push -- .` 只 stash 当前子树 | 在 `sub/` 执行后，仓库根其它改动仍留在工作区 |
| `git clean -nd` / `-fd` 只作用于当前目录子树 | 在 `sub/` 执行只列出/清理 `sub/` 下未跟踪文件 |
| `git restore --staged -- .` 在无 HEAD 的新仓库失败（`could not resolve HEAD`）；`git reset -- .` 成功 | 空仓库 `git add a.txt` 后分别执行 |
| `git status --porcelain=v1 -z` 的重命名条目为 `R  new\0old\0`（路径不做引号转义） | 仓库内 `git mv` 后用 `tr '\0' '\n'` 查看 |

---

## 3. 总体方案

### 3.1 架构与数据流

```
┌──────────────────────── 桌面端（Tauri WebView，可能有远程）────────────────────────┐
│  index.html（底部 TAB / 路由 / 忙碌拦截）                                            │
│      └─ #/projects → src/views/projects.js（+ src/views/projects/*）                │
│             ├─ invoke("get_workdirs")           ← 项目列表（Rust 本地缓存，服务端同步）│
│             ├─ invoke("create_workspace")       ← 选中项目 → 确保 workspace + SSE    │
│             ├─ invoke("agent_http_request")     ← 文件树 / 内容 / git status / diff   │
│             └─ listen("agent-sse-event")        ← file / run_complete → 刷新提示      │
└───────────────────────────────┬─────────────────────────────────────────────────────┘
                                │ TCP + TLS（Bearer token）
┌───────────────────────────────▼─────────────────────────────────────────────────────┐
│ 服务端 tigerAgent --host tcp://…                                                     │
│  GET /v1/workspaces/{id}/files            （新增，单层目录列表）                      │
│  GET /v1/workspaces/{id}/files/content    （新增，文本内容，限额）                    │
│  GET /v1/workspaces/{id}/git/status       （新增，porcelain -z 解析）                 │
│  GET /v1/workspaces/{id}/git/diff         （新增，native unified diff）               │
│  GET /v1/workspaces/{id}/git/commands     （新增，命令目录：id/分组/风险/参数 schema）  │
│  POST /v1/workspaces/{id}/git/exec        （新增，白名单命令执行，结构化参数）          │
│  GET /v1/version → capabilities += workspace_files / workspace_git / workspace_git_exec │
│  底层：backend.GetWorkspace(id).Path + os.ReadDir / os.ReadFile + git 子进程          │
└──────────────────────────────────────────────────────────────────────────────────────┘
```

### 3.2 关键设计决策

| # | 决策 | 理由 | 被否掉的替代方案 |
| --- | --- | --- | --- |
| D1 | 文件与 Git 全部走**服务端 HTTP** | 文件在服务端主机；远程部署是常态 | 客户端本地 `fs`/Rust 读本地文件（远程必错） |
| D2 | 新增 **workspace 作用域**接口，而不是复用 `/v1/fs/list` | 项目页只允许浏览选中的项目目录，不扩大到用户主目录；且需要文件内容 | 复用 `fs/list`（访问面过大、无内容）；直接给整个 home 开只读接口（安全问题） |
| D3 | 文件树**按目录懒加载**（一次一层） | 大仓库全量递归代价不可控；懒加载天然有界 | 全量递归树（慢、内存大、易被 node_modules 拖死） |
| D4 | Git 状态由服务端解析 `git status --porcelain=v1 -z`，**目录状态由前端聚合** | 状态是「路径 → X/Y」映射，一份映射就能给整棵树着色；目录聚合是纯 UI 逻辑 | 每个目录一次 git 调用（慢）；服务端生成整棵树（耦合 UI） |
| D5 | Git 差异直接返回 `git diff` 的 **unified 文本**，前端解析渲染 | 服务端零格式化逻辑；前端可完全控制行号/折叠/配色 | 服务端解析成结构化 hunk（多一层协议与测试）；用 `internal/diff` 重算（与 git 语义可能不一致） |
| D6 | 刷新 = **事件提示 + 手动刷新 + 低频轮询** | 服务端没有 fs watcher；轮询 git 是 spawn 进程，必须限频 | 服务端新增 fs watcher（独立工程）；每秒轮询（大仓库 CPU 打满） |
| D7 | 项目列表 = **工作目录 ∪ 服务端 workspaces** | 工作目录是持久化的用户意图；workspace 是当前可浏览的实体（含默认工作区） | 只列工作目录（漏掉默认 workspace/其它客户端建的）；只列 workspace（重启后列表为空） |
| D8 | 选中的项目若没有 workspace，用 `create_workspace` **按需创建** | 新接口都要求 `{id}`；该命令同时保证 SSE 存活（否则 workspace 会被回收） | 新增一套「无 workspace 的路径浏览 API」（重复鉴权/包含性判断）；直接读 `fs/list`（见 D2） |
| D9 | **文件内容只读**（不做编辑器保存）；写操作只通过受控 Git 命令面板 | 文件编辑需要并发写保护、撤销快照与冲突处理；Git 写操作则可以由 git 自身事务/`index.lock` 兜底 | 顺手加文件编辑（并发覆盖 Agent 修改，风险高）；Git 也只读（功能价值不足） |
| D10 | 二进制判定与 Agent `view` 工具一致：**非 UTF-8 即二进制** | 仓库已有统一口径，避免同一文件在不同入口表现不同 | 用扩展名白名单（误判多）；用 `file` 命令（跨平台依赖） |
| D11 | 新增 capability `workspace_files` / `workspace_git` / `workspace_git_exec` | 老服务端没有接口；`/v1/version` 已有 capabilities 先例，可给出明确「请升级服务端」提示 | 靠 404 文本猜（`404 page not found` 与业务 404 混淆） |
| D12 | Git 命令统一 `-C <workspace>` + 参数数组，不经过 shell | 无注入面；路径以 `--` 隔断，避免以 `-` 开头的文件名被当参数 | 拼 shell 字符串（命令注入） |
| D13 | Git 命令面板**只执行服务端内置命令目录**中的 id，参数按 schema 校验 | 任何「自由 flag / 自由字符串」都会让一键操作变成任意 git 代理；白名单 + 固定 argv 模板才能覆盖危险命令确认 | 允许用户输入完整 git 命令行（等价开放远程 shell）；复用会话 shell 接口（见 §2.3） |
| D14 | 命令分为 `read` / `write` / `danger` 三级，`danger` 必须强确认；不提供 `push --force`、`rebase`、`cherry-pick` | 破坏性操作需要显式二次确认；强推/改写历史在 P0 收益低、风险高 | 一次性上全部 git 子命令（确认成本高、误操作面大） |
| D15 | 执行串行：写类命令按 workspace 互斥（TryLock → 409），读类不锁；git 非 0 退出用 `200 + exit_code` 返回 | 避免 `index.lock` 争抢与并发写坏工作区；UI 需要区分「HTTP 失败」与「git 命令失败」 | 全局串行（读命令互相阻塞）；把非 0 当 HTTP 500（前端无法展示 stderr） |
| D16 | 执行后按命令的 `mutates` 标记自动刷新状态/树/当前文件 | 用户期望一键 pull/reset 后界面立刻反映；刷新复用 §8.4 同一套调度 | 让用户手动刷新（体验差）；无条件全量刷新（大仓库开销） |
| D17 | P0 的「管理」= 收藏 / 搜索 / 分组 / 最近历史（localStorage）；自定义命令 P1 受限模板 | 自定义命令若允许任意 flag，会绕过 D13/D14；受限模板还需要服务端配置存储与二次审核 | P0 直接开放自定义命令行（安全边界失控） |

---

## 4. 服务端 API（需审核）

### 4.1 通用约定

- 前缀 `/v1`：查询接口为 `GET`、无副作用；**唯一的写操作是 `POST .../git/exec`**（白名单命令 + 结构化参数 + workspace 级写互斥）。全部沿用现有 Bearer token / TLS 鉴权（`authHandler` 覆盖所有 `/v1/*`，无需改动）。
- 响应统一 `application/json`；错误体 `{ "message": "..." }`（`proto.Error`）；handler 内用 `jsonEncode` / `jsonError`（`internal/server/proto.go`）。
- **路径参数一律是 workspace 相对路径**，使用 `/` 分隔（服务端内部用 `filepath.FromSlash` 转换）。空串 = workspace 根。
- 服务端必须拒绝：绝对路径、盘符/UNC、`..` 上跳、NUL、解析符号链接后逃出 workspace、`.git/` 内部路径（内容接口）。
- 所有接口对**不存在 workspace** 返回 `404`（`backend.ErrWorkspaceNotFound`，沿用 `handleError`）。
- 新增 capability：`internal/backend/backend.go` `VersionInfo()` 的 `Capabilities` 增加 `"workspace_files"`、`"workspace_git"`、`"workspace_git_exec"`。

### 4.2 `GET /v1/workspaces/{id}/files`

列出**单层**目录。

| 参数 | 位置 | 必填 | 说明 |
| --- | --- | --- | --- |
| `id` | path | 是 | workspace ID |
| `path` | query | 否 | 相对目录，默认 `""`（根） |
| `show_hidden` | query | 否 | `0` 时过滤以 `.` 开头的条目；默认 `1`（展示，和 VS Code 一致，`.git` 除外） |

响应 `200`：

```json
{
  "path": "src/views",
  "entries": [
    { "name": "agent",       "path": "src/views/agent",    "is_dir": true,  "size": 0,     "mtime": 1726300000, "symlink": false, "external": false, "hidden": false },
    { "name": "agent.js",    "path": "src/views/agent.js", "is_dir": false, "size": 12345, "mtime": 1726300000, "symlink": false, "external": false, "hidden": false }
  ],
  "truncated": false
}
```

语义与实现：

- `os.ReadDir` 后 `entry.Info()`（失败跳过该条，不整体失败）；排序：目录优先，其次名称 `strings.ToLower` 比较（与 `internal/server/fs.go` 的 `fsEntry` 一致）。
- 单目录最多 **2000** 条（与 `fs/list` 同口径），超出置 `truncated:true`（不静默）。
- 永远不返回 `.git` 目录本身；其余隐藏文件返回，`hidden` 字段让前端可切换过滤。
- 符号链接：`Lstat` 判断 `symlink:true`，再 `EvalSymlinks` 判断目标是否在 workspace 内（`external`）：目标在工作区内且为目录 → `is_dir:true`，可展开；目标在 workspace 外 → `external:true`，前端禁用展开/预览并提示「链接指向项目外」；目标为文件且在工作区内 → 正常预览（内容接口仍会再校验一次）。
- **响应里的 `path` 始终是逻辑相对路径**（基于请求的 `path` 与条目名拼接），不是 `EvalSymlinks` 后的物理路径——否则树节点 key 会跳到真实目录，展开/选中状态与 git status 映射全部错位。物理路径只用于服务端文件系统操作。
- 目录不存在/不可读 → `400`（与 `fs/list` 一致），消息带服务端错误原因。

### 4.3 `GET /v1/workspaces/{id}/files/content`

读取文本文件内容。

| 参数 | 位置 | 必填 | 说明 |
| --- | --- | --- | --- |
| `id` | path | 是 | workspace ID |
| `path` | query | 是 | 相对文件路径 |
| `max_bytes` | query | 否 | 读取上限，默认 `1048576`（1 MiB），`4096` 下限、`8388608`（8 MiB）上限，越界截到边界 |

响应 `200`：

```json
{
  "path": "README.md",
  "size": 8123,
  "mtime": 1726300000,
  "binary": false,
  "encoding": "utf-8",
  "truncated": false,
  "line_count": 123,
  "content": "# tigerAgent\n..."
}
```

语义：

- `binary:true` 时 `content:""`（调用方展示占位），`encoding:""`。
- `encoding`：`utf-8` 或 `utf-8-bom`（前端展示前剥 BOM）。
- 读取前 `os.Stat`：目录 → `400`；不存在 → `404`；权限错误 → `400`。
- 读 `max_bytes` 后判断 `utf8.Valid`；`truncated` 表示「还有剩余字节未读」。截断点可能切在多字节字符中间：服务端回退到上一个合法 UTF-8 边界再返回。
- 二进制判定与 Agent `view` 工具一致（`utf8.ValidString`）；**不**做扩展名白名单。
- 内容不做日志输出（隐私）；现有请求日志只记录 URL。
- 服务端对 `.git/` 前缀直接 `403`。

### 4.4 `GET /v1/workspaces/{id}/git/status`

返回仓库状态快照。

| 参数 | 位置 | 必填 | 说明 |
| --- | --- | --- | --- |
| `id` | path | 是 | workspace ID |

响应 `200`（仓库）：

```json
{
  "is_repo": true,
  "git_installed": true,
  "branch": "main",
  "detached": false,
  "head": "3f9c1ab",
  "ahead": 1,
  "behind": 0,
  "entries": [
    { "path": "src/views/agent.js", "orig_path": "",            "index": "M", "worktree": " ", "untracked": false, "ignored": false },
    { "path": "src/views/new.js",   "orig_path": "",            "index": "?", "worktree": "?", "untracked": true,  "ignored": false },
    { "path": "src/views/old.js",   "orig_path": "src/views/legacy.js", "index": "R", "worktree": " ", "untracked": false, "ignored": false }
  ],
  "truncated": false
}
```

响应 `200`（非仓库 / 未安装 git，**不是错误**）：

```json
{ "exists": true, "is_repo": false, "git_installed": true, "branch": "", "detached": false, "head": "", "ahead": 0, "behind": 0, "entries": [], "truncated": false }
```

语义：

- `entries[].path` 是**workspace 相对路径**（见 §5.4 的 `--show-prefix` 处理）；`orig_path` 仅重命名/复制有值。
- `exists:false` 表示 workspace 目录在服务端已不存在（被删/移动/挂载丢失）；此时 `is_repo:false`、`entries:[]`，UI 禁用文件树与命令面板并提示「项目目录不存在」。
- 字母取值就是 porcelain v1 的两个位置（`index`=X，`worktree`=Y）：`" "`、`M`、`A`、`D`、`R`、`C`、`U`、`?`、`!`。
- `untracked` 等价于 `index=="?" && worktree=="?"`；`ignored` 本期恒 `false`（不加 `--ignored`）。
- 最多 **5000** 条，超出 `truncated:true`（按路径排序后截断，保证稳定）。
- `ahead/behind`：仅当上游存在时计算；无上游或计算失败时为 `0`（不报错）。
- 新增 `GET /v1/workspaces/{id}/git/status` 不替代 `git-info`；后者保持原样（撤销弹窗在用）。

### 4.5 `GET /v1/workspaces/{id}/git/diff`

返回单文件 unified diff。

| 参数 | 位置 | 必填 | 说明 |
| --- | --- | --- | --- |
| `id` | path | 是 | workspace ID |
| `path` | query | 是 | 相对文件路径 |
| `staged` | query | 否 | `1` = `git diff --cached`（索引 vs HEAD）；默认 `0` = 工作区 vs 索引 |

响应 `200`：

```json
{
  "path": "src/views/agent.js",
  "staged": false,
  "untracked": false,
  "binary": false,
  "truncated": false,
  "diff": "diff --git a/src/views/agent.js b/src/views/agent.js\n..."
}
```

语义：

- `untracked:true` 时 `diff:""`，前端改用内容接口渲染「全部新增」。
- 二进制（diff 文本含 `Binary files ` 或 `GIT binary patch`）→ `binary:true, diff:""`。
- 文件无变更（diff 为空且非未跟踪）→ `200` + `diff:""`（前端显示「无差异」）。
- diff 文本上限 **2 MiB**，超出截断并置 `truncated:true`（截断点补一行提示）。大 payload 经 `agent_http_request`（JSON → serde_json → Tauri IPC）传递，2 MiB 已是保守上限；若实测 IPC 丢包/超时，优先降低上限或新增返回纯文本的 Rust 命令（P2）。
- 文件不存在但已删除（` D` / `D `）：正常返回删除 diff；内容接口则 `404`。
- `.git/` 路径 → `403`；路径逃逸 → `403`；workspace 不存在 → `404`；git 执行失败 → `500`（消息含 git stderr 首行，做换行清理）。

### 4.6 `GET /v1/workspaces/{id}/git/commands`

返回**命令目录**（纯静态元数据，不执行 git、不探测仓库），桌面端据此渲染表单、风险标识与确认级别。

```json
{
  "commands": [
    {
      "id": "status",
      "group": "read",
      "risk": "read",
      "confirm": "none",
      "network": false,
      "mutates": false,
      "timeout_sec": 15,
      "preview": "git status --short --branch",
      "params": []
    },
    {
      "id": "log",
      "group": "read",
      "risk": "read",
      "confirm": "none",
      "network": false,
      "mutates": false,
      "timeout_sec": 20,
      "preview": "git log --oneline --graph --decorate -n {limit}",
      "params": [
        { "name": "limit", "type": "int", "required": false, "default": "20", "min": 1, "max": 200 }
      ]
    },
    {
      "id": "commit",
      "group": "change",
      "risk": "write",
      "confirm": "normal",
      "network": false,
      "mutates": true,
      "timeout_sec": 60,
      "preview": "git commit -m {message}",
      "params": [
        { "name": "message", "type": "text", "required": true, "max_len": 2000 }
      ]
    }
  ]
}
```

字段约定：

| 字段 | 说明 |
| --- | --- |
| `id` | 稳定契约标识（见附录 B.4），桌面端按 id 取 i18n 标签；服务端不返回人类可读文案 |
| `group` | `read` / `sync` / `change` / `danger`，决定面板分组 |
| `risk` | `read` / `write` / `danger`，决定颜色与默认展开 |
| `confirm` | `none` / `normal` / `strong`；`strong` 要求前端做输入目标名或红色勾选确认 |
| `network` | `true` 表示可能访问远端（fetch/pull/push），UI 额外提示「需要网络与凭据」 |
| `mutates` | `true` 表示可能改动工作区/索引/引用，成功后自动刷新状态与文件树 |
| `timeout_sec` | 服务端硬超时（另受前端 180s 代理上限约束，见 §5.9） |
| `preview` | 仅用于展示的命令模板；`{name}` 占位符由前端按参数值替换（展示用，不参与执行） |
| `params[]` | `type` ∈ `text` / `int` / `bool` / `path` / `branch` / `rev`；`required`、`default`、`min`/`max`、`max_len`、`options`（枚举） |

> 目录不依赖仓库状态：非 Git 项目也能拿到目录，由 UI 依据 `git/status.is_repo` 决定是否禁用。这样老客户端/新客户端都不会因为一次额外 `git rev-parse` 增加首屏延迟。

### 4.7 `POST /v1/workspaces/{id}/git/exec`

执行一条目录内命令。

请求体：

```json
{
  "id": "commit",
  "params": { "message": "fix: prevent session loading from crashing on missing metadata" },
  "ack": "normal"
}
```

| 字段 | 必填 | 说明 |
| --- | --- | --- |
| `id` | 是 | 命令目录中的 id；未知 id → `400` |
| `params` | 否 | 结构化参数，**值统一为字符串**（`int` 传 `"20"`、`bool` 传 `"true"`；服务端按 schema 转类型）；**不允许 schema 之外的键**（多余键 → `400`），缺必填/越界 → `400` |
| `ack` | 视命令 | `confirm != "none"` 时必填，且必须等于命令的 `confirm` 值（`normal` / `strong`）；不匹配 → `400`。这是防误触的 UX 闸门，不是授权机制 |

响应 `200`（命令真正执行完毕，**包括 git 非 0 退出**）：

```json
{
  "id": "commit",
  "display": "git commit -m \"fix: prevent session loading from crashing on missing metadata\"",
  "exit_code": 0,
  "stdout": "[main 3f9c1ab] fix: prevent session loading from crashing on missing metadata\n 1 file changed, 2 insertions(+)\n",
  "stderr": "",
  "duration_ms": 842,
  "timed_out": false,
  "truncated": false
}
```

语义：

- `display` 是服务端按最终 argv 拼出的**展示串**（参数做引号转义），只用于 UI 回显与日志，不参与执行。`quoteArgs` 采用 POSIX 风格引号，Windows 上不保证可直接粘贴到 cmd/PowerShell。
- `stdout` / `stderr` 分别返回；服务端按 UTF-8 容错解码（非法字节替换为 `�`）。
- 超时：`timed_out:true`、`exit_code:-1`、`stderr` 写「命令超时（Ns）」；进程被 `CommandContext` 杀掉。超时不是 HTTP 错误，便于 UI 用同一套结果区展示。
- 输出截断：`stdout` 上限 512 KiB、`stderr` 上限 256 KiB；任一被截断时 `truncated:true` 并在末尾追加一行提示。
- 执行失败（git 未安装、无法启动进程）→ `500`；工作区不存在 → `404`；`path` 参数逃逸 workspace / 命中 `.git` → `403`；同一 workspace 已有写类命令在跑 → `409`。
- 服务端 slog 只记录 `id`、`exit_code`、`duration_ms`、`timed_out`，**不记录 stdout/stderr**（可能含敏感信息）。
- 注意：桌面端开启调试模式时，`agent_http_request` 会记录非 GET 请求体（按键名脱敏，`message` 不会被识别为敏感键）；commit message 可能进入 `tigerAgent_debug.log`。介意时避免在 message 中写敏感信息，或关闭调试模式。

### 4.8 错误码汇总

| 状态码 | 场景 |
| --- | --- |
| `200` | 成功（含 `is_repo:false`、`untracked:true`、`binary:true`、git 非 0 退出、执行超时等业务态） |
| `400` | 路径缺失/格式非法、目标是目录（content）、目录不可读、`max_bytes` 非法；未知命令 id、参数缺失/越界/多余、`ack` 不匹配 |
| `403` | 路径逃逸 workspace、命中 `.git/`、跨盘符/UNC |
| `404` | workspace 不存在、文件不存在 |
| `409` | 同一 workspace 已有写类 Git 命令在执行（命令面板并发） |
| `500` | git 执行失败（无法启动/未安装）、读取文件失败等内部错误 |

### 4.9 capability 与兼容

- 服务端：`internal/backend/backend.go` 的 `VersionInfo()` 追加 `"workspace_files"`、`"workspace_git"`、`"workspace_git_exec"`。
- 桌面端：进入项目页先 `GET /v1/version`（该端点匿名，但经代理带 token 也无害），`capabilities` 不含对应项时**按能力降级**：
  - 缺 `workspace_files` → 整页空态：「服务端版本过低，请升级服务端后使用项目管理」。
  - 缺 `workspace_git` → 文件树/预览可用，隐藏 Git 颜色、差异 TAB 与状态栏 Git 信息，并提示升级。
  - 缺 `workspace_git_exec` → 其余功能照常，只隐藏「Git 命令」TAB 并提示升级（不阻塞其它功能）。
- 这样避免用 404 文本猜「路由不存在」还是「workspace 不存在」。

---

## 5. 服务端实现要点

### 5.1 新增文件与路由

| 文件 | 内容 |
| --- | --- |
| `internal/server/workspace_files.go`（新增） | `handleGetWorkspaceFiles`、`handleGetWorkspaceFileContent`；路径解析/包含性校验、二进制判定、截断读取 |
| `internal/server/workspace_git.go`（新增） | `handleGetWorkspaceGitStatus`、`handleGetWorkspaceGitDiff`、`handleGetWorkspaceGitCommands`、`handlePostWorkspaceGitExec`；`runGit`、porcelain 解析、repo 前缀映射 |
| `internal/backend/git_commands.go`（新增） | 命令目录（id / argv 模板 / 风险 / 确认级别 / 超时 / 参数 schema）、参数校验、执行器、workspace 级写互斥 |
| `internal/proto/git_commands.go`（新增） | `GitCommand`、`GitCommandParam`、`GitCommandList`、`GitExecRequest`、`GitExecResult`，带 swagger 注释 |
| `internal/server/server.go` | `installHandler()` 注册 6 条路由（放在 `git-info` 附近，保持分组） |
| `internal/proto/workspace_files.go`（新增） | `DirListing`、`DirEntry`、`FileContent`、`GitStatus`、`GitStatusEntry`、`GitDiff`，带 swagger 注释 |
| `internal/backend/backend.go` | `VersionInfo()` 增加三个 capability |

路由注册（示意）：

```go
mux.HandleFunc("GET /v1/workspaces/{id}/files", c.handleGetWorkspaceFiles)
mux.HandleFunc("GET /v1/workspaces/{id}/files/content", c.handleGetWorkspaceFileContent)
mux.HandleFunc("GET /v1/workspaces/{id}/git/status", c.handleGetWorkspaceGitStatus)
mux.HandleFunc("GET /v1/workspaces/{id}/git/diff", c.handleGetWorkspaceGitDiff)
mux.HandleFunc("GET /v1/workspaces/{id}/git/commands", c.handleGetWorkspaceGitCommands)
mux.HandleFunc("POST /v1/workspaces/{id}/git/exec", c.handlePostWorkspaceGitExec)
```

### 5.2 路径安全（所有新接口共用）

```go
// 目标：relPath -> workspace 内的绝对路径，或 403
func resolveWorkspacePath(workspaceRoot, relPath string) (string, error) {
    if relPath == "" { return workspaceRoot, nil }                 // 根
    relPath = filepath.FromSlash(relPath)
    if filepath.IsAbs(relPath) || strings.ContainsRune(relPath, 0) { return "", errForbidden }
    cleaned := filepath.Clean(relPath)
    if cleaned == ".." || strings.HasPrefix(cleaned, ".."+sep) { return "", errForbidden }
    if isGitInternal(cleaned) { return "", errForbidden }          // 任一路径段 == ".git"
    joined := filepath.Join(workspaceRoot, cleaned)                // Join 会再次清理
    // 关键：对已存在的目标与已存在的父目录都做 EvalSymlinks，再判包含性
    if real, err := filepath.EvalSymlinks(joined); err == nil {
        if !pathWithin(real, workspaceRootReal) { return "", errForbidden }
        return real, nil
    }
    // 目标不存在（如删除文件/内容接口）：退化为校验最近存在的父目录
    parentReal, err := filepath.EvalSymlinks(filepath.Dir(joined))
    if err != nil || !pathWithin(parentReal, workspaceRootReal) { return "", errForbidden }
    return joined, nil
}
```

要点：

- `workspaceRootReal = filepath.EvalSymlinks(filepath.Abs(ws.Path))`，每次请求计算一次（workspace 数量少，成本可接受；也可缓存在 workspace 上）。
- 先拒绝 `filepath.VolumeName(relPath) != ""`（Windows 盘符/UNC）再 `Clean`，避免 `C:foo` 这类驱动器相对路径绕过。
- 复用 `internal/server/fs.go` 的 `pathWithinRoot` 语义，但**不能**直接复用 `resolveAllowedPath`：后者允许 `home` 与所有工作目录，范围过大。
- Windows 盘符大小写：包含性判断前统一 `filepath.Abs` + `EvalSymlinks`（两者都会产出系统大小写形式）。
- `.git` 判定：**任一路径段**为 `.git` 即拒绝（不仅是首段），避免把嵌套仓库/submodule 的元数据当普通文件读取。
- 拒绝理由统一 `403`，文案「路径不在当前项目内」；不返回真实路径，避免信息泄露。

### 5.3 Git 命令清单与超时

| 用途 | 命令（`cmd.Dir = ws.Path`） |
| --- | --- |
| 是否仓库 | `git rev-parse --is-inside-work-tree` |
| 仓库根相对前缀 | `git rev-parse --show-prefix`（workspace 在仓库子目录时返回 `sub/`，根下返回空） |
| 状态 | `git -c core.quotepath=false status --porcelain=v1 -z --untracked-files=all` |
| 分支 | `git symbolic-ref --short -q HEAD`；失败时 `git rev-parse --short HEAD` |
| 上游差异 | `git rev-list --left-right --count HEAD...@{upstream}`（失败忽略，ahead/behind 归 0） |
| 工作区差异 | `git -c core.quotepath=false diff --no-color --no-ext-diff --no-textconv --unified=3 --relative -- <path>` |
| 暂存差异 | 同上 + `--cached` |
| 是否被跟踪 | `git ls-files --error-unmatch -- <path>`（diff 为空时判定未跟踪） |

执行环境与限制：

- `status` 复用现有 `backend.GitInfo(ctx, id)` 得到 `exists` / `git_installed` / `is_repo`（同一探针、同一 10s 超时）；`exists:false` 时跳过后续 git 调用直接返回空状态；`is_repo:false` 同样直接返回，不再 spawn。
- `exec.CommandContext(ctx, "git", args...)`，**不经过 shell**；路径参数前加 `--`。
- `cmd.Env = append(os.Environ(), "GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0")`：前者避免 `git status` 抢索引锁（同目录 Agent 并行写文件时尤其重要），后者避免凭据交互挂死。
- 单次超时 **10s**（沿用 `internal/backend/git.go` 的 `gitProbeTimeout`），`context.WithTimeout`。
- stdout 限读（status 8 MiB / diff 2 MiB），stderr 限读 8 KiB，避免仓库异常时打满内存。
- 退出码非 0：`rev-parse --is-inside-work-tree` 用「非 0 且 stderr 含 not a git repository」→ `is_repo:false`；其它命令失败按 §4.8 处理，但**状态接口尽量降级**：分支/上游探测失败不影响 entries 返回。

### 5.4 子目录 workspace 的路径映射（容易踩坑）

已实测（Git 2.x，Windows）：

- 在仓库子目录执行 `git status --porcelain=v1`，输出路径**相对仓库根**（`sub/deep/a.txt`），`status.relativePaths` 对 porcelain 无效。
- `git diff --relative -- <path>` 中 `<path>` 按**当前目录**解释；从 `sub` 传 `sub/deep/a.txt` 会得到空 diff。

因此：

1. `status`：先 `git rev-parse --show-prefix` 得到 `prefix`（如 `sub/`）。若 `prefix != ""`，只保留 `strings.HasPrefix(p, prefix)` 的条目，并 `p = strings.TrimPrefix(p, prefix)`；其余（仓库其它子树）丢弃。`orig_path` 同样裁剪；若旧路径不在 workspace 前缀内（重命名跨子树），清空 `orig_path`，避免把 workspace 外路径返回给客户端。
2. `diff`：`path` 直接用 workspace 相对路径（`cmd.Dir=ws` 时就是当前目录相对路径），并加 `--relative` 把输出路径也压到 workspace 相对形式。
3. `ls-files` 同样以 `cmd.Dir=ws` + 相对路径调用。
4. workspace 本身就是仓库根时 `prefix` 为空，逻辑自然退化为普通情况。

### 5.5 porcelain v1 -z 解析

格式（`-z` 下字段以 NUL 分隔、路径不做引号转义，天然支持中文/空格）：

```
XY<space>path\0                普通条目
XY<space>newpath\0oldpath\0    重命名/复制（X 或 Y 为 R/C）
```

解析规则：

- 逐条读取：前 2 字节为 `X`、`Y`，第 3 字节固定空格，其后到 `\0` 为 `newpath`。
- 若 `X` 或 `Y` 属于 `R`/`C`，则**再读一个 NUL 结尾字段**作为 `orig_path`。
- `??` → `untracked:true`；`!!` 不会出现（未加 `--ignored`）。
- 条目按 `path` 升序排序后再截断到 5000。
- 路径统一 `filepath.ToSlash` 后返回，保证前端映射一致。
- 与目录列表合并时，前端按精确字符串匹配；Windows 上再提供一次大小写不敏感兜底（见 §8.3）。

### 5.6 文件内容读取

```go
f, _ := os.Open(resolved)
buf := make([]byte, maxBytes+1)
n, err := io.ReadFull(f, buf)          // 允许 ErrUnexpectedEOF
data := buf[:n]
if !utf8.Valid(data) {                 // 与 Agent view 工具同口径
    return FileContent{Path: rel, Size: size, Binary: true}
}
truncated := n > maxBytes
if truncated {
    data = data[:maxBytes]
    // 回退到合法 UTF-8 边界（data 可能截断在多字节字符中间）
    data = data[:utf8SafeCut(data)]
}
```

- BOM：`bytes.HasPrefix(data, []byte{0xEF,0xBB,0xBF})` → `encoding:"utf-8-bom"`，内容**不剥离**（前端负责），保证 `line_count` 与实际字节一致。
- `line_count`：`bytes.Count(data, []byte("\n"))`，末行无换行时 +1。
- 截断提示由前端显示（「文件过大，仅显示前 1 MiB」）。
- 文件在读取期间被改动：允许返回不一致快照（`mtime/size` 是 stat 时的值），前端不做校验。

### 5.7 Git diff 细节

- `--relative`：输出仅包含 workspace 子树，路径相对 workspace；文件头 `a/… b/…` 也相对 workspace，前端直接展示。`-c core.quotepath=false` 保证非 ASCII 路径不被八进制转义（重命名信息行可读）。
- `--no-ext-diff` / `--no-textconv`：不调用用户配置的外部 diff 与 textconv 过滤器，避免执行仓库配置里的任意程序或产生非标准输出。
- 未跟踪：`git diff` 对未跟踪文件没有输出；`ls-files --error-unmatch` 退出码非 0 → `untracked:true`，让前端用内容接口渲染「全新增」。
- 二进制：`git diff` 对二进制输出 `Binary files a/x and b/x differ`（或 `GIT binary patch`，取决于是否带 `--binary`；我们不带 `--binary`）→ 置 `binary:true` 并清空 `diff`。
- 重命名：porcelain 的 `R` 在 diff 里表现为 delete+add（无 `-M` 时）；本期按原样展示，前端在文件行显示 `R` 徽标与旧路径。
- 大文件/生成文件：靠 2 MiB 截断兜底；不做 `-w`、不做 `--word-diff`。
- 空仓库（无 HEAD）：`git diff --cached` 对整文件仍可用；`rev-parse HEAD` 失败不影响 status（分支显示空）。

### 5.8 并发与资源

- 查询类 handler 无共享缓存（P0），请求之间互不影响；workspace 的 `Path` 只读。
- 前端单飞 + 限频（§8.4）控制 spawn 频率；Git 写类命令的互斥见 §5.9。
- 可选 P2：`git status` 结果按 `(workspaceID, mtime_of_index, 1.5s)` 缓存，减少多客户端重复 spawn。本期不做，避免缓存失效逻辑引入错误。

### 5.9 Git 命令目录与执行器

**单一真源在服务端**：命令 id、argv 模板、风险/确认级别、超时、参数 schema 全部由 Go 表定义；桌面端只提交 `id + params`，不提交命令行。桌面的标签/描述走 i18n（按 id 映射），服务端不返回人类可读文案。

```go
type gitCommandParam struct {
    Name     string   // 参数名（提交键）
    Type     string   // text | int | bool | path | branch | rev
    Required bool
    Default  string
    Min, Max int      // int 专用
    MaxLen   int      // text 专用
    Options  []string // 预留枚举（P0 未用）
}

type gitCommandSpec struct {
    ID       string
    Group    string           // read | sync | change | danger
    Risk     string           // read | write | danger
    Confirm  string           // none | normal | strong
    Network  bool
    Mutates  bool
    Timeout  time.Duration
    Preview  string           // 展示模板，如 "git commit -m {message}"
    Params   []gitCommandParam
    // Build 返回不含 "git" 的 argv；只允许「取参数值 + 拼接固定常量」，
    // 禁止把整条命令拼成字符串再切词（否则等于开放自由参数）。
    Build func(p map[string]string) ([]string, error)
}
```

执行流程（`Backend` 层，`internal/backend/git_commands.go`）：

1. 按 `id` 查表；未知 id → `400`。
2. `validateGitParams(spec, req.Params)`：trim、类型转换、范围/长度校验、**拒绝 schema 之外的键**；缺必填 → `400`。`ack` 必须等于 `spec.Confirm`（`none` 时忽略）→ 否则 `400`。
3. `mutates == true`：对 workspace 级 `*sync.Mutex` 做 `TryLock`；拿不到 → `409`，`defer Unlock`。读命令不锁。锁表存于 `Backend`（`map[workspaceID]*sync.Mutex` + 自身 `sync.Mutex` 保护），workspace teardown 时清理。
4. `ctx, cancel := context.WithTimeout(r.Context(), spec.Timeout)`；`exec.CommandContext(ctx, "git", append([]string{"-c", "color.ui=false", "-c", "core.quotepath=false"}, args...)...)`，`cmd.Dir = ws.Path`。统一关色并禁用路径转义，避免用户配置 `color.ui=always` 把 ANSI 写进输出，或非 ASCII 路径显示成八进制。
5. 环境：`append(os.Environ(), ws.Env...)` + `GIT_TERMINAL_PROMPT=0`、`GIT_PAGER=cat`、`PAGER=cat`、`GIT_LITERAL_PATHSPECS=1`（工作区 env 与 Agent shell 一致，后面的键覆盖前面的）；只读命令额外 `GIT_OPTIONAL_LOCKS=0`（避免读命令触碰索引锁）。**代理**：若 `httpproxy.Snapshot()` 表明服务端 Agent 代理已启用且有效，则给子进程注入 `HTTP_PROXY`/`HTTPS_PROXY`/`ALL_PROXY`（大小写各一份）并补齐 `NO_PROXY` 的 `localhost,127.0.0.1,::1`；否则沿用现有环境（git 自身的 `http.proxy` 配置优先生效）。SSH 不走 HTTP 代理，需要时在服务端 `~/.ssh/config` 配 `ProxyCommand`。不改 `GIT_SSH_COMMAND`，ssh 需要交互时由超时兜底。
6. stdout / stderr 分别写入 `limitedBuffer`（512 KiB / 256 KiB），记录 `truncated`；`cmd.WaitDelay = 5 * time.Second`：Context 取消后先杀主进程，再给管道 5s 收尾窗口。**不保证**杀掉 hook 派生的孙进程（跨平台进程组终止列为 P2，见 §13 S7）。
7. 退出码：正常结束用 `ExitCode()`；`context.DeadlineExceeded` → `exit_code:-1, timed_out:true`；进程启动失败（`*exec.Error`，如 git 未安装）→ `500`。**git 非 0 退出不是 HTTP 错误**（见 §4.7）。
8. `display` 由 `quoteArgs(args)` 生成（仅展示，不参与执行）。
9. 日志只记 `id / exit_code / duration_ms / timed_out`，不记输出。

**桌面端限制**：执行请求走 `agent_http_request`（整体 180s 超时）。目录内所有 `timeout_sec ≤ 150`，保证服务端先超时并返回结构化结果，而不是前端先断开；离开页面不取消已发出的请求（P0），结果丢弃，重新进入以 status 为准（P1 再支持取消，见 §12 Q11）。

**hooks 与凭据**：`commit` / `merge` / `pull` 会执行仓库自身的 hooks（`pre-commit`、`commit-msg`、`pre-merge-commit` 等）。hook 是仓库作者的代码，可能很慢或等待输入；P0 依赖超时兜底，不提供 `--no-verify`（列为 P2，需单独确认）。用户配置 `commit.gpgsign=true` 时可能等待 GPG 口令，同样由超时兜底；P0 不注入 `--no-gpg-sign`。`fetch/pull/push` 在需要凭据时会因 `GIT_TERMINAL_PROMPT=0` 快速失败，UI 展示 stderr 并提示「需要凭据/SSH Key」。

**与 Agent 并发**：互斥锁只覆盖命令面板之间的调用；Agent 的 bash 工具不受它约束。P0 的导航拦截保证「Agent 运行中无法进入项目页」，因此主要竞争窗口被消除；其它客户端/手工操作导致的 `index.lock` 冲突按 git 原始报错展示。

### 5.10 参数校验与危险命令清单

| 参数类型 | 规则 |
| --- | --- |
| `text` | `strings.TrimSpace` 后长度 1..`max_len`（默认 2000 bytes）；拒绝 NUL；允许换行（commit message） |
| `int` | `strconv.Atoi`；`min`/`max` 闭区间 |
| `bool` | `true`/`false`/`1`/`0` |
| `branch` | 先拒绝首字符 `-`、空白/控制字符与 `..`；随后用 `git check-ref-format --branch <value>` 做权威校验（失败 → `400`，不需要仓库也存在）。下面的字符规则作为预过滤：长度 1..200；拒绝 `//`、结尾 `/`、`.lock`、`\`、`~`、`^`、`:`、`?`、`*`、`[`、`@{`；允许 Unicode 字母数字与 `.`、`_`、`/`、`-` |
| `rev` | 长度 1..200；拒绝首字符 `-`、空白/控制字符、NUL、`:`；允许 `A-Za-z0-9._/@{}^~-`。需要对象存在的命令（如 `reset`）可先用 `git rev-parse --verify --quiet <rev>^{commit}` 预检，不存在 → `400`；否则由 git 自身报错 |
| `path` | 长度 ≤ 4096；先按 §5.2 解析并校验包含性；拒绝 `.git`、控制字符/NUL、首字符 `-`；**传给 git 的是 `Clean` 后的 workspace 相对 `/` 路径**；执行时 `GIT_LITERAL_PATHSPECS=1` 禁用 `:(magic)` 与通配 |

所有参数都作为**独立 argv 元素**传递，路径参数前用 `--` 分隔；任何参数都不会被 shell 解释。

**Git 版本要求**：`switch` / `restore`（含 `restore --staged`）需要 git ≥ 2.23（2019）。更低版本会在 stderr 返回 unknown option；命令面板照常展示错误，不做静默降级。`stash_push` 不含未跟踪文件（未加 `-u`），需要收纳未跟踪文件时走 Agent 或 P1 扩展。

危险命令（`confirm:"strong"`，前端必须输入目标名或勾选红色确认，服务端校验 `ack:"strong"`）：

- `restore_file`：丢弃未提交修改（不可恢复）。
- `reset_hard`：移动 HEAD 并丢弃工作区改动。
- `clean_force`：删除未跟踪文件/目录（`-fd`，**不带 `-x`**，被 `.gitignore` 忽略的文件保留）。
- `branch_delete`：删除分支（只提供 `-d`，未合并时 git 自行拒绝）。

P0 明确**不提供**：`push --force*`、`rebase`、`cherry-pick`、`submodule`、`git config`、`filter-branch`、`commit --no-verify`。需要时按 §12 Q10/Q13 单独评审。

**安全边界说明**：现有 `POST /v1/workspaces/{id}/agent/sessions/{sid}/shell` 已允许已认证客户端执行任意命令，因此本接口**不扩大**服务器的信任边界；它的价值是约束「一键面板能做什么」（白名单、固定 flag、无 shell、强确认），避免误操作和把面板变成通用命令代理。真正的防线仍是 token/TLS 与操作者的系统权限。仓库自身的 hooks、`core.fsmonitor` 等配置仍可能执行仓库作者提供的程序（与命令行 git 行为一致）；我们额外关闭了外部 diff 与 textconv（`--no-ext-diff` / `--no-textconv`），减少不必要的程序执行面。

---

## 6. 桌面端设计

### 6.1 壳层改动（`desktop/src/index.html`）

1. **TAB DOM**：在 `#agent-btn` 与 `#skills-btn` 之间加入（顺序：Agent / 项目管理 / 技能管理 / 设置）：

```html
<div id="projects-btn" onclick="navigateTo('/projects')">
  <span class="btn-icon">📁</span>
  <span class="btn-text" data-i18n="项目管理">项目管理</span>
</div>
```

2. **TAB 样式**：把 `#settings-btn, #agent-btn, #skills-btn` 的 4 组规则（基础、hover、active、active 图标）扩展为包含 `#projects-btn`。
3. **路由**：

```js
const routes = {
  "/agent":    { load: () => import("./views/agent.js"),    nav: "agent-btn" },
  "/projects": { load: () => import("./views/projects.js"), nav: "projects-btn" },
  "/skills":   { load: () => import("./views/skills.js"),   nav: "skills-btn" },
  "/settings": { load: () => import("./views/settings.js"), nav: "settings-btn" },
};
```

4. **`setActiveNav()`** 的硬编码数组加入 `"projects-btn"`。
5. **忙碌拦截**：P0 保持现状（`navigateTo` 与 `renderRoute` 都会拦截 `agentBusy`），因此 Agent 运行时点击项目管理会提示「大模型正在工作，请勿切换页面」。是否放行只读视图见 §12 Q3。

> 注意：`index.html` 的 TAB DOM、TAB 样式、`routes`、`setActiveNav` 是**四处独立硬编码**，漏一处会出现「能进入但不高亮」或「高亮但点击无效」。实现后按 §10.3 手工清单逐项验证。

### 6.2 视图文件结构

```
desktop/src/views/
├── projects.js              # 入口：template/mount/unmount，装配各子模块
└── projects/
    ├── api.js               # HTTP 封装、capability 探测、路径编码、错误归类
    ├── store.js             # 单一状态源 + 请求序号/单飞 + 选择器
    ├── template.js          # 视图 HTML 与内联 <style>（projects- 前缀）
    ├── projects_list.js     # 左栏上部：项目列表
    ├── tree.js              # 左栏下部：懒加载文件树
    ├── viewer.js            # 右侧：文本预览
    ├── diff.js              # 右侧：unified diff 解析与渲染
    ├── git_commands.js      # 右侧：Git 命令面板（目录/表单/执行/输出/历史 + COMMAND_META）
    ├── git.js               # 状态映射、徽标/颜色、目录聚合
    └── ui.js                # 事件绑定、拖拽分隔条、工具栏、刷新调度
```

> 拆分粒度参考 `views/agent/` 的子模块风格；单文件不超过 ~600 行，便于无打包器环境直接阅读与缓存。

### 6.3 入口模块骨架

```js
// projects.js
import { t as _t } from "../i18n.js";
import { template } from "./projects/template.js";
import * as store from "./projects/store.js";
import * as api from "./projects/api.js";
import * as ui from "./projects/ui.js";

export default {
  template,
  async mount(root, params) {
    root.innerHTML = template;
    store.init(root);
    await api.probeCapabilities();      // /v1/version capabilities
    await store.loadProjects();         // get_workdirs + GET /v1/workspaces
    ui.bind(root);                      // TAB、拖拽、刷新、键盘
    await store.selectInitialProject(); // localStorage 记忆 → 首个项目
  },
  unmount() {
    ui.unbind();                        // 解绑 DOM、定时器、SSE 监听
    store.reset();
  },
};
```

### 6.4 与现有能力的对接

| 需求 | 调用 |
| --- | --- |
| 项目列表 | `invoke("get_workdirs")` + `api("GET", "/v1/workspaces")` |
| 选中项目 → 可浏览 | **每次选中都调用** `invoke("create_workspace", { path, clientId })`（幂等：服务端按 path 去重，Rust 已有活 SSE 任务则复用）；返回的 `workspace_id` 作为后续所有请求的 id。这样即使项目来自 `GET /v1/workspaces`（不是本客户端创建的），也能保证本机有常驻 SSE，避免 workspace 因「无流」被服务端回收 |
| 目录列表 | `api("GET", "/v1/workspaces/{wsId}/files?path=" + encodeURIComponent(rel))` |
| 文件内容 | `api("GET", "/v1/workspaces/{wsId}/files/content?path=…&max_bytes=…")` |
| Git 状态 | `api("GET", "/v1/workspaces/{wsId}/git/status")` |
| Git 差异 | `api("GET", "/v1/workspaces/{wsId}/git/diff?path=…&staged=0")` / `staged=1` |
| Git 命令目录 | `api("GET", "/v1/workspaces/{wsId}/git/commands")`（首次打开「Git 命令」TAB 时懒加载，视图生命周期内缓存） |
| 执行 Git 命令 | `api("POST", "/v1/workspaces/{wsId}/git/exec", { id, params, ack })` |
| 能力探测 | `api("GET", "/v1/version")`（旧服务端无 capabilities → 空态） |
| 刷新提示 | `window.__agent_listen("agent-sse-event", …)`，过滤 `workspace_id`，`type` ∈ `{file, run_complete}` |
| 错误文案 | 复用 `views/agent/error.js` 的 `friendlyError`；HTTP 状态用 `/^HTTP (\d{3})\b/` 提取 |

> `window.__agent_listen` 返回 Promise：必须 `await` 后保存 unlisten，并在 `unmount` 调用；否则视图重挂会重复绑定、泄漏监听。

**为什么不新增 Rust 命令**：`agent_http_request` 已经能把任意方法/路径（含 query）代理到服务端，并带 token；文件/Git 都是纯 HTTP GET。新增命令只会重复连接与错误处理逻辑。唯一 Rust 侧改动是**零**，因此 `src-tauri/` 不动。

**为什么用 `create_workspace` 而不是 `switch_workspace`**：后者会改 Rust 的 `active_workspace_id`（影响 Agent 页路由与 SSE 过滤），项目页不应有这种副作用；`create_workspace` 只建会话 + 起 SSE，不动激活项。且服务端在「最后一个 SSE 断开」时会 teardown workspace，项目页需要一个常驻 SSE 才能保证接口不 404——这与 Agent 页切换工作目录的行为一致。

**为什么 Git 命令不走会话 shell**：`POST .../agent/sessions/{sid}/shell` 需要会话 id、跑任意命令字符串、把输出写进对话历史，且没有 git 白名单与命令级超时。命令面板若复用它，等于把「一键按钮」变成任意远程 shell（见 §2.3）。

### 6.5 项目列表合并规则

```text
workdirs = invoke("get_workdirs")          // [{path, is_default}]
workspaces = GET /v1/workspaces            // [{id, path, ...}]

projects = []
seen = map<normalizedPath, index>
for d in workdirs:
    add({ path: d.path, name: basename(d.path), source: "workdir", isDefault: d.is_default, wsId: wsIdByPath[d.path] ?? null })
for w in workspaces:
    if normalizedPath(w.path) in seen: continue     // 工作目录优先
    add({ path: w.path, name: basename(w.path), source: "workspace", wsId: w.id })
```

- `normalizedPath`：去首尾空白、去掉末尾分隔符；Windows 上再 `toLowerCase()` 比较（展示仍用原路径）。路径字符串可能因符号链接/大小写规范不同而无法完全去重；**最终以 `create_workspace` 返回的 `workspace_id` 作为去重键**，选中后发现 id 已存在则合并行。
- 排序：默认工作目录置顶，其余按加入顺序；分组标题「工作目录」「服务端工作区」。
- 项目行显示：名称 + 次级灰色完整路径 + 状态点（可浏览 / 需加载）。
- 无论项目是否已有 `wsId`，选中时都调用一次 `create_workspace` 做「确保会话」：它不会改 Agent 的激活 workspace，但能保证本机有该 workspace 的 SSE（否则服务端在最后一个流断开后会 teardown）；已有本地会话时 Rust 直接复用。
- 若某个工作目录在服务端不存在（`get_workdirs` 已同步服务端设置，正常不会出现），标灰并提示「服务端不存在该目录」。

---

## 7. UI / 交互规范

### 7.1 布局线框

```
┌────────────────────────────── 项目管理 ──────────────────────────────────────────────┐
│ ┌─ 项目 ───────────────┐ ┌─ 文件 ──────────────────┐ ┌─ 右侧内容 ───────────────────┐ │
│ │ ★ tigerAgent   (默认) │ │ ▾ src                   │ │ src/views/agent.js      [M] │ │
│ │   website             │ │   ▾ views               │ │ [预览] [差异] [Git 命令]     │ │
│ │   (服务端) default    │ │     ▸ agent             │ │ ─────────────────────────── │ │
│ │                       │ │     │ agent.js      M   │ │  1  import ...              │ │
│ │                       │ │     │ settings.js       │ │  2  ...                     │ │
│ │                       │ │     ▸ projects          │ │                             │ │
│ │                       │ │     skills.js           │ │                             │ │
│ │                       │ │   package.json          │ │                             │ │
│ └───────────────────────┘ └─────────────────────────┘ └─────────────────────────────┘ │
│ main ↑1 ↓0   3 修改 · 1 新增 · 1 删除          最近刷新 15:42:10         [非 Git 提示] │
└──────────────────────────────────────────────────────────────────────────────────────┘
```

- 左栏可拖拽（`min 220px / max 480px`，默认 300，记忆到 `localStorage["projects.sidebarWidth"]`）。
- 左栏内部：项目区高度最多 35%，超出滚动；文件区占剩余。
- 右栏头部固定；内容区独立滚动。

### 7.2 左栏：项目 + 文件树

**项目列表**

- 单行：`★`（默认工作目录）+ 名称 + 右侧小字（「需加载」/分支名可选 P2）。
- 选中态：整行 accent 背景；再次点击已选中项不重新加载（幂等）。
- 项目加载：选中项目（无论是否已有 wsId）都行内显示「加载中…」并调用 `create_workspace` 确保本机 SSE；服务端按 path 去重，已有本地会话时即时返回；失败显示行内错误 + 重试。
- 项目较多时，项目区可折叠（标题栏箭头，状态记忆）。

**文件树**

- 行结构：`缩进 + 展开箭头（目录）+ 名称 + 状态徽标`。`symlink:true` 加链接标记；`external:true` 行置灰、禁用展开/预览（tooltip「链接指向项目外」）。名称与路径必须用 `textContent` / `escHtml` 写入，不能把服务端字符串拼进 `innerHTML`。
- 目录展开：首次展开时 `GET …/files?path=dir`，加载中显示行内 spinner；失败显示 `!` 图标 + hover 提示，点击重试。
- 排序：服务端已排好（目录优先、大小写不敏感）；前端不再排序，保证与「隐藏/忽略」过滤后的顺序稳定。
- 空目录显示「目录为空」占位行。
- 点击文件：`selectFile(path)`；文件行高亮；同时保持目录展开状态。
- 双击文件（或行尾「差异」图标）：直接打开差异 TAB。
- 行 hover 显示操作图标：「查看差异」（仅变更文件）。
- 文件树根节点显示项目名，默认展开。

### 7.3 右侧：预览 / 差异

**头部**

- 面包屑路径（可点击任意祖先目录：收起/展开到该目录）。
- 状态徽标（同文件树）；重命名时显示 `old → new` 悬浮提示。
- TAB：`预览`；若文件在 status 中（含未跟踪）则显示 `差异` TAB；另有一个与文件无关的顶层 `Git 命令` TAB（见 §7.9）。
- 工具按钮：刷新（当前文件）、复制路径、换行开关（预览）、`staged` 切换（差异 TAB 内）。

**预览（viewer）**

- `<pre>` + 行号列，等宽字体；保留缩进；`tab-size: 4`。
- **安全渲染**：文件内容、路径、diff、命令输出全部是服务端返回的不可信文本；必须用 `textContent`（或现有 `escHtml`）写入，禁止 `innerHTML` 拼接。否则一个含 `<img onerror=…>` 的文件在 WebView 里就是 XSS（Tauri 环境还带着 IPC 能力）。
- 大文件截断：顶部黄色提示条「文件过大，仅显示前 N MB」。
- 二进制：居中占位「二进制文件，无法预览」+ 文件大小。
- 空文件：占位「文件为空」。
- 未跟踪/变更文件：预览与磁盘内容一致（不是 HEAD 内容）。

**差异（diff）**

- 工具栏：`工作区` / `暂存` 分段控件。仅当 status 的 `index` 与 `worktree` 指出对应侧有变更时可选；否则置灰并解释（如「暂存区无变更」）。
- 渲染：
  - hunk 头 `@@ -a,b +c,d @@`：灰底、等宽、sticky（滚动时吸顶）。
  - `+` 行：绿色底（`rgba(git-added, 0.14)`）+ 绿色行首 `+`。
  - `-` 行：红色底 + 红色 `-`。
  - 上下文行：正常文本色，行号双列（旧号/新号）。
  - `\ No newline at end of file`：灰斜体。
  - `diff --git`、`index`、`---`、`+++` 头：不展示（路径已在头部），但保留 `new file mode` / `deleted file mode` / `rename from/to` / `Binary files` 作为信息行。
- 未跟踪：前端把内容按行渲染成「全部 `+`」的伪 diff（行号列只显示新号），顶部提示「未跟踪文件：显示完整内容」。
- 二进制：占位「二进制文件，无法显示差异」。
- 无变更：占位「工作区无差异」/「暂存区无差异」。
- 截断：顶部提示「差异过大，仅显示前 2 MB」。

### 7.4 Git 状态颜色与徽标

颜色按**展示徽标**决定（优先级：冲突 > 删除 > 修改 > 重命名 > 新增 > 未跟踪）：

| 展示态 | 判定（porcelain X/Y） | 徽标 | 暗色 | light 主题 | 附加样式 |
| --- | --- | --- | --- | --- | --- |
| 冲突 | `U` 出现在任一位置，或 `AA`/`DD` | `C` | `#ff5c8a` | `#a40e26` | 加粗 |
| 删除 | `D` 出现在任一位置 | `D` | `#ef596f` | `#cf222e` | 名称删除线 |
| 修改 | 其余且非 `?`/`A`/`R` | `M` | `#e5c07b` | `#9a6700` | — |
| 重命名 | `X == "R"` | `R` | `#61afef` | `#0969da` | hover 显示 `orig_path` |
| 新增（已暂存） | `X == "A"` | `A` | `#98c379` | `#1a7f37` | — |
| 未跟踪 | `X == "?" && Y == "?"` | `U` | `#98c379` | `#1a7f37` | 斜体可选（默认不斜） |
| 忽略（P1） | `X == "!"` | — | `--c-text-3` | 同 | 变暗 |

规则：

- **颜色只作用于文件名/目录名与徽标**，不整行染色（避免大面积色块）。
- 目录名颜色取子树内**最高优先级**的聚合状态（`aggregateDir`），与文件同色系；行尾可再显示一个小圆点强化提示。
- 同时存在暂存与工作区变更（如 `MM`）时：徽标只显示一个字母（按上表优先级），`title` 写明「已暂存修改 + 工作区修改」，行尾加一个 2px 小方块表示「有已暂存变更」。
- 非 Git 项目：所有文件使用正常文本色；状态栏显示「非 Git 仓库」；不显示「差异」TAB。
- 颜色必须用 CSS 变量（见 §7.6），不在 JS 里写死。

### 7.5 状态栏

- 左侧：`⎇ 分支名`（detached 时显示 `HEAD@3f9c1ab`）、`↑ahead`、`↓behind`（为 0 时隐藏）。
- 中间：统计 `N 修改 · N 新增 · N 删除`（按展示徽标聚合，重命名/冲突单独计数）。
- 右侧：`最近刷新 15:42:10`；刷新失败时红点 + 错误提示。
- 非 Git：只显示「非 Git 仓库 / 未安装 git」。
- `truncated` 时追加 `（状态已截断）`。

### 7.6 主题与样式

- 全部选择器前缀 `projects-`；视图根容器 `.projects-view` 上定义 Git 颜色变量：

```css
.projects-view {
  --git-modified: #e5c07b;
  --git-added: #98c379;
  --git-deleted: #ef596f;
  --git-renamed: #61afef;
  --git-conflict: #ff5c8a;
  --git-added-bg: rgba(152, 195, 121, 0.14);
  --git-deleted-bg: rgba(239, 89, 111, 0.14);
}
html[data-theme="light"] .projects-view {
  --git-modified: #9a6700;
  --git-added: #1a7f37;
  --git-deleted: #cf222e;
  --git-renamed: #0969da;
  --git-conflict: #a40e26;
}
```

- 其余颜色一律用壳层变量（`--c-bg`、`--c-panel`、`--c-border`、`--c-text*`、`--c-accent`）。
- 视图内**不得**重新定义 `*` reset 或 `body` 样式（`desktop/doc/frontend-architecture.md` 样式隔离约定）。
- 行高统一 22px，树节点缩进 14px/层；长文件名省略号 + `title` 全路径。

### 7.7 交互细节

| 操作 | 行为 |
| --- | --- |
| 点击项目 | 切换文件树；已选中则无动作；未加载/未确保会话的项目先 `create_workspace` |
| 点击目录 | 展开/收起；首次展开拉取子项 |
| 点击文件 | 右侧预览；保持树与展开状态 |
| 双击文件 | 右侧切到差异（无变更则仍预览） |
| 点击差异图标 | 直接打开差异 |
| Tab 切换 | 预览 / 差异；每个文件记住上次使用的 TAB（内存，不持久化） |
| 刷新按钮 | 刷新 status + 当前文件 + 所有已展开目录（并发上限 3） |
| F5 / Ctrl+R | **不**绑定（避免与 WebView 刷新冲突） |
| 右键 | P0 不做上下文菜单 |
| 键盘 | P1：↑↓ 移动、←→ 收起/展开、Enter 打开 |

### 7.8 空态 / 加载 / 错误

| 场景 | 展示 |
| --- | --- |
| 未连接服务端 | 整页空态：「未连接服务端」+「去设置连接服务端」（`navigateTo("/settings?panel=server")`） |
| 服务端缺少 capability | 整页空态：「服务端版本过低，请升级服务端后使用项目管理」 |
| 没有工作目录 | 左栏空态：「还没有加载项目」+ 文案引导去 Agent 页工作目录下拉添加 |
| 项目列表加载失败 | 左栏错误行 + 重试 |
| 目录加载失败 | 该目录行 `!` + 重试 |
| 工作区失效（任一 workspace 接口 404） | 顶部横幅「工作区已失效」+「重新加载项目」按钮；点击重新 `create_workspace`、清空目录/状态缓存并重载根目录 |
| 项目目录不存在（`status.exists=false`） | 文件树与命令面板禁用，横幅提示「服务端上该目录不存在或已失去访问权限」 |
| 文件读取失败 | 右侧错误占位 + 错误文本 + 重试 |
| Git 未安装 | 状态栏「服务端未安装 git」；树无颜色；差异 TAB/命令面板禁用 |
| `truncated` | 对应位置的黄色提示条 |

### 7.9 Git 命令面板（执行与管理）

**入口**：右侧内容区顶部 TAB 增加第三项 `Git 命令`（与 `预览` / `差异` 同级）。未选中文件时，Git 项目默认落在该 TAB；非 Git / 未安装 git 时 TAB 可见但禁用并说明原因；服务端缺少 `workspace_git_exec` capability 时 TAB 隐藏并提示升级。

> 备选布局是 VS Code 式底部抽屉（可边看文件边执行）。P0 先用顶 层 TAB 降低布局与拖拽复杂度；若审核认为抽屉更合适，在 S4b 前确定（只影响 `template.js`/`ui.js`，不影响接口）。

**布局**：

```
┌ 命令列表 (260px) ────────┬ 命令详情 / 输出 ───────────────────────────────┐
│ [搜索命令…]              │ 提交（commit）                        [写入]    │
│ ★ 收藏                   │ 把已暂存的改动提交为一个新 commit                  │
│ 查看                     │ 提交信息 *                                       │
│  · 状态 (status)         │ ┌────────────────────────────────────────────┐  │
│  · 提交日志 (log)        │ │ fix: prevent session loading from crashing  │  │
│  · 分支列表 (branch)     │ └────────────────────────────────────────────┘  │
│ 同步                     │ 命令预览：git commit -m "fix: ..."              │
│  · 拉取 (pull)           │ [执行]  [清空输出]                              │
│ 变更                     │ ── 输出 ─────────────────────────────────────── │
│  · 提交 (commit)         │ $ git commit -m "fix: ..."                     │
│ 危险操作 ▸               │ exit 0 · 842ms · 复制输出                       │
│                          │ [main 3f9c1ab] fix: ...                        │
│ 最近执行                 │ 1 file changed, 2 insertions(+)                │
└──────────────────────────┴─────────────────────────────────────────────────┘
```

**命令列表**

- 分组固定顺序：收藏 → 查看（read）→ 同步（sync）→ 变更（change）→ 危险操作（danger，默认折叠）。
- 每行：标签 + 风险圆点（read 灰 / write 黄 / danger 红）+ 收藏星标（hover 显示）。
- 搜索：按中/英标签与命令 id 子串过滤；无匹配时显示空态。
- 只渲染服务端目录返回的 id；目录里有、桌面端无 i18n 的 id 回退显示 id（不崩、不隐藏）。
- 非 Git / git 未安装：整列表禁用，顶部说明原因。
- 点击左侧文件会切回「预览」TAB；「Git 命令」面板的选中项/输出不丢失，再次点 TAB 可回来。

**详情区（上半）**

- 标题 + 风险徽标 + 一句描述（i18n）。
- 参数表单按 schema 生成：`text`（单行；`multiline` 时多行）、`int`（数字输入）、`bool`（复选框）、`path`（文本 + 「填入当前选中文件」按钮）、`branch` / `rev`（文本；P1 提供最近分支/提交候选）。
- 选中文件后，`add_file` / `unstage_file` / `restore_file` 的 `path` 可一键填入；P1 再在文件行 hover 提供「暂存 / 取消暂存 / 丢弃改动」快捷入口。
- 命令预览：用目录返回的 `preview` + 当前参数值实时拼接（引号转义），让用户在点执行前看到将运行的 argv。
- 执行按钮：必填缺失/越界时禁用并高亮对应字段；执行中显示 spinner + 已耗时秒数；同一项目同一时刻只允许一条命令（其余按钮禁用）。

**危险确认**

- `normal`：弹窗展示命令预览 + 目标说明 + 「执行」/「取消」。
- `strong`：红色弹窗，必须完成其一：
  - 输入目标名（branch / rev / 文件路径最后一段）精确匹配；或
  - 勾选「我已知晓该操作可能丢失未提交的改动，且不受 Agent 撤销保护」。
- 仓库级语义命令（`reset` / `switch` / `merge` / `pull` / `branch_delete`）在弹窗中额外提示「影响整个仓库，不仅是当前项目目录」；`commit` 提示「提交索引中的全部已暂存改动」。
- 关闭弹窗不发请求；服务端对缺少/错误 `ack` 的请求返回 `400`。

**输出区（下半）**

- 头部：`$ display`、退出码徽标（0 绿 / 非 0 红 / 超时橙）、耗时、复制输出、清空。
- stdout/stderr/display 同样是不可信文本：用 `textContent`/`escHtml` 写入，禁止 `innerHTML` 拼接。
- stdout 正常色；stderr 红色；截断时黄条「输出已截断（仅显示前 N KiB）」。
- 等宽 `<pre>` 保留换行；不解析 ANSI 转义（按原文显示）。空输出显示「（无输出）」。
- 执行中显示已等待时间；P0 不提供取消按钮（见 §12 Q11）。

**历史与收藏（“管理”）**

- 「最近执行」最多 20 条（`localStorage["projects.gitHistory"]`）：命令标签、时间、退出码；点击回填参数，不自动执行。
- 收藏：`localStorage["projects.gitFavorites"]`（id 数组），收藏项置顶。
- 分组折叠状态：`localStorage["projects.gitGroupsCollapsed"]`。
- 历史只存元数据（id / params / 时间 / 退出码），**不存 stdout/stderr**（可能含敏感信息）；`text` 类参数只存前 40 字符 + 总长度，避免 commit message 等泄露到 `localStorage`。
- P1：自定义命令（受限模板）与跨设备同步，见 §12 Q10。

**刷新联动**：结果 `exit_code==0 && mutates` → 立即 `refreshAll({status:true, tree:true, file:true})`；`timed_out` / 非 0 → 只刷新 status（可能已部分落盘）。刷新时若当前预览/差异的文件已被删除或还原（内容接口 404），右侧显示「文件已不存在/已变更」并提供重新选择提示，不保留过期内容。

**错误展示**：HTTP `400/403/404/409/500` 分别映射「参数错误 / 路径不合法 / 工作区失效 / 有命令正在执行 / 服务端执行失败」，stderr 原样附在结果区下方。

---

## 8. 前端状态模型与关键算法

### 8.1 状态（`store.js`）

```js
/** @typedef {{name:string,path:string,is_dir:boolean,size:number,mtime:number,symlink:boolean,external?:boolean,hidden:boolean,deleted?:boolean}} DirEntry */
/** @typedef {{path:string,name:string,source:"workdir"|"workspace",isDefault:boolean,wsId:string|null,loadState:"idle"|"loading"|"error",error?:string}} Project */
/** @typedef {{path:string,index:string,worktree:string,untracked:boolean,orig_path:string}} StatusEntry */
/** @typedef {{exists:boolean,isRepo:boolean,gitInstalled:boolean,branch:string,detached:boolean,head:string,ahead:number,behind:number,entries:Map<string,StatusEntry>,lowerIndex:Map<string,StatusEntry>|null,dirIndex:Map<string,string>,truncated:boolean,fetchedAt:number}} GitStatus */
/** @typedef {{id:string,group:string,risk:string,confirm:string,network:boolean,mutates:boolean,timeout_sec:number,preview:string,params:GitCommandParam[]}} GitCommand */
/** @typedef {{name:string,type:string,required:boolean,default?:string,min?:number,max?:number,max_len?:number,options?:string[]}} GitCommandParam */
/** @typedef {{id:string,display:string,exit_code:number,stdout:string,stderr:string,duration_ms:number,timed_out:boolean,truncated:boolean}} GitExecResult */

const state = {
  root: /** @type {HTMLElement|null} */ (null),
  caps: { files: false, git: false, gitExec: false },
  /** @type {Project[]} */ projects: [],
  activePath: "",                 // 选中项目路径
  wsId: "",                       // 选中项目的 workspace id
  clientId: "",                   // crypto.randomUUID()，创建 workspace 用
  /** @type {Map<string,{entries:DirEntry[],loading:boolean,error:string,truncated:boolean}>} */ dirs: new Map(), // key: rel dir（""=根）
  /** @type {Set<string>} */ expanded: new Set(),
  /** @type {GitStatus|null} */ git: null,
  selection: { path: "", mode: "preview", stagedTouched: false }, // mode: preview|diff|git
  /** @type {{path:string,loading:boolean,error:string,data:FileContent|null}} */ file: { path: "", loading: false, error: "", data: null },
  /** @type {{path:string,staged:boolean,loading:boolean,error:string,data:GitDiff|null}} */ diff: {...},
  /**
   * Git 命令面板：目录按 wsId 缓存（首次打开 TAB 才拉）；
   * running 是“本项目有待执行命令”的 UI 闸门，服务端互斥兜底。
   * @type {{commands:Map<string,GitCommand>,loading:boolean,error:string,selectedId:string,running:boolean,startedAt:number,result:GitExecResult|null}}
   */
  gitCmd: { commands: new Map(), loading: false, error: "", selectedId: "", running: false, startedAt: 0, result: null },
  seq: 0,                         // 项目切换序号：所有异步回调校验它
  destroyed: false,               // unmount 后置 true，异步回调立即返回
  statusSeq: 0, timers: [], unlisten: null, inflight: new Map(),
};
```

约定：视图模块内部用上述 `state`；**不**写 `window.__agent_state`（那是 Agent 页的跨视图状态）。项目页不影响 Agent 的 `agentBusy`。

### 8.2 请求层（`api.js`）

```js
export async function api(method, path, body) {
  return window.__agent_invoke("agent_http_request", { method, path, body: body ?? null });
}
export function httpStatus(err) {
  const m = String(err && (err.message || err)).match(/^HTTP (\d{3})\b/);
  return m ? Number(m[1]) : 0;
}
export function qs(params) { /* URLSearchParams，path 用 encodeURIComponent */ }
```

- 所有 GET 路径单飞：`inflight: Map<key, Promise>`；相同 key 复用进行中的 Promise（避免目录重复点击、轮询叠加）。**POST 不做单飞**（命令执行不能去重/合并）。
- `probeCapabilities()`：`GET /v1/version`，把 `capabilities` 映射为 `state.caps.files/git/gitExec`；请求失败向上抛，由页面显示「未连接服务端」空态。
- 所有响应回写前校验 `seq`（项目切换后丢弃旧响应）与 `destroyed`（unmount 后不再碰 DOM/状态）。
- 错误统一转成 `{status, message}`，由调用方决定展示位置。

### 8.3 文件树加载与状态合并（伪代码）

```js
async function loadDir(relDir, force = false) {
  const cur = state.dirs.get(relDir);
  if (!force && cur && !cur.error && (cur.loading || cur.entries)) return;
  const seq = state.seq;
  state.dirs.set(relDir, { entries: cur?.entries || [], loading: true, error: "", truncated: false });
  try {
    const res = await api("GET", `/v1/workspaces/${state.wsId}/files?path=${encodeURIComponent(relDir)}`);
    if (seq !== state.seq) return;
    state.dirs.set(relDir, { entries: res.entries, loading: false, error: "", truncated: !!res.truncated });
  } catch (e) {
    if (seq !== state.seq) return;
    state.dirs.set(relDir, { entries: [], loading: false, error: message(e), truncated: false });
  }
  renderTree();
}

function statusOf(relPath) {
  if (!state.git || !state.git.isRepo) return null;
  if (state.git.entries.has(relPath)) return state.git.entries.get(relPath);
  // Windows 大小写兜底：只建一次小写索引
  return state.git.lowerIndex ? state.git.lowerIndex.get(relPath.toLowerCase()) || null : null;
}

const PRIORITY = ["conflict", "deleted", "modified", "renamed", "added", "untracked"];
function badgeOf(e) {
  const x = e.index, y = e.worktree;
  if (x === "?" && y === "?") return "untracked";
  if (x === "U" || y === "U" || (x === "A" && y === "A") || (x === "D" && y === "D")) return "conflict";
  if (x === "D" || y === "D") return "deleted";
  if (x === "R") return "renamed";
  if (x === "C") return "added";
  if (x === "A") return "added";
  return "modified";
}

// status 刷新时一次性预计算目录聚合：5000 条 × 深度，渲染时 O(1)。
// 避免每次展开目录都全量扫描 entries（大仓库 + 深目录会明显卡顿）。
function buildDirIndex(entries) {
  const idx = new Map(); // relDir -> badge
  for (const [p, e] of entries) {
    const badge = badgeOf(e);
    let dir = parentDir(p);
    while (true) {
      const prev = idx.get(dir);
      if (!prev || PRIORITY.indexOf(badge) < PRIORITY.indexOf(prev)) idx.set(dir, badge);
      if (dir === "") break;
      dir = parentDir(dir);
    }
  }
  return idx;
}
function aggregateDir(relDir) {
  return state.git.dirIndex.get(relDir) || null; // null = 无变更
}
function withVirtualDeleted(entries, relDir) {
  // status 里存在、磁盘列表里没有、且状态含 D 的条目 → 追加为虚拟节点
  const names = new Set(entries.map(e => e.path));
  for (const [p, e] of state.git.entries) {
    if (parentDir(p) !== relDir) continue;
    if (names.has(p)) continue;
    if (e.index === "D" || e.worktree === "D") entries.push({ name: basename(p), path: p, is_dir: false, deleted: true });
  }
  return entries;
}
```

补充：

- status 响应写入状态时同时构建 `lowerIndex`（Windows 大小写兜底）与 `dirIndex`（目录聚合），二者随 status 一起失效/重建。
- 目录聚合在 **status 刷新时**调用 `buildDirIndex` 预计算（`entries` 最多 5000，每条向上遍历父目录），渲染/展开时 O(1) 查表；不保留逐帧扫描。
- 目录行圆点颜色取 `aggregateDir`；文件行颜色取 `statusOf`。
- 若 git status `truncated:true`，`dirIndex` 只覆盖已返回条目，状态栏提示。
- 删除的是整个目录时，仅在最近的**已存在父目录**下补一个 `deleted:true` 的目录节点（不可展开、红色删除线），不递归合成其子文件；删除明细看差异/统计。避免为不存在的目录发 `files` 请求。
- 文件树**不**应用 `fsext` 的 `commonIgnoredDirs`（用户明确要「所有文件夹和文件」）；只在服务端过滤 `.git`，`node_modules` 等默认显示、默认收起。P1 增加「隐藏被忽略文件」开关（服务端新增独立参数；实现时需把 gitignore 规则与 hidden/common-dir 规则拆开，不能直接复用 `FastGlobWalker.ShouldSkip` 的混合语义）。

### 8.4 刷新触发矩阵

| 触发 | 文件树 | Git 状态 | 说明 |
| --- | --- | --- | --- |
| 进入页面 / 切换项目 | 重新加载根 + 清空缓存 | 立即拉取 | 切换项目 `seq++`，旧响应丢弃 |
| 展开目录 | 首次加载该目录 | 不拉 | — |
| 点击文件 | 不拉 | 不拉 | 若 status 超过 15s 未刷新，则后台拉一次 |
| 手动刷新 | 重载根 + 所有已展开目录（并发 3） | 立即拉取 | 期间按钮 spinner |
| SSE `file` / `run_complete`（同 workspace） | 标记 stale，**不**自动重载全部 | 防抖 800ms 后拉取 | 只有存在 SSE 会话的 workspace 才会收到；自动重载仅当已展开目录 ≤ 10，否则显示「文件已变化，点击刷新」 |
| 窗口 focus / 页面可见性恢复 | 若存在 stale 标记则重载根 | 状态超过 15s 则拉取 | `document.visibilitychange` |
| 轮询 | 不轮询 | 页面可见时每 **15s** 拉取一次（仅 `isRepo && gitInstalled`；非 Git / 未装 git 不轮询） | 页面隐藏/卸载即停；失败退避到 30s |
| 打开差异 | 不拉 | 若文件状态缺失则拉一次 | — |
| Git 命令执行成功（`mutates` 且 `exit_code==0`） | 重载根 + 已展开目录（≤10；否则标 stale） | 立即拉取 | 非 0 / 超时只刷新 status（可能已部分落盘）；失败不刷新文件内容 |
| Git 命令执行中 | 不刷新 | **暂停轮询与手动刷新** | 避免把中间态（index.lock、半写完文件）当最终状态；命令结束后按 exit_code 统一刷新 |

设计理由：`git status` 是 spawn 进程，不能高频；文件树重载是 I/O，按需最稳。SSE 只能覆盖「有 Rust SSE 会话」的 workspace（即通过 `create_workspace` 建过的），所以不能完全依赖它。轮询条件（`isRepo && gitInstalled`）在每次 status 刷新后重新评估：例如仓库刚被 `git init`，手动刷新检测到 `isRepo:true` 后应自动开始轮询。

### 8.5 Diff 解析器（`diff.js`）

```js
/**
 * @param {string} text  unified diff
 * @returns {Array<{kind:"hunk"|"ctx"|"add"|"del"|"meta"|"nonewline", text:string, oldNo?:number, newNo?:number}>}
 */
function parseUnifiedDiff(text) {
  const out = [];
  let oldNo = 0, newNo = 0, inHunk = false;
  const META = /^(new file mode|deleted file mode|old mode|new mode|rename from|rename to|similarity index|dissimilarity index|copy from|copy to|Binary files|GIT binary patch)/;
  for (const raw of text.split("\n")) {
    if (raw.startsWith("diff --git")) { inHunk = false; continue; }      // 文件边界
    if (raw.startsWith("@@")) {
      const m = raw.match(/^@@ -(\d+)(?:,\d+)? \+(\d+)(?:,\d+)? @@/);
      if (m) { oldNo = +m[1]; newNo = +m[2]; out.push({ kind: "hunk", text: raw }); }
      inHunk = true;
      continue;
    }
    // 只有 hunk 之前才可能是文件头；hunk 内的 "--- xxx" 是删除行内容，
    // 不能按文件头处理（否则 "-- foo" 这类内容会丢字/丢行）。
    if (!inHunk && (raw.startsWith("index ") || raw.startsWith("--- ") || raw.startsWith("+++ "))) continue;
    if (!inHunk && META.test(raw)) { out.push({ kind: "meta", text: raw }); continue; }
    if (raw.startsWith("+")) { out.push({ kind: "add", text: raw.slice(1), newNo }); newNo++; continue; }
    if (raw.startsWith("-")) { out.push({ kind: "del", text: raw.slice(1), oldNo }); oldNo++; continue; }
    if (raw.startsWith("\\")) { out.push({ kind: "nonewline", text: raw }); continue; }
    if (raw === "") continue;                     // 末尾换行
    out.push({ kind: "ctx", text: raw.slice(1), oldNo, newNo }); oldNo++; newNo++;
  }
  return out;
}
```

- 行号列：`add` 只显示新号，`del` 只显示旧号，`ctx` 双列。
- 渲染用 `DocumentFragment` 一次性插入（大 diff 不分块渲染；2 MiB 上限已经约束规模）。
- 未跟踪文件的「伪 diff」：`content.split("\n")` → 每行 `add`，`newNo` 从 1 递增。
- 不做语法高亮、不做字符级高亮（P2）。

### 8.6 Git 命令面板状态与执行生命周期（`git_commands.js`）

桌面端维护 `COMMAND_META`（`id → { 标签/描述/分组显示名/参数控件细节 }`），只负责渲染与 i18n；**存在性、风险级别、确认级别、参数 schema 一律以服务端目录为准**。服务端新增 id 而桌面端未更新时，按 id 原样展示（无描述、按 schema 生成控件），保证前后端可独立升级。

```text
ensureCatalog():
  if !state.caps.gitExec            → 显示「服务端不支持，请升级」
  if gitCmd.commands.size > 0       → return
  GET /v1/workspaces/{wsId}/git/commands
  → Map(id → GitCommand)；目录是静态元数据，视图生命周期内缓存，重连服务端后清空

run(cmd):
  if gitCmd.running                 → return（同一项目同时只允许一条）
  前端校验 params（必填/范围/长度）→ 不通过则高亮字段并中止
  if cmd.confirm != "none"          → 弹确认（normal/strong）得到 ack；取消则中止
  gitCmd.running = true, startedAt = now
  const seq = state.seq
  try:
    res = POST /v1/workspaces/{wsId}/git/exec { id, params, ack }
    if seq != state.seq             → return（已切项目，丢弃结果）
    gitCmd.result = res
    pushHistory(cmd, params, res)   // 只存元数据
    if res.exit_code == 0 && cmd.mutates → refreshAll({status,tree,file})
    else                                 → refreshStatus()
  catch e:
    gitCmd.result = 失败结果（HTTP 状态映射文案 + stderr 区显示 message）
  finally:
    gitCmd.running = false
```

- **表单与预览**：`formValues` 按命令 id 保存在模块内；`formatPreview(cmd, values)` 把 `{name}` 替换为 `quote(value)`（双引号包裹、转义 `\` 与 `"`、换行转 `\n`），仅用于展示。服务端返回的 `display` 才是权威回显。
- **强确认目标名**：取命令的首个 `branch` / `rev` / `path` 参数值作为待输入目标，必须与输入框完全一致；`clean_force` 没有目标参数 → 只允许勾选红色确认。
- **离开页面不取消**：`unmount` 只解绑 UI；请求在 Rust 侧继续，结果被丢弃，重新进入以 `git status` 为准。P1 再实现取消（§12 Q11）。
- **切换项目不取消**：执行中切到另一个项目，旧项目的命令仍会在服务端跑完（可能已改文件）；新项目页面以自身 status 为准。切换时把 `gitCmd.running` 置 false、清空 `result/selectedId`（历史/收藏保留），旧请求结果按 `seq` 丢弃；执行期间暂停 status 轮询与树刷新，结束后恢复。
- **历史**：`{ id, paramsForHistory, at, exitCode, timedOut }`，最多 20 条，按时间倒序；同一 id 重复执行只更新时间。`text` 类参数只保存前 40 字符 + 总长度（避免 commit message / token 泄漏到 `localStorage`），其余参数原样保存。
- **收藏**：`Set<id>`；收藏置顶但不改变分组内顺序（分组顺序固定）。
- **刷新去重**：命令成功后的刷新与 SSE `run_complete` / 文件树 stale 刷新共用 800ms 防抖，避免一次操作触发多轮重载。

---

## 9. 精准改动清单（文件级）

### 9.1 服务端（**需审核后实施**）

| 文件 | 改动 |
| --- | --- |
| `internal/server/workspace_files.go`（新增） | 目录列表 + 文件内容两个 handler；路径解析、包含性校验、二进制/截断 |
| `internal/server/workspace_git.go`（新增） | status + diff + commands 目录 + exec 四个 handler；git 命令、porcelain 解析、prefix 映射、命令执行入口 |
| `internal/backend/git_commands.go`（新增） | 命令目录（argv 模板/风险/确认/超时/参数 schema）、参数校验、执行器、workspace 级写互斥 |
| `internal/server/server.go` | `installHandler()` 注册 6 条路由 |
| `internal/proto/workspace_files.go`（新增） | 文件浏览响应类型 + swagger 注释 |
| `internal/proto/git_commands.go`（新增） | 命令目录/执行请求响应类型 + swagger 注释 |
| `internal/backend/backend.go` | `VersionInfo()` capabilities 追加 `workspace_files`、`workspace_git`、`workspace_git_exec` |
| `internal/server/workspace_files_test.go`（新增） | 见 §10.1 |
| `internal/server/workspace_git_test.go`（新增） | 见 §10.1 |
| `internal/backend/git_commands_test.go`（新增） | 命令目录/参数校验/执行/互斥，见 §10.1 |
| `docs/server-api.md` | 新增「文件与 Git 接口」章节 + 目录 + 端点总表 + capabilities 说明 |
| `desktop/doc/server-api.md` | 与上同步（硬规则要求两份一致） |

> 服务端改动完成后按仓库规则重新编译并**单独分发**服务端二进制（桌面端不打包服务端）；本地联调需重启 `tigerAgent --host tcp://…`。

### 9.2 桌面端

| 文件 | 改动 |
| --- | --- |
| `desktop/src/index.html` | TAB DOM、TAB 样式选择器（4 组）、`routes`、`setActiveNav` 数组 |
| `desktop/src/views/projects.js`（新增） | 视图入口 |
| `desktop/src/views/projects/{api,store,template,projects_list,tree,viewer,diff,git,git_commands,ui}.js`（新增） | 见 §6.2；`git_commands.js` 覆盖命令面板与执行生命周期 |
| `desktop/src/i18n.js` | EN 词典新增 `// ===== projects.js =====` 段（附录 C） |
| `desktop/doc/frontend-architecture.md` | 更新「底部 TAB 固定为 …」与视图清单；补充项目页刷新策略 |
| `desktop/AGENTS.md` | 「方案与实施记录」加一行指向本文档（本次已加） |
| 根 `AGENTS.md` | 根文档索引加一行 `docs/project-management-plan.md`（本次已加） |

不做：`src-tauri/**` 零改动（无新 IPC 命令、无新事件）；`jsconfig.json` 无需改（新文件在 `src/**/*.js` 内）。

---

## 10. 测试计划

### 10.1 Go 单测（新增）

`internal/server/workspace_files_test.go`

- 路径：根、嵌套、`..`、绝对路径、盘符/UNC（Windows）、NUL 字节、`.git/config`、符号链接（指向 workspace 内目录 → `is_dir:true` 可展开；指向 workspace 外 → `external:true` 且内容接口 403）。
- 列表：目录优先排序、隐藏文件、2000 条截断、目录不可读 → 400、workspace 不存在 → 404。
- 内容：UTF-8、含中文、BOM、CRLF、空文件、二进制（含 0x00）、1 MiB 截断、多字节字符被截断时回退到合法边界、目录 → 400、文件不存在 → 404。

`internal/server/workspace_git_test.go`

- 前置：`exec.LookPath("git")` 不存在则 `t.Skip`；`t.TempDir()` 内 `git init` + `git -c user.email=… -c user.name=… commit`。
- status：干净仓库、工作区修改、暂存修改、未跟踪、暂存删除、工作区删除、重命名（`git mv`）、冲突（构造 `UU`，可选）、非仓库、workspace 目录被删（`exists:false`）、git 未安装（PATH 注入空目录，可选）。
- **子目录 workspace**：仓库根下建 `sub/` 作为 workspace，确认路径已去掉 `sub/` 前缀（§5.4）。
- 截断：构造 > 5000 条状态（可用脚本批量建文件，或直接单测 `parsePorcelain` 截断逻辑）。
- diff：工作区 diff、`--cached` diff、未跟踪（`untracked:true` + 空 diff）、二进制、删除、空 diff、2 MiB 截断。
- 命令目录：`GET .../git/commands` 返回全部内置 id；每条命令的 `group/risk/confirm/params/timeout_sec` 与附录 B.4 一致；非仓库也能拿到目录。
- `VersionInfo().Capabilities` 含三个新标记。

`internal/backend/git_commands_test.go`

- 参数校验：未知 id、多余 key、缺必填、int 越界、text 超长、NUL、branch 首字符 `-` 与非法字符、`git check-ref-format --branch` 拒绝的名字、path 逃逸 / `.git` / `:(glob)` 魔法（依赖 `GIT_LITERAL_PATHSPECS=1`）。
- 命令拼装：每条 id 用样例参数断言最终 argv（如 `commit` → `["commit","-m",message]`），防止模板被改出自由参数。
- 执行（前置同 `workspace_git_test.go`）：`status`、`add_all`/`add_file` + `unstage_file`/`unstage_all`（含无 HEAD 新仓库）+ `commit`、`restore_file` 丢弃改动、`stash push/list/pop`、`branch_create/switch/branch_delete`、`merge`、`reset_soft`、`clean_dry_run`；`ack` 缺失/错误 → 400；写命令并发 → 409（可注入阻塞 hook 或直接对锁做单测）；输出截断与超时用可注入的零散参数测试。
- 网络类（fetch/pull/push）：用本地 bare 仓库作为 remote，能跑则跑，否则 `t.Skip`。

运行：新增测试函数统一以 `TestWorkspaceFiles` / `TestWorkspaceGit` / `TestGitCommand` 前缀命名，`go test ./internal/server/ ./internal/backend/ -run 'WorkspaceFiles|WorkspaceGit|GitCommand' -count=1`；全量 `go build ./...` + `go test ./internal/... -count=1`（Windows 上 `internal/shell`、`internal/server` 偶发环境问题见根 `AGENTS.md`，需在未改动 HEAD 上复现确认）。

### 10.2 前端检查

- `pnpm typecheck`（必跑）。
- 控制台无报错；切换视图后无重复监听（`unmount` 必须解绑 SSE/定时器/DOM）。

### 10.3 手工验收清单

| # | 场景 | 期望 |
| --- | --- | --- |
| 1 | 底部 TAB 顺序与高亮 | Agent / 项目管理 / 技能管理 / 设置；进入 `#/projects` 高亮正确 |
| 2 | 直链 `#/projects` 刷新 | 正常渲染，不闪回 Agent |
| 3 | Agent 运行中点击项目管理 | 提示「大模型正在工作，请勿切换页面」，不跳转 |
| 4 | 两个工作目录切换 | 树、状态、预览全部跟随；无旧项目残留 |
| 5 | 未加载的工作目录 | 点击后成功加载并展示树；重复点击不重复建 workspace |
| 6 | 非 Git 目录 | 无颜色、状态栏提示；无差异 TAB |
| 7 | Git 目录（改/增/删/重命名/未跟踪各 1 个） | 颜色与徽标、目录圆点、统计栏均正确 |
| 8 | 子目录 workspace（仓库子目录） | 状态路径不出现 `sub/` 前缀错位 |
| 9 | 中文/空格文件名 | 状态、预览、diff 均正常 |
| 10 | 大文件（>1 MiB）与二进制 | 截断/占位提示，不白屏 |
| 11 | 暂存后再改同一文件 | 工作区/暂存切换各自正确 |
| 12 | 未跟踪文件看差异 | 全 `+` 行，行号从 1 开始 |
| 13 | Agent 修改文件后返回项目页 | 15s 内或手动刷新后颜色/统计更新（有 SSE 会话时更快） |
| 14 | 远程服务端 | 全部功能正常（证明没有依赖本地文件系统） |
| 15 | 主题切换（默认 / vscode / onedark / light） | 颜色可读、无硬编码深色 |
| 16 | 断开服务端 | 整页空态 + 去设置；恢复后重试成功 |
| 17 | 老服务端（无 capability） | 「服务端版本过低」提示，不出现半残 UI；缺 `workspace_git_exec` 时只隐藏命令 TAB |
| 18 | Git 命令 TAB 打开 | 命令按分组展示；非 Git / 未安装 git 时禁用并说明原因 |
| 19 | 只读命令 status/log/branch/remote/tag/diff --stat | 输出、退出码、耗时正确；命令预览与实际 argv 一致 |
| 20 | 参数校验 | 必填缺失、int 越界、branch 首字符 `-`、path 含 `..` 均被前端拦截；绕过前端直接 POST 仍被服务端 400/403 拒绝 |
| 21 | 正常确认命令（commit/pull/switch/merge） | 弹窗展示命令预览；取消不发请求；确认后执行并按需刷新 |
| 22 | 危险命令（reset --hard / clean -fd / restore / branch -d） | 红色强确认；目标名不匹配或未勾选时执行按钮禁用；服务端缺 `ack:"strong"` 返回 400 |
| 23 | 并发执行 | 写命令执行中再点其它写命令被禁用；另一客户端并发调用返回 409 并提示 |
| 24 | 命令执行后 | `mutates && exit_code==0` → 状态栏/树/当前预览刷新；非 0 / 超时只刷新状态且 stderr 可见 |
| 25 | 长输出与超时 | 输出截断提示；网络命令超时显示橙色「超时」与耗时；不出现无限 spinner |
| 26 | 收藏 / 搜索 / 历史 | 收藏置顶；搜索中/英/id；历史点击回填不自动执行；`localStorage` 中看不到完整 commit message |
| 27 | 取消暂存全部 | `add_all` 后 `unstage_all` 能恢复未暂存；无 HEAD 的新仓库也能用（`git reset -- .`） |
| 28 | 恶意内容渲染 | 文件名/文件内容/diff/命令输出含 `<script>` 或 `<img onerror=…>` 时按纯文本显示，不执行、不破坏 DOM |
| 29 | diff 解析边界 | 内容行含 `-- foo` / `++ bar`、rename/mode 变更、`\ No newline` 时行数与高亮正确，不把内容误判为文件头 |
| 30 | 代理与凭据 | 服务端配置 Agent 代理后，`fetch/pull/push` 按代理出网；无凭据时快速失败并在 stderr 给出可读原因，不无限等待 |

---

## 11. 文档同步清单

| 文档 | 更新内容 |
| --- | --- |
| `docs/server-api.md` | 新章节（6 个端点 + 错误码 + capability）；命令目录字段与附录 B.4 逐个对应；目录与端点总表 |
| `desktop/doc/server-api.md` | 与根文档保持一致（硬规则：两份同步） |
| `desktop/doc/frontend-architecture.md` | 底部 TAB 改为 4 项；新增 `projects` 视图说明（含 Git 命令面板与执行生命周期）；补充「项目页刷新策略与 workspace 存活依赖 SSE」 |
| `desktop/AGENTS.md` | 「方案与实施记录」登记（本次已加） |
| 根 `AGENTS.md` | 根文档索引登记本文档（本次已完成） |
| `desktop/doc/conventions.md` | 若最终引入新的调试日志标记（建议 `FS:` / `GIT:`），在标记列表补充 |

---

## 12. 需审核的决策点

> 请逐条给结论；未确认项按「推荐」执行。

| # | 问题 | 推荐 | 备选 |
| --- | --- | --- | --- |
| Q1 | 是否同意在服务端 `internal/` 新增 4 个只读查询接口 + 命令目录/受控执行接口与 3 个 capability？ | **同意**（否则无法实现远程文件浏览与 Git 命令面板） | 只做本地模式（与远程部署冲突，不推荐） |
| Q2 | 项目列表是否包含「服务端已有 workspace」（不只是工作目录）？ | **包含**（默认工作区/其它客户端建的 workspace 也能浏览） | 只列工作目录（重启后/默认工作区缺失） |
| Q3 | Agent 运行中是否允许进入项目管理？ | **P0 沿用拦截**（行为一致、零风险）；P1 评估放行只读页（Agent 返回时已有 `reconcileSendingState` 对账） | P0 直接放行（需补回归：run 期间切页、返回后状态） |
| Q4 | 选中项目时统一调用 `create_workspace`（幂等）是否可接受？副作用：首次选中会在服务端创建一个 workspace（带 DB/事件），并保持 SSE 直到应用退出 | **接受**（与 Agent 切换工作目录一致；已有会话即时复用） | 只对「无 wsId」的项目调用（来自其它客户端的 workspace 可能无本地 SSE，被回收后 404） |
| Q5 | 预览是否只支持文本？（不引入图片/PDF/语法高亮） | **是**（P0 文本；P2 再评估图片/PDF） | P0 加图片（需要 base64 接口与缓存，工作量翻倍） |
| Q6 | 刷新间隔 15s（git status）+ 事件提示是否可接受？ | **接受**；P2 若需要再上服务端 watcher | 5s（大仓库开销高）；不轮询（数据陈旧） |
| Q7 | 限额：单目录 2000 条 / 文件 1 MiB / diff 2 MiB / status 5000 条 | **接受**（与现有 `fs/list` 同口径） | 调大（IPC/内存风险） |
| Q8 | 删除的文件是否在树中显示为虚拟节点（删除线 + D）？ | **是**（VS Code 行为，便于发现删除） | 只在差异/统计中出现（树上看不到） |
| Q9 | 目录是否显示聚合状态圆点？ | **是**（否则折叠目录完全看不出里面有改动） | 目录名整体染色（视觉噪点多） |
| Q10 | 「命令管理」的范围：只做内置目录的收藏/搜索/历史，还是允许用户自定义命令？ | **P0 内置目录 + 收藏/搜索/历史（localStorage）**；P1 自定义命令用受限模板（只允许目录内的子命令 + 固定 flag 集合 + 同套参数校验），服务端存储、单独审核 | P0 直接开放自定义命令行（等价开放任意 git/远程 shell，不建议）；完全不做管理（只能执行固定列表） |
| Q11 | 执行中的命令是否需要「取消」？ | **P0 不提供**，靠服务端超时（`≤150s`）与 UI 等待提示；P1 若需要长任务再加专用 Rust 命令（可 abort） | P0 就加可取消命令（改动 Rust 链路，排期 +0.5d） |
| Q12 | 危险命令集合是否同意？ | **P0 提供 `reset --hard` / `clean -fd` / `branch -d` / `restore`（强确认）；不提供 force push / rebase / cherry-pick** | 全量开放（误操作面大）；完全不做写操作（功能价值低） |
| Q13 | 是否允许 `commit --no-verify` 跳过 hooks？ | **P0 不提供**；hooks 照常执行，超时兜底；P2 再评估带二次确认的跳过开关 | P0 就提供（可能绕过仓库质量门禁） |

---

## 13. 实施阶段与排期

> 排期为单人估算，含自测；不含审核等待。

| 阶段 | 内容 | 产出 | 估算 |
| --- | --- | --- | --- |
| S0 | 本文档审核；确认 §12 全部结论；接口字段冻结 | 审核意见 | 0.5d |
| S1 | 服务端：`workspace_files.go` + proto + capability + 路由 + 单测 | 目录/内容接口可用 | 1.5d |
| S2 | 服务端：`workspace_git.go` + 解析 + 子目录前缀 + 单测 | status/diff 接口可用 | 1.5d |
| S2b | 服务端：`backend/git_commands.go` 命令目录 + 参数校验 + 执行器 + 互斥 + 单测 | 命令目录/执行接口可用 | 1.5d |
| S3 | 桌面端：壳层 TAB/路由 + 项目列表 + 文件树 + 预览 | 可浏览、可看文件 | 2d |
| S4 | 桌面端：Git 颜色/徽标/目录聚合 + 差异渲染 + 状态栏 | AC5–AC8 | 1.5d |
| S4b | 桌面端：Git 命令面板（目录/表单/预览/确认/输出/历史/刷新联动） | AC12–AC15 | 1.5d |
| S5 | 刷新矩阵、SSE 联动、错误/空态、i18n、主题、文档同步、`pnpm typecheck`、联调 | 可提测 | 1d |
| S6（P1） | 「添加项目」按钮（抽取共享目录浏览弹窗）、隐藏忽略文件开关、键盘导航、localStorage 记忆完善 | 体验增强 | 1d |
| S7（P2） | 图片预览、字符级 diff、快速打开（文件搜索）、大目录虚拟滚动、服务端 status 缓存、fs watcher 评估、hook 孙进程终止/可取消命令、命令流式输出、自定义命令受限模板、非激活 workspace 会话回收 | 视需求 | — |

实施顺序建议：**S1 → S2 → S2b 先行并用 curl/Swagger 验证，再写前端**；避免前端等接口时反复改协议。命令面板（S4b）在 S4 的刷新矩阵之上开发，复用同一套刷新与错误映射。

---

## 附录 A：接口 JSON 示例

### A.1 目录列表

```http
GET /v1/workspaces/3f1c.../files?path=src%2Fviews
Authorization: Bearer <token>
```

```json
{
  "path": "src/views",
  "entries": [
    { "name": "agent", "path": "src/views/agent", "is_dir": true, "size": 0, "mtime": 1726300000, "symlink": false, "external": false, "hidden": false },
    { "name": "projects", "path": "src/views/projects", "is_dir": true, "size": 0, "mtime": 1726300000, "symlink": false, "external": false, "hidden": false },
    { "name": "agent.js", "path": "src/views/agent.js", "is_dir": false, "size": 23456, "mtime": 1726300000, "symlink": false, "external": false, "hidden": false },
    { "name": "projects.js", "path": "src/views/projects.js", "is_dir": false, "size": 1200, "mtime": 1726300000, "symlink": false, "external": false, "hidden": false }
  ],
  "truncated": false
}
```

### A.2 文件内容（截断）

```json
{
  "path": "logs/huge.txt",
  "size": 9999999,
  "mtime": 1726300000,
  "binary": false,
  "encoding": "utf-8",
  "truncated": true,
  "line_count": 20000,
  "content": "...前 1 MiB..."
}
```

### A.3 Git 状态（含各种状态）

```json
{
  "exists": true,
  "is_repo": true,
  "git_installed": true,
  "branch": "main",
  "detached": false,
  "head": "3f9c1ab",
  "ahead": 2,
  "behind": 0,
  "entries": [
    { "path": "README.md", "orig_path": "", "index": "M", "worktree": " ", "untracked": false, "ignored": false },
    { "path": "src/a.js", "orig_path": "", "index": " ", "worktree": "M", "untracked": false, "ignored": false },
    { "path": "src/b.js", "orig_path": "", "index": "M", "worktree": "M", "untracked": false, "ignored": false },
    { "path": "src/new.js", "orig_path": "", "index": "?", "worktree": "?", "untracked": true, "ignored": false },
    { "path": "src/gone.js", "orig_path": "", "index": " ", "worktree": "D", "untracked": false, "ignored": false },
    { "path": "src/renamed.js", "orig_path": "src/old.js", "index": "R", "worktree": " ", "untracked": false, "ignored": false }
  ],
  "truncated": false
}
```

### A.4 Git 差异（工作区）

```json
{
  "path": "src/a.js",
  "staged": false,
  "untracked": false,
  "binary": false,
  "truncated": false,
  "diff": "diff --git a/src/a.js b/src/a.js\nindex 1111111..2222222 100644\n--- a/src/a.js\n+++ b/src/a.js\n@@ -1,3 +1,4 @@\n const a = 1;\n+const b = 2;\n \n module.exports = { a };\n"
}
```

### A.5 未跟踪文件

```json
{ "path": "src/new.js", "staged": false, "untracked": true, "binary": false, "truncated": false, "diff": "" }
```

### A.6 Git 命令目录（节选）

```json
{
  "commands": [
    { "id": "status", "group": "read", "risk": "read", "confirm": "none", "network": false, "mutates": false, "timeout_sec": 15, "preview": "git status --short --branch", "params": [] },
    { "id": "pull", "group": "sync", "risk": "write", "confirm": "normal", "network": true, "mutates": true, "timeout_sec": 120, "preview": "git pull --ff-only", "params": [] },
    { "id": "commit", "group": "change", "risk": "write", "confirm": "normal", "network": false, "mutates": true, "timeout_sec": 60, "preview": "git commit -m {message}", "params": [{ "name": "message", "type": "text", "required": true, "max_len": 2000 }] },
    { "id": "reset_hard", "group": "danger", "risk": "danger", "confirm": "strong", "network": false, "mutates": true, "timeout_sec": 30, "preview": "git reset --hard {rev}", "params": [{ "name": "rev", "type": "rev", "required": true, "default": "HEAD" }] }
  ]
}
```

### A.7 执行结果（成功 / git 非 0 / 超时）

成功：

```json
{ "id": "add_all", "display": "git add -A -- .", "exit_code": 0, "stdout": "", "stderr": "", "duration_ms": 35, "timed_out": false, "truncated": false }
```

git 非 0（HTTP 仍是 200）：

```json
{ "id": "pull", "display": "git pull --ff-only", "exit_code": 1, "stdout": "Already up to date.\n", "stderr": "fatal: Not possible to fast-forward, aborting.\n", "duration_ms": 1204, "timed_out": false, "truncated": false }
```

超时：

```json
{ "id": "fetch", "display": "git fetch --all --prune", "exit_code": -1, "stdout": "", "stderr": "命令超时（120s）\n", "duration_ms": 120000, "timed_out": true, "truncated": false }
```

---

## 附录 B：Git 输出样例与解析规则

### B.1 porcelain v1 `-z`（实测）

在仓库子目录 `sub/` 执行：

```
R  sub/bb.txt\0sub/b.txt\0
 M sub/deep/a.txt\0
?? sub/c.txt\0
```

要点：

- 路径相对**仓库根**，需按 `--show-prefix`（`sub/`）裁剪；
- `-z` 下非 ASCII/空格不做引号转义；
- `R`/`C` 条目跟随一个旧路径字段；
- 只有 `Y`（第二列）非空表示工作区有改动，`X`（第一列）非空表示索引有改动。

### B.2 子目录 diff（实测）

从 `sub/` 执行 `git diff --relative -- deep/a.txt`：

```
diff --git a/deep/a.txt b/deep/a.txt
index 7898192..204dd92 100644
--- a/deep/a.txt
+++ b/deep/a.txt
@@ -1 +1,2 @@
 a
+aa
```

要点：`--relative` 输出的路径与调用路径都相对当前目录；同一命令传 `sub/deep/a.txt` 会得到空 diff（路径被拼成 `sub/sub/...`）。

### B.3 状态 → 徽标映射伪代码

```text
if X == "?" and Y == "?"        -> untracked (U, green)
else if X == "U" or Y == "U"
     or (X == "A" and Y == "A")
     or (X == "D" and Y == "D") -> conflict  (C, purple-red, bold)
else if X == "D" or Y == "D"    -> deleted   (D, red, strikethrough)
else if X == "R"                -> renamed   (R, blue)
else if X == "C"                -> added     (A, green)
else if X == "A"                -> added     (A, green)
else                            -> modified  (M, yellow)
hasStaged = X not in {" ", "?", "!"}
```

### B.4 内置命令目录（契约表）

> 桌面端 i18n 按 `id` 取标签；服务端只认 id + 参数。新增/删除命令必须同时改本表、`internal/backend/git_commands.go`、桌面端 i18n 与 §4.6 示例。

| id | group | 标签（zh / en） | argv（`cmd.Dir=workspace`） | 参数 | risk | confirm | network | mutates | 超时 |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| `status` | read | 状态 / Status | `git status --short --branch` | — | read | none | false | false | 15s |
| `log` | read | 提交日志 / Log | `git log --oneline --graph --decorate -n {limit}` | `limit` int 1..200=20 | read | none | false | false | 20s |
| `show_head` | read | 最新提交 / Last commit | `git show --stat --oneline HEAD` | — | read | none | false | false | 20s |
| `branch_list` | read | 分支列表 / Branches | `git branch -a -vv` | — | read | none | false | false | 15s |
| `remote_list` | read | 远程仓库 / Remotes | `git remote -v` | — | read | none | false | false | 15s |
| `tag_list` | read | 标签列表 / Tags | `git tag --list --sort=-creatordate` | — | read | none | false | false | 15s |
| `diff_stat` | read | 变更统计 / Diff stat | `git diff --stat`（+`--cached`） | `staged` bool=false | read | none | false | false | 15s |
| `stash_list` | read | 暂存列表 / Stash list | `git stash list` | — | read | none | false | false | 15s |
| `fetch` | sync | 拉取引用 / Fetch | `git fetch --all --prune` | — | write | normal | true | true | 120s |
| `pull` | sync | 拉取（仅快进）/ Pull (ff-only) | `git pull --ff-only` | — | write | normal | true | true | 120s |
| `push` | sync | 推送 / Push | `git push` | — | write | normal | true | true | 120s |
| `add_all` | change | 暂存全部 / Stage all | `git add -A -- .` | — | write | none | false | true | 30s |
| `add_file` | change | 暂存文件 / Stage file | `git add -- {path}` | `path` path req | write | none | false | true | 30s |
| `unstage_file` | change | 取消暂存文件 / Unstage file | `git reset -- {path}` | `path` path req | write | none | false | true | 30s |
| `unstage_all` | change | 取消暂存全部 / Unstage all | `git reset -- .` | — | write | none | false | true | 30s |
| `commit` | change | 提交已暂存 / Commit staged | `git commit -m {message}` | `message` text req ≤2000 | write | normal | false | true | 60s |
| `stash_push` | change | 暂存工作区 / Stash push | `git stash push -m {message} -- .`（无 message 时去掉 `-m`） | `message` text opt ≤200 | write | normal | false | true | 30s |
| `stash_pop` | change | 弹出最近暂存 / Stash pop | `git stash pop` | — | write | normal | false | true | 30s |
| `switch_branch` | change | 切换分支 / Switch branch | `git switch {branch}` | `branch` branch req | write | normal | false | true | 30s |
| `branch_create` | change | 新建并切换分支 / New branch | `git switch -c {branch}` | `branch` branch req | write | normal | false | true | 30s |
| `merge` | change | 合并分支 / Merge | `git merge --no-edit {branch}` | `branch` branch req | write | normal | false | true | 60s |
| `restore_file` | danger | 丢弃文件改动 / Discard changes | `git restore --worktree -- {path}` | `path` path req | danger | strong | false | true | 30s |
| `branch_delete` | danger | 删除分支 / Delete branch | `git branch -d {branch}` | `branch` branch req | danger | strong | false | true | 30s |
| `reset_soft` | danger | 软重置 / Soft reset | `git reset --soft {rev}` | `rev` rev req | write | normal | false | true | 30s |
| `reset_hard` | danger | 硬重置 / Hard reset | `git reset --hard {rev}` | `rev` rev req=HEAD | danger | strong | false | true | 30s |
| `clean_dry_run` | danger | 预览清理 / Clean dry-run | `git clean -nd` | — | read | none | false | false | 60s |
| `clean_force` | danger | 删除未跟踪文件 / Clean | `git clean -fd` | — | danger | strong | false | true | 60s |

**明确不提供（P1/P2 再评审）**：`push --force*`、`push --delete`、`rebase`、`cherry-pick`、`submodule`、`config`、`filter-branch`、`commit --no-verify`、`gc --prune`、`reflog expire`。

**作用域约定**：所有命令 `cmd.Dir = workspace`。`add_all` 用 `git add -A -- .`、`unstage_all` 用 `git reset -- .`、`stash_push` 用 `git stash push -- .`，只作用于 workspace 子树——已实测：在仓库子目录直接 `git add -A` 会暂存**整个仓库**，加 `-- .` 才是项目范围；`git restore --staged` 在无 HEAD 的新仓库会失败，`git reset -- .` 两者都能用。`clean` 只清理 workspace 子树（与 cwd 一致）。`commit` 仍按 Git 语义提交**整个索引**；若索引里有 workspace 外的已暂存文件会一并提交，UI 在详情区提示「提交索引中的全部已暂存改动」。其余命令（fetch/pull/push/switch/merge/reset/branch）是仓库级语义，标注在详情区帮助文本中。

**帮助文案要点（写入 `COMMAND_META` 描述，避免只有标签没有风险说明）**：

| id | 描述要点 |
| --- | --- |
| `commit` | 提交索引中的全部已暂存改动；工作区未暂存内容不会被提交 |
| `pull` | 只做快进；本地与远端分叉时失败，不会自动 merge |
| `push` | 推送当前分支；无上游分支时失败并提示设置 upstream |
| `stash_push` | 不含未跟踪文件（未加 `-u`） |
| `restore_file` | 丢弃指定路径的未提交修改，不可恢复 |
| `reset_soft` / `reset_hard` | 移动 HEAD；hard 会丢弃工作区改动；均影响整个仓库 |
| `clean_force` | 删除未跟踪文件/目录；保留被 `.gitignore` 忽略的内容 |
| `branch_delete` | 只删除已合并分支（`-d`），未合并会被 git 拒绝 |
| `merge` | 冲突会留在工作区，需手工解决；P0 不提供 `merge --abort` |
| `fetch` | 只更新远端引用，不改工作区 |

---

## 附录 C：新增 i18n 文案

> 加入 `desktop/src/i18n.js`，建议单独一段 `// ===== projects.js =====`。key 为中文原文，value 为英文。

| 中文（key） | English |
| --- | --- |
| 项目管理 | Projects |
| 项目 | Projects |
| 文件 | Files |
| 工作目录 | Work folders |
| 服务端工作区 | Server workspaces |
| 加载项目 | Load project |
| 正在加载项目... | Loading project... |
| 加载项目失败:  | Failed to load project:  |
| 还没有加载项目 | No projects loaded yet |
| 请先在 Agent 页的工作目录下拉中添加项目目录 | Add a project folder from the work folder menu on the Agent page first |
| 服务端版本过低，请升级服务端后使用项目管理 | The server is too old for Projects. Upgrade the server and retry. |
| 未连接服务端 | Not connected to the server |
| 去设置连接服务端 | Open settings to connect |
| 目录为空 | Folder is empty |
| 无法读取该目录 | Cannot read this folder |
| 文件过大，仅显示前 {n} MB | File is large; showing the first {n} MB |
| 二进制文件，无法预览 | Binary file; preview is unavailable |
| 文件为空 | File is empty |
| 二进制文件，无法显示差异 | Binary file; diff is unavailable |
| 工作区无差异 | No working tree changes |
| 暂存区无差异 | No staged changes |
| 未跟踪文件：显示完整内容 | Untracked file: showing full content |
| 差异过大，仅显示前 2 MB | Diff is large; showing the first 2 MB |
| 非 Git 仓库 | Not a Git repository |
| 服务端未安装 git | Git is not installed on the server |
| 状态已截断 | Status list truncated |
| 文件已变化，点击刷新 | Files changed. Click to refresh |
| 最近刷新  | Last refreshed  |
| 已修改 | Modified |
| 未跟踪 | Untracked |
| 新增 | Added |
| 已删除 | Deleted |
| 已重命名 | Renamed |
| 冲突 | Conflict |
| 收起 | Collapse |
| 展开 | Expand |
| 复制路径 | Copy path |
| 已复制 | Copied |
| 工作区 | Working tree |
| 暂存 | Staged |
| 预览 | Preview |
| 差异 | Diff |
| 刷新 | Refresh |
| 路径不在当前项目内 | Path is outside the current project |
| 链接指向项目外 | This link points outside the project |
| Git 命令 | Git commands |
| 查看 | View |
| 同步 | Sync |
| 变更 | Changes |
| 危险操作 | Dangerous |
| 搜索命令... | Search commands... |
| 收藏 | Favorite |
| 取消收藏 | Unfavorite |
| 最近执行 | Recent runs |
| 执行 | Run |
| 执行中... | Running... |
| 命令预览 | Command preview |
| 输出 | Output |
| 退出码 | Exit code |
| 耗时 | Duration |
| 复制输出 | Copy output |
| 清空输出 | Clear output |
| 无输出 | No output |
| 输出已截断（仅显示前 {n} KiB） | Output truncated (first {n} KiB shown) |
| 命令超时（{n}s） | Command timed out ({n}s) |
| 需要网络与凭据 | Requires network and credentials |
| 非 Git 仓库，无法执行 | Not a Git repository |
| 服务端不支持 Git 命令面板，请升级 | This server does not support the Git command panel. Upgrade it. |
| 有命令正在执行 | Another command is running |
| 参数错误 | Invalid parameters |
| 工作区失效，请重新加载项目 | Workspace is gone. Reload the project. |
| 服务端执行失败 | Server failed to run the command |
| 我已知晓该操作可能丢失未提交的改动，且不受 Agent 撤销保护 | I understand this may discard uncommitted changes and is not covered by Agent undo |
| 输入 {name} 以确认 | Type {name} to confirm |
| 目标不匹配 | Target does not match |
| 该操作不可恢复 | This action cannot be undone |
| 填入当前选中文件 | Fill with selected file |
| 状态 | Status |
| 提交日志 | Log |
| 最新提交 | Last commit |
| 分支列表 | Branches |
| 远程仓库 | Remotes |
| 标签列表 | Tags |
| 变更统计 | Diff stat |
| 暂存列表 | Stash list |
| 拉取引用 | Fetch |
| 拉取（仅快进） | Pull (ff-only) |
| 推送 | Push |
| 暂存全部 | Stage all |
| 暂存文件 | Stage file |
| 取消暂存文件 | Unstage file |
| 取消暂存全部 | Unstage all |
| 提交已暂存 | Commit staged |
| 暂存工作区 | Stash push |
| 弹出最近暂存 | Stash pop |
| 切换分支 | Switch branch |
| 新建并切换分支 | New branch |
| 合并分支 | Merge |
| 丢弃文件改动 | Discard changes |
| 删除分支 | Delete branch |
| 软重置 | Soft reset |
| 硬重置 | Hard reset |
| 预览清理 | Clean dry-run |
| 删除未跟踪文件 | Clean |

> 注意：`{n}` 用 `tV()`；其余直接 `_t()`。上表只列新增 key，已有 key（如「刷新」「关闭」）先查 `i18n.js`，避免重复定义。附录 B.4 的「帮助文案要点」同样按中文原文加入词典（英文值实施时补齐），命令面板描述统一走 `_t()`。

---

## 附录 D：参考代码位置（实现时按符号搜索）

| 用途 | 参考 |
| --- | --- |
| 目录列举/排序/上限 | `internal/server/fs.go` `fsEntry`、`handleGetFSList` |
| 路径包含性判断 | `internal/server/fs.go` `pathWithinRoot`、`resolveAllowedPath`（仅参考语义，不复用范围） |
| git 探针超时与「未安装/非仓库」区分 | `internal/backend/git.go` `GitInfo`、`gitProbeTimeout` |
| 二进制判定口径 | `internal/agent/tools/view.go` 的 `utf8.ValidString` 检查 |
| 忽略规则（P1） | `internal/fsext/fileutil.go` `commonIgnoredDirs`、`FastGlobWalker.ShouldSkip/ShouldSkipDir` |
| 目录树渲染/截断 | `internal/fsext/ls.go` `ListDirectory` |
| 视图模板与生命周期 | `desktop/src/views/skills.js`、`desktop/src/views/settings.js` |
| HTTP 代理与错误格式 | `desktop/src/views/agent/api.js`、`desktop/src-tauri/src/pages/agent.rs` `agent_http_request` |
| SSE 事件消费 | `desktop/src/views/agent/sse.js` |
| 工作目录与 workspace 创建 | `desktop/src/views/agent/workspace.js`、`desktop/src-tauri/src/pages/agent.rs` `get_workdirs`/`create_workspace` |
| Git 命令分级思路 | `internal/agent/tools/safe.go` `gitReadOnlySubcommands`（**只参考分级**，不复用实现） |
| Git 执行/超时/取消写法 | `internal/backend/git.go` `GitInfo`（`exec.CommandContext` + 超时） |
| 会话 shell（反例参考） | `internal/backend/agent.go` `RunShellCommand`、`internal/server/proto.go` `handlePostWorkspaceAgentSessionShell` |
| 命令目录/执行器（新增） | `internal/backend/git_commands.go`、`internal/server/workspace_git.go`、`internal/proto/git_commands.go` |
| 版本 capability | `internal/backend/backend.go` `VersionInfo()`（`settings_v1` 等先例） |
| 服务端测试脚手架 | `internal/server/e2e_test.go` `e2eHarness`、`internal/server/multiclient_test.go` |
