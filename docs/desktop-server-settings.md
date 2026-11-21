# 桌面端纯 UI 化：配置全部落到服务端（含网络代理）

> 状态：**设计稿 v0.1（待审核）** — 未开始实现；本文只描述目标架构、接口契约、改造清单与阶段计划
>
> 范围：`desktop/` 桌面端与 `internal/server`、`internal/config`、`internal/backend` 之间的「配置写入权」归属问题。目标是让桌面端只做 UI 与传输，所有影响 Agent 行为的配置由服务端落盘、由服务端生效；**不再由桌面端写本机 `tigerAgent.json`**
>
> 相关源码（服务端）：`internal/server/server.go`、`internal/server/proto.go`、`internal/server/config.go`、`internal/backend/config.go`、`internal/config/store.go`、`internal/config/load.go`、`internal/httpproxy/proxy.go`、`internal/proto/version.go`
>
> 相关源码（桌面端）：`desktop/src-tauri/src/pages/agent.rs`、`pages/settings.rs`、`pages/skills.rs`、`common/types.rs`、`common/server_mode.rs`、`desktop/src/views/settings.js`、`desktop/src/views/agent/{api,settings_dialog,mcp_dialog,model,workspace,sse}.js`
>
> 关联文档：`docs/server-api.md`、`docs/tcp-tls-ecdsa.md`（§11 远程能力边界）、`desktop/doc/agent-server.md`（网络代理链路）、`desktop/doc/agent-settings.md`、`desktop/doc/rust-backend.md`
>
> **变更记录**
>
> - v0.1：首版设计稿。给出「桌面端纯 UI、配置落服务端」的完整方案：缺口盘点、服务端新接口（`GET/POST /v1/settings`、代理探测、目录浏览、技能安装）、代理专项（P0 最小闭环）、桌面端逐文件改造清单、安全前提（键白名单 + 脱敏）、迁移策略与分阶段验收标准。起因：远程部署下「设置 → 网络代理」静默失效（见 §1）。
> - v0.2：按评审意见调整「首页硬件信息」归属——由桌面端本机采集（`get_system_info` + hwinfo 插件兜底）改为读取**服务端**硬件信息，新增 `GET /v1/system/info`（§6.8），并明确桌面端删除 hwinfo 对本机数值的覆盖，避免本机/服务端数据混用。
> - v0.3：**按本文开发（第一轮）**。已落地：P0 代理改走服务端、P1 `GET/POST /v1/settings` + `GET /v1/system/info` + `capabilities`、P2 键白名单与 provider/MCP CRUD 服务端化、P3 的 `/v1/fs/*`、`work_directories`、技能安装/卸载/扫描服务端化、首次连接迁移向导（设置页）。未落地：P4 的 Rust 旧写盘代码删除（`update_agent_config` 保留给迁移标记与损坏恢复，其余旧 helper 只剩单测引用，`cargo` 有 `never used` 告警）。另外三处与设计稿的偏差：`fs.allowed_roots` 未做成可配置项，固定为「用户主目录 + 服务端工作目录 + 已配置工作目录」；`Settings` 中的服务端字段仍保留在 `config.json` 作为展示缓存；`GET /v1/config` 未加 `?redact=1`。

---

## 实施状态（v0.3）

| 项 | 状态 | 落点 |
| --- | --- | --- |
| 代理改走服务端、错误回传 UI | ✅ | `desktop/src/views/settings.js`、`pages/agent.rs` `send_server_settings`/`apply_server_settings` |
| vision / `bash_allow_all` / `project_memory_sync` 走服务端 | ✅ | `pages/settings.rs` → `push_agent_settings`（分三次 `POST /v1/settings`：服务端对 vision 做 `supports_images` 校验并整批拒绝，合成一个 patch 会让代理/工具开关随 vision 校验失败一起丢失） |
| `GET/POST /v1/settings`（脱敏 + 校验 + 单次落盘/reload） | ✅ | `internal/server/settings.go`、`internal/backend/settings.go` |
| `POST /v1/settings/proxy/test` | ✅ | `internal/httpproxy.Probe`、`backend.ProbeProxy` |
| `GET /v1/system/info`（服务端硬件信息） | ✅ | `internal/sysinfo/`、`internal/server/settings.go`、`desktop/src-tauri/src/pages/index.rs` |
| 首页硬件栏去本机 hwinfo、标注「服务端」 | ✅ | `desktop/src/index.html` |
| provider / MCP CRUD 服务端化（key 留空保留原值） | ✅ | `pages/agent.rs`、`settings_dialog.js`、`backend/settings.go mergeProvider/mergeMCPConfig` |
| 键白名单（拒绝 `hooks.*` / `data_directory` 等） | ✅ | `internal/backend/config_keys.go` |
| 工作目录服务端化 + 目录浏览/校验 | ✅ | `internal/server/fs.go`、`backend/settings.go normalizeWorkDirectories`、`pages/agent.rs` |
| 技能安装/卸载服务端化 | ✅ | `internal/skills/install.go`、`internal/backend/skills_install.go`、`internal/server/skills_install.go`、`desktop/src-tauri/src/pages/skills.rs` |
| 首次连接迁移向导 | ✅ | `agent.rs local_agent_config_diff/import_local_agent_config`、`settings.js`「旧配置迁移」卡片 |
| 删除 Rust 旧写盘代码 | ⚠️ 部分 | `update_agent_config` 仍用于迁移标记与损坏恢复；旧 helper（`write_agent_vision_model`、MCP core、provider prune 等）只剩单测引用 |

---

## 目录

- [1. 背景与问题](#1-背景与问题)
- [2. 目标与非目标](#2-目标与非目标)
- [3. 现状盘点：配置到底写在哪](#3-现状盘点配置到底写在哪)
- [4. 目标架构](#4-目标架构)
- [5. 边界划分：什么留在桌面端](#5-边界划分什么留在桌面端)
- [6. 服务端接口设计](#6-服务端接口设计)
- [7. 网络代理专项（P0 最小闭环）](#7-网络代理专项p0-最小闭环)
- [8. 桌面端改造清单](#8-桌面端改造清单)
- [9. 安全设计](#9-安全设计)
- [10. 迁移与兼容](#10-迁移与兼容)
- [11. 分阶段计划与验收标准](#11-分阶段计划与验收标准)
- [12. 测试计划](#12-测试计划)
- [13. 风险与待审核决策点](#13-风险与待审核决策点)
- [附录 A：涉及符号索引](#附录-a涉及符号索引)

---

## 1. 背景与问题

桌面端已经删除本地 sidecar，只剩 TCP + TLS 连接用户自行启动的服务端（`desktop/src-tauri/src/common/server_mode.rs`）。但**配置写入链路仍停留在「桌面端写本机文件 → 请求服务端重载」**，只有配置和服务端在同一台机器上时才能蒙对。

以「设置 → 网络代理」为例，完整证据链：

1. 前端 `desktop/src/views/settings.js` 的 `saveProxy()` → `save_settings`（`desktop/src-tauri/src/pages/settings.rs:12`）。
2. Rust `settings.rs:37` 调 `agent.rs:817 sync_agent_proxy` → `write_agent_proxy`（`agent.rs:844`）把 `agent_proxy` 写进**桌面本机**的 `tigerAgent.json`（路径见 `agent.rs:67 agent_config_dir()`）。
3. 随后 `agent.rs:705 request_server_config_reload` → `agent.rs:637 post_config_reload` 往服务端 `POST /v1/workspaces/{id}/config/set` 写一个无害标量，触发服务端 `ReloadFromDisk`（`internal/config/store.go:703`）。
4. 服务端只从**自己机器上的**配置文件重载，那里没有 `agent_proxy`，于是 `httpproxy.Set(false, "")`（`internal/config/store.go:102-107`），代理全程未启用。
5. 整条链路失败全部静默（「失败只是回到直连」），用户界面上显示「已保存」。

服务端侧的代理实现本身是完好的：`internal/httpproxy/proxy.go:50` 的 `ProxyFunc()` 作为 `Transport.Proxy` 回调每次请求实时读取；`internal/llm/client.go:138`（LLM）与 `internal/agent/tools/fetch_helpers.go:45`（fetch/download 等网络工具）都挂了该回调。**问题不在能力，在写入方。**

同类问题不止代理。`agent.rs` 中所有 `sync_*` 与 provider/MCP CRUD 都写本机文件，见 §3。

---

## 2. 目标与非目标

**目标**

- 桌面端 = UI + 传输。所有影响 Agent 行为的配置（代理、模型、provider、MCP、工具开关、工作目录、技能）**由服务端落盘并在服务端生效**。
- 配置读写都走 API：新增脱敏读取视图与带校验的写入接口；写入后**服务端**决定何时 reload、是否生效。
- 消除「同机双写同一配置文件」的历史包袱（桌面写 `~/.config/...`、服务端写 `%LOCALAPPDATA%/...`，靠加载期合并，已经导致过 provider 数组重复、配置被清空等事故）。
- 代理在远程部署下可用，并且 UI 能验证「服务端到代理」的连通性。
- 首页硬件信息展示**服务端**规格（CPU / 内存 / GPU / OS），由服务端接口提供，桌面端不再把本机数据混进去。

**非目标**

- 不改 TUI / CLI 的配置行为（它们本来就在服务端机器上跑）。
- 不做多租户 / 多用户配置隔离（仍是「一台服务端 = 一个配置域 + 一个 Bearer token」）。
- 不把桌面端 UI 偏好（主题、语言、更新、连接信息）搬到服务端。
- 不引入新的前端框架或状态库。

---

## 3. 现状盘点：配置到底写在哪

### 3.1 已走服务端 API 的能力

| 能力 | 位置 |
| --- | --- |
| 模型切换 | `POST /v1/workspaces/{id}/config/model`（`desktop/src/views/agent/model.js:60`） |
| provider key | `POST /v1/workspaces/{id}/config/provider-key` |
| 自动压缩开关 | `POST /v1/workspaces/{id}/config/compact`（`workspace.js:21`） |
| provider 内存同步 / 删除 | `config/set`、`config/remove`（`settings_dialog.js:476`、`:334`、`:426`、`model.js:144`） |
| MCP 重载触发 | `config/set` 写无害标量（`mcp_dialog.js:152`） |
| 会话 / 事件 / MCP 状态 / 技能读取 | 其余 `/v1/workspaces/{id}/*` |

### 3.2 仍写桌面本机 `tigerAgent.json` 的能力（本次要迁移的）

| 能力 | 写入函数 | 前端调用点 |
| --- | --- | --- |
| 网络代理 | `agent.rs:817 sync_agent_proxy` → `:844 write_agent_proxy` | `settings.js:398 saveProxy` |
| 多模态模型 | `agent.rs:733 sync_agent_vision_model` → `:762` | `settings_dialog.js`（vision 下拉） |
| 开启所有工具（bash 白名单） | `agent.rs:866 sync_agent_allow_all_tools` → `:904` | `settings_dialog.js` |
| 压缩时提取记忆规则 | `agent.rs:914 sync_agent_project_memory` | `settings_dialog.js` |
| 云端 provider CRUD | `agent.rs:1062/1268/1282`（`update_agent_config:382`） | `settings_dialog.js` |
| MCP 服务 CRUD | `agent.rs:1536/1573/1604` | `mcp_dialog.js` |

写入底座：`agent.rs:382 update_agent_config`（进程内 Mutex + 跨进程 flock `agent.rs:216` + 临时文件 rename + 写前 `.bak` 备份 `agent.rs:348`）。

### 3.3 存在桌面端「本机」的能力

| 能力 | 现状 | 远程部署下的问题 |
| --- | --- | --- |
| 工作目录列表 | `Settings.agent_workdirs`（`common/types.rs:46`），`agent.rs:1776 load_workdirs` 读写本机 `config.json` | 路径按服务端视角解释（`agent.rs:2032` 注释），但列表、默认项、存在性校验全在本机；`validate_workdirs`（`agent.rs:1887`）校验的是桌面端磁盘 |
| 技能安装 / 卸载 | `pages/skills.rs:523 install_skill`、`:622 uninstall_skill`，安装到 `skills.rs:63 global_skills_dir()`（桌面本机） | 服务端看不到；且服务端 `/skills` 只提供读取与 reload |
| 首页硬件信息 | `pages/index.rs:71 get_system_info` 本机采集（`AppState.sys` + `platform::get_gpu_devices`），前端再用 hwinfo 插件补齐（`desktop/src/index.html:1274 enrichHardwareInfo`） | 展示的是**桌面端**规格：远程部署下用户看到的内存/显卡与服务端无关，据此判断「能不能跑某个模型」会直接判断错 |
| 服务端连接 / 主题 / 语言 / 更新 | `common/types.rs` `server`、`server_mode.rs`、`pages/index.rs` | 应当保留在桌面端 |

### 3.4 服务端已有的通用读写通道

- `GET /v1/config` → `internal/server/proto.go:100`，直接序列化 `config.Config`。**注意：会回传明文 `providers.*.api_key`（`internal/config/config.go:96`），不能给桌面端用。**
- `GET /v1/workspaces/{id}/config` → `proto.go:260` → `internal/backend/events.go:57`，同样是原始 `*config.Config`。
- `POST /v1/workspaces/{id}/config/set|remove` → `internal/server/config.go:22/51` → `internal/backend/config.go:41` → `internal/config/store.go:284 SetConfigField` → `:297 SetConfigFields` → `:317 writeConfigFields`（sjson 补丁 + 写前 `.bak` + 原子写）→ 自动 `ReloadFromDisk`（`:693`）。
- 变更通知：`internal/backend/config.go:20 publishConfigChanged` 向该 workspace 发布 SSE `config_changed`；桌面端 `desktop/src/views/agent/sse.js:631` 目前是空实现。

结论：**通道够用，缺的是「脱敏视图 + 写入白名单 + 服务端校验 + 本机专属操作的服务端化」。**

---

## 4. 目标架构

```
┌──────────────── 桌面端（纯 UI + 传输）────────────────┐
│ settings.js / settings_dialog.js / mcp_dialog.js     │
│   └─ api("GET|POST", "/v1/settings", …)              │
│   └─ api("POST", "/v1/workspaces/{id}/config/set")   │
│ Rust: agent_http_request（TLS 直连）                 │
│ 本地 config.json 仅剩：服务端连接串 / UI 偏好 │
│ 本地 tigerAgent.json：只读（迁移用），不再写          │
└──────────────────────┬───────────────────────────────┘
                       │ TCP + TLS 1.3（服务端指纹 pin + Bearer token）
┌──────────────────────▼───────────────────────────────┐
│ 服务端（唯一配置写入方）                              │
│  /v1/settings（脱敏读 / 校验写 / 代理探测）           │
│  /v1/fs/*（目录浏览、路径校验）                       │
│  /v1/skills/install|uninstall                         │
│  ConfigStore：writeConfigFields → ReloadFromDisk      │
│   ├─ providers / model / options / mcp → Agent 重建   │
│   └─ agent_proxy → httpproxy.Set（每次请求生效）      │
└──────────────────────────────────────────────────────┘
```

三条不变量（实现时必须成立）：

1. **单一写入者**：桌面端进程不再持有 `tigerAgent.json` 的写句柄；`flock` 只在服务端内部使用。
2. **写入即校验**：任何经 API 落盘的配置键都经过服务端白名单与类型/取值校验，非法值拒绝写入且**不破坏**原有配置。
3. **可观测**：写入返回「是否已生效」，前端不再出现「显示已保存但实际没生效」。

---

## 5. 边界划分：什么留在桌面端

| 项 | 归属 | 理由 |
| --- | --- | --- |
| 服务端连接串（地址 + SPKI pin + token） | 桌面本地 | 连接前提，服务端启动时打印（SNI 取连接串 host，不作为设置项；端口可省略，默认 443；反向代理终止 TLS 时按公共根证书校验代理证书） |
| 主题、语言、调试日志开关、更新检查 | 桌面本地 | 纯 UI 偏好，对 Agent 行为无影响 |
| 首页硬件信息（CPU / 内存 / GPU） | **服务端**（`GET /v1/system/info`），UI 标注「服务端」 | 用户据此判断模型能否跑得动，必须是被执行任务的那台机器；桌面端本机数值会误导 |
| 附件 / 图片读取 | 桌面读本机文件 → base64 内联 | 服务端不需要访问桌面路径 |
| 并发会话开关 `agent_concurrent_sessions` | 桌面本地 | 纯前端调度策略（服务端本就按会话分发） |
| 代理 / vision 模型 / 工具开关 / provider / MCP / 工作目录 / 技能 | **服务端** | 影响 Agent 行为，必须在服务端机器上生效 |

---

## 6. 服务端接口设计

约定：所有响应沿用现有 `proto.Error`；写接口均为幂等（同值重复写不产生额外 reload）；错误必须可区分「校验失败（400）」与「落盘/重载失败（500）」。

### 6.1 `GET /v1/settings` — 脱敏配置视图

新增 `internal/server/settings.go` + `internal/backend/settings.go`（聚合 `ws.Cfg.Config()`），路由加在 `internal/server/server.go` 的 mux 中。

```json
{
  "agent_proxy": { "enabled": true, "url": "http://10.0.0.5:7890", "effective": true },
  "agent_vision_model": { "provider": "tigerAgent", "model": "agent-models" },
  "options": { "bash_allow_all": false, "project_memory_sync": true },
  "providers": [
    { "key": "mycloud", "name": "MyCloud", "base_url": "https://…", "has_key": true, "api_key_masked": "sk-…3f9c", "models": 12 }
  ],
  "mcp": [
    { "name": "fs", "kind": "stdio", "command": "npx", "args_count": 3, "env_keys": ["API_TOKEN"] }
  ],
  "work_directories": [ { "path": "/srv/proj/a", "is_default": true, "exists": true } ],
  "server": { "version": "0.7.x", "commit": "…", "platform": "linux/amd64", "os": "linux" }
}
```

规则：

- **永不返回** `providers.*.api_key`、`mcp.*.env|headers` 的值、`hooks.*` 的 `command`；只给 `has_key` / 键名 / 掩码。
- `agent_proxy.effective` 由服务端报告 `httpproxy` 当前状态（解析成功且 enabled 才为 `true`），用于在 UI 上区分「已配置」与「已生效」。
- `work_directories[].exists` 由服务端 `os.Stat` 得出，替代桌面端 `validate_workdirs`。
- 复用 `GET /v1/config` 的 handler 会造成泄漏，不要复用。

### 6.2 `POST /v1/settings` — 校验写入（部分更新）

请求体只包含要改的字段（`omitempty` 语义），服务端一次落盘、一次 reload：

```json
{
  "agent_proxy": { "enabled": true, "url": "socks5://10.0.0.5:1080" },
  "options": { "bash_allow_all": false },
  "agent_vision_model": { "provider": "mycloud", "model": "gpt-4o" }
}
```

校验规则（服务端权威，前端同规则只做即时提示）：

| 字段 | 规则 |
| --- | --- |
| `agent_proxy.url` | `enabled=true` 时必填；scheme ∈ {http, https, socks5}；必须有 host；host 允许 127.0.0.1（= 服务端本机）；长度上限 2048 |
| `agent_proxy.enabled` | 布尔；`false` 时忽略 url 变更但仍落盘 |
| `agent_vision_model` | provider 必须存在且该 model 声明 `supports_images=true`，否则 400（等价 `agent.rs:768 model_supports_images_in_config` 的服务端版） |
| `options.bash_allow_all` / `project_memory_sync` | 布尔 |
| 其它字段 | 400 `unsupported_field` |

实现：`internal/backend/settings.go` 校验 → `ConfigStore.SetConfigFields(ScopeGlobal, kv)`（已有原子写 + `.bak` + 自动 reload）。写入失败返回 500 时**内存态保持旧值**（`reloadFromDiskLocked` 已有回滚逻辑）。

响应：

```json
{ "applied": { "agent_proxy": { "effective": true } }, "reloaded": true }
```

`bash_allow_all` / `project_memory_sync` / `vision` 这类在 agent 构造期读取的开关，写入后仍需 `POST /v1/workspaces/{id}/agent/update` 重建工具集/agent（保留现有做法，见 `agent.rs:863` 注释）。

### 6.3 `POST /v1/settings/proxy/test` — 代理连通性探测

远程部署下 UI 无法验证「服务端 → 代理」，必须由服务端探。

```json
// 请求（可选，缺省用当前已保存配置）
{ "url": "http://10.0.0.5:7890" }
// 响应
{ "ok": true, "latency_ms": 137, "via": "http://10.0.0.5:7890", "target": "https://www.gstatic.com/generate_204" }
```

实现要点：`http.Transport{Proxy: http.ProxyURL(parsed)}`，5s 超时，探测目标可配置（默认一个 204 端点，失败时报告错误字符串）。不修改全局 `httpproxy` 状态。

### 6.4 工作目录：服务端化

| 接口 | 说明 |
| --- | --- |
| `GET /v1/fs/list?path=/srv` | 列出服务端目录（`{name, path, is_dir, size, mtime}`）；`path` 为空时返回服务端默认根（家目录） |
| `POST /v1/fs/validate` | body `{ "paths": ["/srv/proj/a"] }` → `{ "results": [{ "path": …, "exists": …, "is_dir": …, "writable": … }] }` |
| `POST /v1/fs/mkdir` | body `{ "name": "my-project" }` → 在服务端**用户主目录**下创建同名文件夹，返回 `{ "path", "name", "created" }`（单段名称；已存在则 `created=false` 复用）；桌面端「添加工作目录」只填名称后调它 |
| `GET/POST /v1/settings` 的 `work_directories` 字段 | 持久化列表 + 默认项 |

持久化位置：**新的顶层键 `work_directories`**。不要用 `options.work_directories`——`internal/config/load.go:793 removeLegacyWorkDirectories()` 每次启动都会删它（`load.go:39-41`）。

首次启动：服务端在从未配置过 `work_directories` 时调用 `config.EnsureDefaultWorkDir`（`internal/config/init.go`，入口 `internal/cmd/server.go`）创建 `~/tiger`，初始化 `~/tiger/.tigerAgent`（`.gitignore` + `init` 标记）并把它写成唯一默认项；桌面端首次进入即在该目录建 workspace，Agent 页与「项目管理」都默认显示它。已配置过时（包括显式空列表）不创建、不覆盖。

安全见 §9.3（目录浏览必须限制根目录，防越权遍历服务端文件系统）。

### 6.5 provider / MCP 配置：沿用 `config/set|remove` + 白名单

不新造 CRUD 端点，给 `internal/config/store.go` 的写入路径加**键白名单**（§9.1），白名单前缀：

- `providers.<key>`（对象整体写）、`providers.<key>.api_key`、`model.*`
- `mcp.<name>`、`mcp.<name>.disabled`
- `agent_proxy.enabled`、`agent_proxy.url`、`agent_vision_model`、`options.bash_allow_all`、`options.project_memory_sync`、`options.disabled_skills`
- `work_directories`

provider 对象写入需服务端结构校验（`base_url` 必填、`models` 非空、`api_key` 允许模板 `$ENV`），否则 400。此项同时修掉 `settings_dialog.js:466` 注释里那段「完整 provider 写两处导致 models 数组被拼接重复」的历史坑——单写者后不再存在。

> 决策点 D3：是否把 provider/MCP CRUD 做成类型化端点（`/v1/settings/providers`），代价是接口面变大、收益是校验更严格。本文默认先用白名单 + 校验，接口面保持最小。

### 6.6 技能：安装/卸载服务端化

| 接口 | 说明 |
| --- | --- |
| `POST /v1/skills/install` | body `{ "url": "https://…/skill.zip", "name": "…", "scope": "global 或 project", "overwrite": false }`；服务端下载 → 校验 → 解压到服务端技能目录 → 返回安装结果 |
| `POST /v1/skills/install-zip` | 桌面端上传 zip（base64 或 `multipart`）；用于「本地上传安装」场景 |
| `POST /v1/skills/uninstall` | body `{ "name": "…", "scope": "global 或 project" }` |

服务端已有 `GET /v1/workspaces/{id}/skills`、`POST …/skills/reload`、`POST …/skills/read`，安装/卸载是缺口。技能商店列表 `fetch_skill_store`（`skills.rs:499`）可继续由桌面端拉取（纯网络读取），或后续一并挪到服务端。

> 决策点 D4：上传安装包走 `multipart` 需要服务端换 multipart 解析（现有 handler 都是 JSON）；先做 `install-zip` 的 base64 版本可以复用 JSON 通道，代价是体积膨胀 33%。

### 6.7 版本与能力协商

`GET /v1/version` 现已返回 `proto.VersionInfo`（`internal/proto/version.go:4`）。新增：

```json
{ "capabilities": ["settings_v1", "proxy_test", "fs_list", "skills_install"] }
```

桌面端启动握手时记录；缺失某项能力时对应 UI 置灰并提示「服务端版本过低，请升级」（替代当前「点了没反应」的失败模式）。

### 6.8 `GET /v1/system/info` — 服务端硬件信息

首页硬件栏改为展示**服务端**实时状态（CPU 使用率 / 内存已用-总量 / 数据卷可用-总量 / OS / 主机名），用于回答「这台机器能不能跑某个模型」。字段与桌面端 `SystemInfo`（`desktop/src-tauri/src/common/types.rs:4`）保持一致，避免前端重写渲染逻辑：

```json
{
  "hostname": "gpu-box",
  "os": "linux",
  "arch": "amd64",
  "cpu_model": "AMD EPYC 7B13",
  "cpu_physical_cores": 32,
  "cpu_logical_cores": 64,
  "cpu_usage": 0.12,
  "total_ram": 137438953472,
  "used_ram": 21307064320,
  "disk_total": 511000000000,
  "disk_used": 102000000000,
  "disk_available": 409000000000,
  "uptime_seconds": 864000
}
```

采集与性能要求：

- **CPU / 内存**：不引入新依赖，按平台手写：Linux 读 `/proc/meminfo`、`/proc/stat`、`/proc/cpuinfo`；macOS 用 `sysctl`；Windows 用 `GlobalMemoryStatusEx` / `GetSystemTimes`。
- **`cpu_usage` 必须来自后台采样**：`/proc/stat` / `GetSystemTimes` 是累计值，单次读取算不出使用率。服务端起一个 1s tick 的采样 goroutine，接口只返回最近一次快照，避免每个请求都采样两次（桌面端每 5s 轮询）。
- **硬盘**：`disk_*` 取服务端缓存目录所在卷（`os.UserCacheDir()`，失败回退 home / cwd）；Unix 用 `statfs`（`Bavail` 作为可用），Windows 用 `GetDiskFreeSpaceEx`（配额感知的可用字节）。
- **显卡探测已移除**：不再执行 `nvidia-smi`，响应中没有 `has_gpu` / `gpus` / `total_vram` / `used_vram` / `warnings`（磁盘/CPU 采集失败也不报错，字段为 0）。
- **权限**：与其它接口一致走 TLS 1.3 + Bearer token；只暴露硬件规格，不含进程列表、环境变量、文件路径。

桌面端侧：`pages/index.rs:71 get_system_info` 是 `GET /v1/system/info` 的薄封装（保留同名 Tauri 命令）；删除了 `enrichHardwareInfo()` 里 hwinfo 插件对服务端数值的覆盖。前端 `index.html` 的 `refreshSystemInfo()` 启动时拉一次、之后每 5s 轮询（页面隐藏时跳过），保存服务端连接成功后立即再拉一次；硬件栏文案置「服务端」标识，显示 CPU / 内存 / 硬盘三项。

---

## 7. 网络代理专项（P0 最小闭环）

### 7.1 目标链路

```
settings.js saveProxy
  → POST /v1/workspaces/{id}/config/set（scope=0，键 agent_proxy.url / agent_proxy.enabled）
  → internal/backend/config.go SetConfigField
  → internal/config/store.go writeConfigFields（原子写服务端 tigerAgent.json，含 .bak）
  → ReloadFromDisk → setConfig → httpproxy.Set(enabled, url)
  → llm/client.go:138、tools/fetch_helpers.go:45 下一次请求即走代理（无需重启）
```

P0 **不需要改服务端**：`config/set` 已支持任意键（sjson 路径）+ 自动 reload，`agent_proxy` 会在 reload 中经 `Config.AgentProxy` 进入 `httpproxy`。P0 只做桌面端改道 + 文案修正；白名单与专用端点放到 P1。

### 7.2 桌面端改动（P0）

- 删 `agent.rs:817 sync_agent_proxy` 与本机写盘 `:844 write_agent_proxy`；`settings.rs:37` 改为调用新的 Rust 函数 `push_agent_proxy(app, proxy)`：
  - `agent_http::active_target()` 无目标（未配置服务端 / 未连上）时**不静默**：返回错误给前端提示「未连接服务端，代理设置未保存」。
  - 两次 `config/set`（`enabled`、`url`），或用 P1 的 `POST /v1/settings` 一次写完。
- `settings.js saveProxy()` 校验后调用新命令；成功提示改为「已应用到服务端」。
- 关闭代理时写 `enabled=false` + 保留 url（便于下次开启），与服务端语义一致。

### 7.3 文案与提示（必须改）

| 位置 | 现状 | 改为 |
| --- | --- | --- |
| `settings.js:235` | 「仅影响 Agent 跟大模型交互的请求，桌面端下载等不走代理」 | 「作用于**服务端**的 LLM 请求与 Agent 网络工具；桌面端下载/更新不走代理」 |
| `settings.js:241` placeholder | `http://127.0.0.1:7890` | 保留，但加说明：「地址以**服务端主机**为准，127.0.0.1 = 服务端本机」 |
| 保存结果 | 「代理设置已保存」 | 「已应用到服务端」/ 失败时给出服务端返回的原因 |

已知边界（写进 UI 提示与文档，不承诺修复）：MCP 的 HTTP/SSE 传输不走该代理（`mcp/init.go` 用 `http.DefaultTransport`，只认进程环境变量 `HTTP_PROXY`，见 `desktop/doc/agent-server.md`）。

### 7.4 验收

1. 服务端在远端 Linux，桌面在 Windows；UI 填 `socks5://…` 保存后，服务端日志出现 `httpproxy: 代理已启用`（`internal/httpproxy/proxy.go:40`）。
2. 断开代理端口后 LLM 请求失败并报连接错误（证明真的走了代理）。
3. 服务端重启后代理仍生效（已落盘）。
4. 桌面本机 `tigerAgent.json` 不再被写入（可用文件 mtime 验证）。

---

## 8. 桌面端改造清单

| 文件 | 动作 |
| --- | --- |
| `desktop/src-tauri/src/pages/settings.rs` | `save_settings` 只落本地 `config.json` 的 UI 偏好字段；`agent_proxy` / `agent_vision_model` / `agent_allow_all_tools` / `agent_project_memory_sync` 从 `Settings` 迁出（或保留字段但不再写文件，改调 §6.2） |
| `pages/agent.rs` | 删除 `sync_agent_proxy(:817)`、`sync_agent_vision_model(:733)`、`sync_agent_allow_all_tools(:866)`、`sync_agent_project_memory(:914)`、`write_agent_proxy(:844)`、`write_agent_vision_model(:762)`、`write_agent_option_bool(:952)`；provider/MCP CRUD 改为纯 API（删除 `update_agent_config(:382)`、`acquire_config_lock(:301)`、`write_json_atomic(:330)`、`agent_config_dir(:67)` 的写入用途，仅保留一次性迁移读取） |
| `pages/agent.rs`（workdir） | `load_workdirs(:1776)` / `save_workdirs_internal` / `add_workdir(:1846)` / `remove_workdir(:1860)` / `set_default_workdir(:1874)` / `validate_workdirs(:1887)` 改为读写 `/v1/settings` 的 `work_directories` 与 `/v1/fs/validate` |
| `pages/skills.rs` | 保留商店列表拉取；`install_skill(:523)` / `install_skill_from_zip(:573)` / `uninstall_skill(:622)` / `list_installed_skills(:667)` 改为调服务端 §6.6 |
| `common/types.rs` | `Settings` 拆分：留下 `server`、`language`、UI 偏好；服务端侧字段移入 `ServerSettingsView`（仅供 UI 缓存展示） |
| `desktop/src/views/settings.js` | 代理/主题等面板改为「进入面板时 `GET /v1/settings` 拉取」；保存调 `POST /v1/settings`；失败直接展示服务端错误 |
| `desktop/src/views/agent/settings_dialog.js` | provider / vision / 工具开关全走 `POST /v1/settings`（删掉 `:476`、`:426`、`:334`、`:144` 的「先写本机再 config/set」双写） |
| `desktop/src/views/agent/mcp_dialog.js` | CRUD 走 `POST /v1/settings` 的 `mcp` 字段；保留「MCP 会话需重启服务端才重建」的既有提示 |
| `desktop/src/views/agent/sse.js:631` | `onConfigChangedSSEEvent` 落地：收到 `config_changed` 时刷新 `GET /v1/settings` 缓存（多端同时改配置时 UI 自动同步） |
| `desktop/src/views/agent/workspace.js` | 工作目录选择改为服务端目录浏览（§6.4），删除 `:151` 的「凑一次 config/set 触发 reload」hack（`GET /v1/settings` 已保证最新） |
| `pages/index.rs` | `get_system_info(:71)` 改为 `GET /v1/system/info` 薄封装；本机 `AppState.sys` / `platform::get_gpu_devices` 采集链路删除（§6.8） |
| `desktop/src/index.html` | 硬件栏置「服务端」标识并显示 CPU 使用率 / 内存已用-总量 / 硬盘可用-总量（显卡项已删除）；删除 `enrichHardwareInfo()` 对服务端数值的覆盖与 hwinfo 插件调用；`refreshSystemInfo()` 启动拉取 + 每 5s 轮询，保存连接成功后立即刷新 |

前端所有新请求一律走 `desktop/src/views/agent/api.js:19 api()`（内部 `agent_http_request`），不要新增 Rust 命令做中转逻辑。

---

## 9. 安全设计

### 9.1 写入白名单（必须，先于桌面端改道）

`POST /config/set` 当前接受**任意 JSON 路径**，任何持有 token 的客户端可以写：

- `hooks.*` → 服务端执行任意 shell 命令；
- `data_directory` → 重定向数据目录；
- `options.context_paths` / `options.skills_paths` → 让 agent 读取任意文件。

因此 §6.5 的白名单要在 `internal/config/store.go` 的写入入口（或 `internal/backend/config.go`）实现，**拒绝而非忽略**非法键（400 `unsupported_field`），并记审计日志（`slog.Info("config write", "client", …, "keys", …)`）。

### 9.2 薄敏与密钥

- 桌面端不再需要「读回 provider key」的能力：`GET /v1/settings` 只给 `has_key` + 掩码；「编辑 provider」时若用户不重填 key，则不下发 `api_key` 字段（服务端保留旧值）。
- `GET /v1/config`、`GET /v1/workspaces/{id}/config` 保持内部/调试用途，桌面端不得调用；如需保留给 CLI，考虑加 `?redact=1`。

### 9.3 文件系统访问（`/v1/fs/*`）

- 新增服务端配置 `fs.allowed_roots`（默认 `["~"]`），所有 `list`/`validate` 路径必须 `filepath.EvalSymlinks` 后落在某个 root 内，否则 403。
- 只允许列目录与 stat，**不提供读取文件内容**的接口。
- 单次 list 结果上限（如 2000 项）+ 忽略隐藏目录可配。

### 9.4 其它

- 全部接口在 TLS 1.3 + Bearer token 之后（`internal/server/auth.go`），只豁免 `/v1/health`、`/v1/version`、`/v1/tls/info`。
- 写接口做 rate-limit（如 20 次/分钟），避免误触发大量 reload。
- `GET /v1/system/info` 只暴露硬件规格（CPU 型号/核数/使用率、内存、数据卷容量、OS、主机名），不返回进程列表、环境变量、文件路径；响应可缓存，不引入鉴权例外。
- 审计日志不得写入密钥原文。

---

## 10. 迁移与兼容

### 10.1 历史包袱

同机部署下，桌面端写 `~/.config/tigerAgent/tigerAgent.json`，服务端写 `%LOCALAPPDATA%\tigerAgent\tigerAgent.json`（见 `desktop/src/views/agent/settings_dialog.js:466` 注释），加载期合并、数组按拼接处理。这会持续产生「同一模型出现两次」「整文件被清空」这类事故（见 `agent.rs:3550` 与 `internal/config/store_test.go:568` 的回归测试）。改为单一写入者后该问题结构上消失。

### 10.2 旧版本兼容

| 组合 | 行为 | 处理 |
| --- | --- | --- |
| 新桌面 + 新服务端 | 全 API | 正常 |
| 新桌面 + 旧服务端（无 `settings_v1`） | §6.2 端点 404 | 按 `capabilities` 置灰 + 提示升级服务端；代理降级为「调用 `config/set` 写两个键」 |
| 旧桌面 + 新服务端 | 旧桌面仍写本机文件 → 静默失效 | 服务端发布说明 + `GET /v1/version` 建议版本；不提供兼容层（兼容层等于保留双写，与目标冲突） |

### 10.3 一次性迁移向导（首次连接新服务端时）

1. 桌面端只读本机旧 `tigerAgent.json`（`agent_config_dir()` 保留读路径）。
2. 与服务端 `GET /v1/settings` 做差异比对，弹窗列出：将推送的项（provider 数量、MCP 条数、代理、vision、两个开关、工作目录）。
3. 用户确认 → `POST /v1/settings` 推送（provider 不带 `api_key` 时提示需重填）。
4. 成功后在本机文件写入标记（如 `"__migrated_to_server": true`），此后桌面端不再读写它；文件保留供人工回滚。

### 10.4 文档同步（与代码同批提交）

| 文档 | 更新内容 |
| --- | --- |
| `docs/server-api.md` | 新增 §「设置」：`GET/POST /v1/settings`、`/v1/settings/proxy/test`、`/v1/fs/*`、`POST /v1/skills/install` 与 `POST /v1/skills/uninstall`；接口总表补行 |
| `docs/tcp-tls-ecdsa.md` §11 | 「配置写入」一行从「local: 写本机 → config/set」改为「一律 API」；删除 local 分支描述；「首页硬件信息必须标注本机」一行改为「由服务端 `GET /v1/system/info` 提供，展示服务端规格」 |
| `desktop/doc/agent-server.md` | 「网络代理链路」重写为服务端化后的 4 步链路；补 `GET /v1/settings` |
| `desktop/doc/agent-settings.md` | 各开关的写入链路全部改为 API |
| `desktop/doc/rust-backend.md` / `conventions.md` | provider/MCP/技能安装不再由 Rust 直写文件 |
| `AGENTS.md` | 根文档索引新增本文 |

---

## 11. 分阶段计划与验收标准

| 阶段 | 内容 | 完成定义（DoD） | 预估 |
| --- | --- | --- | --- |
| **P0** | 代理改走 `config/set`；删本机写盘；文案与失败提示 | §7.4 四条验收全过；桌面 `tigerAgent.json` mtime 不再变化 | 0.5 天 |
| **P1** | `GET/POST /v1/settings`（脱敏读 + 校验写）+ `capabilities`；proxy/vision/两个开关迁移；删除 4 个 `sync_*`；首页硬件信息改读 `GET /v1/system/info` | 远端服务端上改代理/vision/开关后 `GET /v1/settings` 与 `GET /v1/config` 一致；首页硬件栏显示服务端规格且无本机 hwinfo 覆盖；`go test ./internal/... -count=1` 绿 | 2 天 |
| **P2** | 写入白名单（§9.1）+ provider/MCP CRUD 走 `/v1/settings`；`settings_dialog.js`/`mcp_dialog.js` 去双写；`config_changed` 刷新 | 非白名单键返回 400；provider 增删改在远端生效；无重复 models | 2–3 天 |
| **P3** | `/v1/fs/*` + `work_directories` 服务端化；技能安装/卸载服务端化；首次连接迁移向导 | 远端目录可浏览并建工作区；商店安装在服务端生效；迁移向导可回滚 | 3–5 天 |
| **P4** | 退役 Rust 本机写盘机制（flock / 备份 / 迁移写入路径）；文档同步 | `update_agent_config` 相关代码与测试删除或降级为只读；文档 6 处更新完成 | 1 天 |

依赖关系：P0 可独立发版；P1 是 P2/P3 的前置（白名单落在 P2，但 P1 的 `/v1/settings` 已先做校验，两者不冲突）；P4 必须最后做。

---

## 12. 测试计划

**Go 单测**

- `internal/server/settings_test.go`：`GET/POST /v1/settings` 的表驱动用例——合法写入、非法 URL、未知字段、vision 不支持图片、写入失败时内存态不变。
- `internal/config/store_test.go`：白名单拒绝 `hooks.*` / `data_directory`；`providers.*` 对象写入合法/非法；写入后 `.bak` 存在、原子性（复用现有 `writeConfigFields` 回归用例风格）。
- `internal/httpproxy/proxy_test.go`：私网/loopback 目标绕过、公网目标走代理（现有用例基础上补 `enabled=false` 与非法 URL）。
- `internal/server/fs_test.go`：`allowed_roots` 越界、符号链接逃逸、不存在路径。
- `internal/server/system_test.go`：`GET /v1/system/info` 字段完整性；CPU 采样快照复用（连续两次请求不重复采集）；硬盘字段与平台数据源一致（无 GPU 字段）。

**桌面端**

- `pnpm typecheck`（仓库无前端测试框架，不新增）。
- Rust `cargo test` 现有配置回归用例（`agent.rs:3614 update_preserves_every_unrelated_field` 等）随 P4 删除或改写为「只读迁移」用例。

**手工端到端（每阶段必跑）**

1. 远端 Linux 服务端 + Windows 桌面：改代理 → 观察服务端日志 `httpproxy: 代理已启用`；断开代理端口 → LLM 请求报连接错误。
2. 改 vision 模型为不支持图片的模型 → UI 提示被拒（400），服务端配置不变。
3. 增删 provider → `GET /v1/settings` 与 `GET /v1/providers` 一致，模型下拉无重复。
4. 服务端重启后所有设置在位。
5. 首页硬件栏：显示「服务端」CPU 使用率 / 内存已用-总量 / 硬盘可用-总量，无显卡字段；模拟服务端重启后 5s 内自动恢复，不得残留桌面端本机数值。

---

## 13. 风险与待审核决策点

| 编号 | 议题 | 建议 | 备选 |
| --- | --- | --- | --- |
| D1 | 是否保留「写本机 `tigerAgent.json`」作为服务端不可达时的兜底？ | **不保留**。兜底等于继续制造双写与静默失效；UI 直接提示未连接 | 保留但仅在「服务端与桌面同机」时启用（判定复杂，不推荐） |
| D2 | 代理生效后是否需要「即时自检」 | P1 做 `POST /v1/settings/proxy/test`，保存成功后自动跑一次并展示延迟 | 只在用户点「测试」时跑 |
| D3 | provider/MCP 用类型化端点还是白名单 + `config/set` | 先白名单（接口面小、复用现有原子写与备份） | `/v1/settings/providers` 类型化（校验更强，工作量 +2 天） |
| D4 | 本地上传技能包用 `multipart` 还是 base64 | 先 base64（复用 JSON 通道） | multipart（需要服务端换解析，体积更省） |
| D5 | `/v1/fs/*` 的默认可见范围 | 默认 `~`，可配置 `fs.allowed_roots`；越界 403 | 全盘可见（不安全，不推荐） |
| D6 | 是否顺带修「MCP 传输不走代理」 | 本期不改（需 MCP 客户端支持自定义 Transport，另开设计） | 服务端进程级 `HTTP_PROXY` 环境变量兜底（在部署文档里写清） |
| D7 | 硬件信息采集是否引入新依赖 | **已落地：不引入新依赖**（手写 `/proc` + `sysctl` + Windows API；GPU 探测按需求移除） | `gopsutil/v4`（已否决） |
| D8 | 是否还保留一块「本机硬件」展示 | 不保留，首页只展示服务端（避免两套数字混淆） | 折叠区保留「本机」，仅供判断本机能否部署本地模型 |

已知风险：

- **旧服务端 / 旧桌面组合**存在混合状态（§10.2），需要发布说明配合，不能靠代码自动兼容。
- `ReloadFromDisk` 会重建 provider catalog 与 agents，频繁写入有成本 → 用「一次写多键」（§6.2）与 rate-limit 控制。
- 白名单一旦漏项，会表现为「某个设置项静默不生效」→ 白名单要集中在常量表里，并配表单驱动测试（把 UI 所有可写字段列成用例表，漏项即测试失败）。

---

## 附录 A：涉及符号索引

| 符号 | 位置 |
| --- | --- |
| `agent_config_dir` | `desktop/src-tauri/src/pages/agent.rs:67` |
| `update_agent_config` | `desktop/src-tauri/src/pages/agent.rs:382` |
| `post_config_reload` / `request_server_config_reload` | `desktop/src-tauri/src/pages/agent.rs:637` / `:705` |
| `sync_agent_proxy` / `write_agent_proxy` | `desktop/src-tauri/src/pages/agent.rs:817` / `:844` |
| `sync_agent_vision_model` / `write_agent_vision_model` | `desktop/src-tauri/src/pages/agent.rs:733` / `:762` |
| `sync_agent_allow_all_tools` | `desktop/src-tauri/src/pages/agent.rs:866` |
| `sync_agent_project_memory` | `desktop/src-tauri/src/pages/agent.rs:914` |
| `load_workdirs` / `validate_workdirs` | `desktop/src-tauri/src/pages/agent.rs:1776` / `:1887` |
| `global_skills_dir` / `install_skill` / `uninstall_skill` | `desktop/src-tauri/src/pages/skills.rs:63` / `:523` / `:622` |
| `api()` | `desktop/src/views/agent/api.js:19` |
| `saveProxy` | `desktop/src/views/settings.js:398` |
| `onConfigChangedSSEEvent` | `desktop/src/views/agent/sse.js:631` |
| `ConfigStore.SetConfigField(s)` / `writeConfigFields` | `internal/config/store.go:284` / `:297` / `:317` |
| `ConfigStore.ReloadFromDisk` / `reloadFromDiskLocked` | `internal/config/store.go:693` / `:703` |
| `httpproxy.Set` / `ProxyFunc` | `internal/httpproxy/proxy.go:29` / `:50` |
| `Backend.SetConfigField` / `publishConfigChanged` | `internal/backend/config.go:41` / `:20` |
| `handleGetConfig` / `handleGetWorkspaceConfig` | `internal/server/proto.go:100` / `:260` |
| `handlePostWorkspaceConfigSet` | `internal/server/config.go:22` |
| `removeLegacyWorkDirectories` | `internal/config/load.go:793` |
| `AgentProxyConfig` / `Options` | `internal/config/config.go:717` / `:253` |
| `VersionInfo` | `internal/proto/version.go:4` |
| `LLM Transport` / `网络工具 Transport` | `internal/llm/client.go:138` / `internal/agent/tools/fetch_helpers.go:45` |
| `get_system_info` / `SystemInfo` | `desktop/src-tauri/src/pages/index.rs:71` / `desktop/src-tauri/src/common/types.rs:4` |
| `enrichHardwareInfo` / 硬件栏 / `refreshSystemInfo` | `desktop/src/index.html:1274` / `:984` 附近 / `refreshSystemInfo`（启动 + 5s 轮询） |
