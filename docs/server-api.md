# tigerAgent Server API

> 服务端 HTTP 契约。路由源码 `internal/server/server.go`，Handler `internal/server/*.go`，数据结构 `internal/proto/`。

## 概述

- 传输：TCP + 纯 HTTP（默认 `http://127.0.0.1:6464`）；`--host` 接受 `host:port` 或 `tcp://host:port`。
- Web UI：`/app/`（`go:embed` 内嵌）；`GET /` 302 到 `/app/`；`GET /favicon.ico` 204。
- 认证：`tiger_web` HttpOnly cookie；写请求需 `X-Requested-With: tigerAgent-web` 且同源。
- 无 Bearer、连接串、TLS 证书管理、`/admin/`、Swagger。

## 登录与会话

| 方法 | 路径 | 鉴权 | 说明 |
| --- | --- | --- | --- |
| POST | `/web/api/login` | 无 | body `{"token":"<token>"}`；成功下发 `tiger_web` cookie |
| GET | `/web/api/session` | cookie | `{authenticated, token_id, token_name, expires_at, version}` |
| POST | `/web/api/logout` | cookie + CSRF | 退出并清除 cookie |

- 会话 1 年；服务端重启后内存会话失效；登录失败按 IP 限流。
- cookie 不加密传输；跨机访问请使用 VPN / 隧道 / 前置 TLS 反向代理。

## 系统与设置

| 方法 | 路径 | 鉴权 | 说明 |
| --- | --- | --- | --- |
| GET | `/v1/health` | 无 | 存活探测 |
| GET | `/v1/version` | 无 | `{version, commit, build_id, capabilities}` |
| GET | `/v1/system/info` | cookie | CPU / 内存 / 数据卷用量 |
| GET | `/v1/logs` | cookie | 日志列表 |
| GET | `/v1/logs/{name}` | cookie | 日志内容（`tail` 行数） |
| DELETE | `/v1/logs` | cookie + CSRF | 清空日志 |
| GET | `/v1/settings` | cookie | 读取设置 |
| POST | `/v1/settings` | cookie + CSRF | 增量更新设置 |
| POST | `/config/reload` | cookie + CSRF | 只读重载配置；配置源指纹未变化时直接跳过（不递增版本、不重建 Agent） |

### 设置字段：browser（内置浏览器工具）

`POST /v1/settings` 的 `browser` 为整对象写入（`config.BrowserConfig`）；`GET /v1/settings` 返回补齐默认值后的有效配置。服务端无 GUI 桌面，浏览器固定以无头模式运行，没有 `headless` 开关。

| 字段 | 类型 | 默认/约束 | 说明 |
| --- | --- | --- | --- |
| `enabled` | bool | `false` | 是否注册 `browser` 工具；实际变化时服务端重建已初始化工作区的工具集 |
| `executable` | string | 自动探测 | Chrome/Chromium 路径；空则按 `CHROME_PATH` → `TIGERAGENT_BROWSER_EXE` → 平台候选 → rod 探测 |
| `allowed_hosts` | string[] | `localhost` / `127.0.0.1` / `::1` | 允许导航的 host；支持 `*.example.com`，`["*"]` 表示全部 |
| `allow_file` | bool | `false` | 是否允许 `file://` |
| `idle_timeout_sec` | int | `300` | 空闲回收秒数 |
| `max_sessions` | int | `3`，范围 `0-10` | 并发浏览器会话上限，超限按 LRU 关闭 |
| `no_sandbox` | bool | `false` | 传给 Chrome 的 `--no-sandbox`，仅限受信任的 Linux root/容器 |
| `max_console_entries` | int | `200` | console/异常环形缓冲条数 |
| `max_network_entries` | int | `200` | network 环形缓冲条数 |
| `profile_dir` | string | 临时目录 | 持久化 profile 根目录；相对路径按工作区解析，每个会话在其下使用独立子目录（避免 Chrome 单实例交接） |
| `managed_download` | string | `ask` | Chrome for Testing 下载策略：`ask` / `auto` / `off` |
| `managed_deps` | string | `ask` | Linux 缺失库处理策略：`ask` / `auto` / `off` |

非法枚举或 `max_sessions` 越界返回 400。浏览器按工作区 + 会话隔离，始终无头运行（服务器上没有可见窗口），工作区删除与进程退出时自动关闭；空闲回收、LRU 淘汰或服务重启后非 `start` 动作按需重新启动浏览器；默认只允许本机 host，`chrome://` / `devtools://` / `javascript:` 一律拒绝。

## 工作区与会话

| 方法 | 路径 | 鉴权 | 说明 |
| --- | --- | --- | --- |
| GET | `/v1/workspaces` | cookie | 工作区列表 |
| POST | `/v1/workspaces` | cookie + CSRF | 创建，body `{path, client_id?}` |
| DELETE | `/v1/workspaces/{id}` | cookie + CSRF | 删除 |
| POST | `/v1/workspaces/{id}/current-session` | cookie + CSRF | 切换会话 |
| GET | `/v1/workspaces/{id}/sessions` | cookie | 会话列表（`limit` / `offset`） |
| GET | `/v1/workspaces/{id}/sessions/{sid}/messages` | cookie | 消息列表（`limit` / `before`） |
| GET | `/v1/workspaces/{id}/events?client_id=` | cookie | SSE 事件流 |

SSE 响应头含 `Content-Type: text/event-stream`、`Cache-Control: no-cache`、`X-Accel-Buffering: no`；每 20 秒 `:

` 心跳。事件信封 `{type, payload, workspace_id}`。服务端固定 YOLO 下正常不会产生 `permission_request` 事件（仅兼容旧服务端）；连接旧服务端时前端应按事件自带的 workspace_id 自动授权。

## Agent

| 方法 | 路径 | 鉴权 | 说明 |
| --- | --- | --- | --- |
| POST | `/v1/workspaces/{id}/agent/init` | cookie + CSRF | 幂等初始化 |
| POST | `/v1/workspaces/{id}/agent/run` | cookie + CSRF | 提交一轮消息 |
| POST | `/v1/workspaces/{id}/agent/cancel` | cookie + CSRF | 取消当前回合 |
| POST | `/v1/workspaces/{id}/agent/compact` | cookie + CSRF | 压缩上下文 |
| POST | `/v1/workspaces/{id}/agent/decision` | cookie + CSRF | 回答决策 |
| POST | `/v1/workspaces/{id}/permissions/grant` | cookie + CSRF | 授权权限请求（服务端固定 YOLO，仅兼容旧客户端） |

- 服务端固定 YOLO：`permissions.Request` 直接放行，不再有跳过权限开关；`/permissions/skip` 端点与 `yolo` 字段已删除（旧客户端调用 404 / 字段被忽略），`/permissions/grant` 仅用于兼容旧客户端未完成的权限请求。
- 回合正常结束时 `run_complete.incomplete_todos` 上报剩余未完成待办数量；模型正文停止即终稿，不再因未完成待办自动续跑。
- 会话级复读 / 空转闸门跨轮与压缩持久：暂停时返回 `repetition_guard` / `no_progress_guard` / `job_wait_guard` 等错误码（可发送「继续」）；无写时间预算只统计空闲（扣除工具执行与模型生成），`options.no_write_time_budget_ms` 为负值可禁用墙钟限制（步数上限仍生效）。
- 后台任务按工作区归属隔离：工作区关闭与会话删除只清理本工作区 / 本会话的 `bash` 后台任务，任务启动、查询、终止均按当前工作区归属；全局并发配额只计运行中任务。

## 文件、Git、Skills、MCP、模型

| 方法 | 路径 | 鉴权 | 说明 |
| --- | --- | --- | --- |
| GET | `/v1/workspaces/{id}/files` | cookie | 列目录 |
| GET | `/v1/workspaces/{id}/files/content` | cookie | 读文件 |
| PUT | `/v1/workspaces/{id}/files/content` | cookie + CSRF | 写文件（409 冲突） |
| POST | `/v1/workspaces/{id}/files/upload` | cookie + CSRF | 原始请求体上传 |
| GET | `/v1/workspaces/{id}/files/download` | cookie | 下载文件 |
| GET | `/v1/workspaces/{id}/git/status` | cookie | Git 状态 |
| GET | `/v1/workspaces/{id}/git/diff` | cookie | Git 差异 |
| POST | `/v1/workspaces/{id}/git/stage` | cookie + CSRF | 暂存文件 |
| GET | `/v1/skills/installed` | cookie | 已安装技能 |
| POST | `/v1/skills/install` | cookie + CSRF | 安装技能 |
| POST | `/v1/skills/install-zip` | cookie + CSRF | base64 zip 安装 |
| DELETE | `/v1/skills/{name}` | cookie + CSRF | 卸载技能 |
| GET | `/v1/skills/store` | cookie | 技能商店 JSON（10s 超时） |
| GET | `/v1/mcp/servers` | cookie | MCP 列表 |
| POST | `/v1/mcp/servers` | cookie + CSRF | 新增 / 更新 MCP |
| DELETE | `/v1/mcp/servers/{id}` | cookie + CSRF | 删除 MCP |
| POST | `/v1/providers/probe-models` | cookie + CSRF | 探测 `/models`，body `{base_url, api_key}` |

## CSRF

非安全方法必须带 `X-Requested-With: tigerAgent-web`；若带 `Origin` 必须同源，否则 403。

## 兼容性

- `/v1/*` 不再接受 `Authorization: Bearer`；旧桌面客户端已停止发布。
- `unix://` / `npipe://` 已删除，只接受 TCP：`host:port` 或 `tcp://host:port`。
- `yolo` 字段与 `/permissions/skip` 已删除；传入 `yolo` 被忽略，旧客户端调用该端点返回 404。
- 无 `/v1/tls/info`、`/v1/docs/`、`/admin/*`。
