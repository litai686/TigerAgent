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
| POST | `/config/reload` | cookie + CSRF | 只读重载配置 |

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

` 心跳。事件信封 `{type, payload, workspace_id}`。

## Agent

| 方法 | 路径 | 鉴权 | 说明 |
| --- | --- | --- | --- |
| POST | `/v1/workspaces/{id}/agent/init` | cookie + CSRF | 幂等初始化 |
| POST | `/v1/workspaces/{id}/agent/run` | cookie + CSRF | 提交一轮消息 |
| POST | `/v1/workspaces/{id}/agent/cancel` | cookie + CSRF | 取消当前回合 |
| POST | `/v1/workspaces/{id}/agent/compact` | cookie + CSRF | 压缩上下文 |
| POST | `/v1/workspaces/{id}/agent/decision` | cookie + CSRF | 回答决策 |
| POST | `/v1/workspaces/{id}/agent/permission` | cookie + CSRF | 回答权限请求 |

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
- 无 `/v1/tls/info`、`/v1/docs/`、`/admin/*`。
