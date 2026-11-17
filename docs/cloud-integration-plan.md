# 云服务器 API 对接（服务端 `cloud` 模块）— 方案（待审核）

> 状态：**设计稿 v0.1（未开始实现）**。本文只描述模块边界、接口契约、实现要点与分期；确认后再改代码。
>
> 范围：**服务端为主**。新增 `internal/cloud`（云 API 客户端）+ `internal/backend/cloud.go` + `internal/server/cloud.go` + `internal/proto/cloud.go`，对外提供 `/v1/cloud/*`；桌面端按本文契约消费（§6，可同期或后续实施）。**不改 `desktop/src-tauri/`**。
>
> 契约依据（只读参考，不参与 Go 构建、不修改）：`serverAPI/docs/backend-api.md`、`serverAPI/packages/api-client/src/client.ts`、`types.ts`、`desktop-oauth.ts`、`serverAPI/packages/client-contracts/src/`。
>
> 仓库内现有依据：`internal/server/server.go`（路由）、`internal/server/proto.go`（响应/错误）、`internal/backend/backend.go:912`（capabilities）、`internal/backend/terminal_targets.go:62`（全局数据目录外的独立配置文件模式）、`internal/config/load.go:986`（`GlobalConfigData`）、`desktop/src-tauri/src/pages/agent.rs:2695`（`agent_http_request`）、`desktop/src-tauri/src/common/agent_http.rs:361`（Rust 侧只发 method/path/body）。
>
> 审核重点：[§4 API 契约](#4-api-契约需审核) 与 [§11 决策点](#11-需审核的决策点)。

---

## 目录

- [1. 结论与范围](#1-结论与范围)
- [2. 事实依据（现状盘点）](#2-事实依据现状盘点)
- [3. 目标架构](#3-目标架构)
- [4. API 契约（需审核）](#4-api-契约需审核)
- [5. 服务端实现要点](#5-服务端实现要点)
- [6. 桌面端接入](#6-桌面端接入)
- [7. 安全与风险](#7-安全与风险)
- [8. 测试与验收](#8-测试与验收)
- [9. 分阶段与工作量](#9-分阶段与工作量)
- [10. 文档同步清单](#10-文档同步清单)
- [11. 需审核的决策点](#11-需审核的决策点)
- [附录 A：端点映射总表](#附录-a端点映射总表)
- [附录 B：代码位置索引](#附录-b代码位置索引)

---

## 1. 结论与范围

### 1.1 一页结论

1. **云 API 只在服务端调用**：新增 `internal/cloud` 模块，是云 `/api/v1` 的唯一客户端；云账号凭据（refresh token）只落服务端全局数据目录，桌面端只持有现有的 tigerAgent bearer token。
2. **对外暴露一组受控的 `/v1/cloud/*` 接口**（P1 共 26 个，见 §4.2–§4.5），用 tigerAgent 自己的 snake_case JSON 契约，而不是把云 API 原样透传；新增 capability `cloud_v1` 供桌面端探测。
3. **P1 = 账号接入 + 套餐/镜像/线路目录 + 云电脑生命周期 + 工作区 CRUD/状态**；计费、订单、钱包、推广、通知、端口、快照、CLI 应用、救援会话、**Gateway WebSocket（终端/RPC/文件）** 均不在 P1（§1.4）。
4. **不改 Rust**：桌面端所有请求走已有 `agent_http_request`（GET/POST/PATCH/DELETE + JSON body）。因为 Rust 层不能加自定义请求头，写操作的幂等键放 **JSON body 字段** `idempotency_key`，由服务端转成云的 `Idempotency-Key` 头。
5. **不改 `tigerAgent.json` 结构**：云端点与非密配置、refresh token 统一放全局数据目录下的 `cloud.json`（0600，原子写），避免被项目配置提交；因此**无需重新生成 `schema.json`**。
6. **桌面端新视图 `#/cloud`（云电脑）为独立分期**：纯前端（`desktop/src/views/cloud*` + i18n + 底部 TAB），不新增 npm 依赖、不改 CSP。

### 1.2 为什么放在服务端（而不是桌面端直连云）

| 维度 | 桌面端直连云 API | 服务端代理（本方案） |
| --- | --- | --- |
| 凭据存放 | 桌面需保存云 refresh token（再引入一套安全存储/轮换） | 只在服务端落盘；桌面仍只有 tigerAgent token |
| 网络路径 | 桌面要能访问 API/WEB/Gateway 三个域名；需改 Tauri URL 白名单与 CSP；生产强制 HTTPS/WSS | 桌面只连服务端；云 API 与服务端同机/同 VPC 时链路最短 |
| 认证续期 | 每个桌面客户端各自 refresh，多端并发轮换竞态 | 服务端单飞刷新，多桌面共享一个会话 |
| 错误与审计 | 每个客户端各写一套错误映射 | 集中映射、集中日志（可统一脱敏） |
| 契约演进 | 云的 camelCase DTO 直接泄漏给前端 | 服务端产出稳定的 snake_case 契约，云侧变更只改一层 |
| Gateway | 需要桌面实现 `cmp.ts` 的二进制帧/背压/ACK | P3 可在服务端桥接为现有终端接口，桌面零改动 |

### 1.3 P1 范围

| 编号 | 内容 | 端 |
| --- | --- | --- |
| C1 | `internal/cloud`：配置/会话存储、HTTP 客户端、刷新单飞、错误映射、云 DTO → 协议 DTO | 服务端 |
| C2 | `/v1/cloud/*` 26 个端点 + capability `cloud_v1` + swagger + `docs/server-api.md` §14 | 服务端 |
| C3 | 单测（httptest 假云 API）与真实云联调清单 | 服务端 |
| C4（可同期/可延后） | 桌面端「云电脑」视图：登录/列表/创建/操作/详情/工作区 | 桌面端 |
| C5（另行审核） | Gateway 终端、云工作区文件/RPC、端口/快照/CLI/救援、计费与通知 | 跨端 |

### 1.4 非目标（P1 明确不做）

1. **不做通用透传代理**（`/v1/cloud/proxy/*`）：只暴露白名单路径，避免云 API 的任意端点、任意计费接口被桌面端顺带打开。
2. **不暴露连接票据（connection ticket）**：票据短时、单次、可直接换 Gateway 会话，P1 不发给桌面端；P3 由服务端内部取票并建立 Gateway 连接。
3. **不做 Gateway WebSocket**：`terminal`/`rpc`/`upload`/`download`/`search`/`watch` 六个通道以及救援终端不在 P1（协议见 `serverAPI/packages/client-contracts/src/cmp.ts`，583 行契约 + 二进制帧，单独评审）。
4. **不做云工作区与 tigerAgent workspace 的绑定**：不把云机器上的目录注册为本地 workspace，不让 Agent 直接读写云机器文件。
5. **不做计费/订单/钱包/试用/推广/通知**：这些接口涉及真实扣费与账务状态，P1 一律不暴露（`POST /v1/cloud/machines` 仍可能产生订阅，见 §7.5）。
6. **不做多账号/多租户**：一个 tigerAgent 服务端实例只绑定一个云账号（`cloud.json` 单会话）；多实例各自登录，不共享文件。
7. **不做服务端 SSE 推送**：云机器事件用 `GET /v1/cloud/machines/{id}/events` 游标轮询（云侧本身就是 pull 模型）；服务端推送留到 P2。
8. **不修改云 API 与 `serverAPI/`**：本仓库只读参考。
9. **不新增 `tigerAgent.json` 字段**：不做 `options.cloud_enabled` 开关；未配置 `cloud.json` 时模块惰性（仅返回 `configured=false`）。

---

## 2. 事实依据（现状盘点）

### 2.1 云 API（serverAPI，只读）

| 事实 | 出处 |
| --- | --- |
| 三个独立地址：`API / WEB / GATEWAY`；生产强制 HTTPS/WSS | `serverAPI/docs/backend-api.md` §1 |
| JSON API 前缀 `/api/v1`；已登录请求 `Authorization: Bearer <access-token>`；access token 短时（示例 900s），refresh token 轮换（旧 token 立即失效） | 同上 §2–§3 |
| 非安全方法必须带 `x-requested-with: fetch`（CSRF），写操作可带 `Idempotency-Key` | `serverAPI/packages/api-client/src/client.ts:142,197` |
| 普通请求 401 → 客户端最多 refresh 一次并重放；refresh/revoke 不递归 | `client.ts:283-300` |
| 错误体：`{"error":{"code","message"}}`；成功空响应 `204` | `backend-api.md` §2 |
| 登录有多套流程：Web `POST /api/v1/auth/login`（Cookie）、原生 `POST /api/v1/auth/mobile/login`（响应含 `refreshToken`）、桌面 PKCE（`/auth/desktop/authorization-codes` → `/auth/desktop/token`） | `client.ts:416,453,434-448`、`desktop-oauth.ts:39-44` |
| 原生 refresh/revoke：`POST /api/v1/auth/{desktop|mobile}/refresh|revoke`，请求体 `{refreshToken}` | `client.ts:230-315` |
| 云电脑/工作区/目录端点与 DTO：`Machine`、`Plan`、`Workspace`、`MachineProvisioningStatus` 等 | `serverAPI/packages/api-client/src/types.ts:87-356` |
| 连接票据：`POST /api/v1/machines/:id/connection-tickets`，`channel ∈ {terminal,rpc,upload,download,search,watch}`，票据 43 字符、单次 | `backend-api.md` §5–§6 |
| Gateway 路径 `/machines/:id/{channel}?ticket=...`；RPC 信封与 `cmp.ts` 契约 | `backend-api.md` §6 |

`serverAPI/` 是公开下游快照，**没有可直接部署的参考后端**；`docs/backend-api.md` 明确“文档与代码不一致时以代码和测试为准”。

### 2.2 tigerAgent 服务端（代码事实）

| 事实 | 出处 |
| --- | --- |
| 所有 `/v1/*`（`/health`、`/version`、`/tls/info` 除外）都要求 `Authorization: Bearer <token>`；失败返回纯文本 `unauthorized` + `WWW-Authenticate`，**不是 JSON** | `internal/server/auth.go:432-450` |
| 错误统一 `{"message": "..."}`；状态码映射集中在 `handleError` | `internal/proto/proto.go:32`、`internal/server/proto.go:1354-1427` |
| JSON 字段统一 snake_case；路径段 kebab-case；query 参数 snake_case | `internal/proto/workspace_files.go`、`internal/server/workspace_files.go:60,80` |
| capability 列表硬编码在 `VersionInfo()` | `internal/backend/backend.go:899-925` |
| 全局数据目录：`filepath.Dir(config.GlobalConfigData())`；SSH 目标特意放 `terminal-targets.json` 而不是 workspace 配置，避免被提交 | `internal/config/load.go:986`、`internal/backend/terminal_targets.go:59-64` |
| 配置文件 0600、目录 0700、原子写是既有惯例 | `internal/server/auth.go:75-88`、`internal/backend/terminal_targets.go:66-99` |
| `terminal` 已有 `local`/`ssh` 两类会话后端；P3 可新增第三种后端复用桌面终端页 | `internal/backend/terminal.go:28-70` |
| 桌面端 HTTP 代理只发 `method/path/body`，**不能带自定义头**；错误以 `HTTP <status> <method> <path>: <body>` 文本抛给 JS | `desktop/src-tauri/src/pages/agent.rs:2695-2758`、`desktop/src-tauri/src/common/agent_http.rs:361-391` |
| 前端错误解析读 `{message}`；能力探测读 `/v1/version.capabilities` | `desktop/src/views/projects/api.js:38-65` |

结论：**幂等键只能走 body；云 401 与 tigerAgent 401 必须可区分（前者带 JSON `code`，后者带 `WWW-Authenticate` 纯文本）**；配置必须放全局数据目录独立文件。

---

## 3. 目标架构

### 3.1 组件与数据流

```
┌──────────────────────────── desktop (JS, 纯 UI) ────────────────────────────┐
│ views/cloud*  ──invoke("agent_http_request")──┐                              │
└────────────────────────────────────────────────┼──────────────────────────────┘
                                                 │ TCP + TLS1.3 + SPKI pin + Bearer
┌────────────────────────────────────────────────▼──────────────────────────────┐
│ tigerAgent server                                                             │
│  internal/server/cloud.go   /v1/cloud/*   (snake_case JSON, 白名单端点)       │
│  internal/backend/cloud.go  门面 + 错误映射                                   │
│  internal/cloud/  ┌───────────────┐   ┌─────────────────┐   ┌──────────────┐  │
│                   │ manager       │──▶│ http client     │──▶│ cloud.json   │  │
│                   │ 会话/刷新单飞  │   │ 超时/限额/脱敏   │   │ 0600 原子写  │  │
│                   └───────┬───────┘   └────────┬────────┘   └──────────────┘  │
└───────────────────────────┼────────────────────┼──────────────────────────────┘
                            │ HTTPS (同机默认 127.0.0.1)                            
                   ┌────────▼────────────────────▼────────┐
                   │ 云 API /api/v1  (serverAPI)          │
                   │  /auth/mobile/*  /machines  /workspaces│
                   └───────────────────────────────────────┘
                   Gateway WSS —— P1 不连接（P3 才由服务端取票建连）
```

### 3.2 模块职责

| 文件 | 职责 |
| --- | --- |
| `internal/cloud/types.go` | 云 wire DTO（camelCase，包内私有）+ 校验常量 |
| `internal/cloud/client.go` | HTTP 客户端：拼 URL、鉴权头、`x-requested-with`、幂等键、超时、响应限额、错误解析 |
| `internal/cloud/session.go` | 会话状态机：登录、导入、登出、access token 缓存、refresh 单飞、401 重试一次 |
| `internal/cloud/store.go` | `cloud.json` 读写：路径、0700/0600、版本、校验、原子替换 |
| `internal/cloud/errors.go` | 哨兵错误：`ErrNotConfigured/ErrAuthRequired/ErrAuthFailed/ErrUnavailable/ErrTimeout/ErrBadResponse/ErrReadOnly…` |
| `internal/backend/cloud.go` | `Backend.Cloud()` 惰性单例；wire → `proto.Cloud*` 映射；把云错误转成哨兵错误 |
| `internal/server/cloud.go` | 26 条路由 handler + swagger 注解 + 入参校验 |
| `internal/proto/cloud.go` | 对外 DTO（snake_case）+ 请求体；`Error` 增加可选 `code` 字段 |
| `internal/server/server.go` | 注册路由；`VersionInfo()` 增加 `cloud_v1` |
| `desktop/src/views/cloud*` | C4：新视图（§6） |

依赖方向：`server → backend → cloud → proto`（`cloud` 只依赖标准库与 `proto`，不反向依赖 backend/server；不引入新第三方依赖，UUID 复用仓库已有实现）。

### 3.3 会话状态机

```
        (无 cloud.json)               登录成功                access 过期 / 401
  ┌───────────────┐   POST /auth/login   ┌───────────┐   自动 refresh（单飞）   ┌───────────┐
  │ 未配置/未登录  │ ───────────────────▶ │ 已登录     │ ◀────────────────────── │ 刷新中     │
  │ CLOUD_AUTH... │                      │ 有 access  │ ──────────────────────▶ │ 轮换 token │
  └───────┬───────┘ ◀─────────────────── └─────┬─────┘   refresh 返回 401/403   └─────┬─────┘
          │           logout / revoke            │                                     │
          │                                      │ 刷新成功后原子写回 cloud.json ◀──────┘
          └────────────── 清除会话（文件保留端点配置）──────────────────────────────────┘
```

- access token **只在内存**；refresh token **只在 `cloud.json`**；进程重启后按需 refresh 一次。
- 刷新失败（401/403/`NO_REFRESH_TOKEN`）= 会话失效：清除文件中的 `session`，之后的业务请求统一返回 `401 CLOUD_AUTH_REQUIRED`，桌面端回登录页。

---

## 4. API 契约（需审核）

### 4.1 通用约定

| 项 | 约定 |
| --- | --- |
| 前缀 | `/v1/cloud`，与现有 `/v1/*` 一样要求 tigerAgent Bearer token |
| 编码 | 请求/响应 `application/json`；字段 **snake_case**；空响应 `204` |
| 错误体 | `{"message": "...", "code": "..."}`（`code` 为 `proto.Error` 新增可选字段，旧客户端忽略） |
| 云错误码 | 云返回的 `error.code`（如 `MACHINE_NOT_FOUND`）原样透传；模块自身错误用 `CLOUD_*` 前缀 |
| 401 语义 | tigerAgent token 错误 = 纯文本 + `WWW-Authenticate`；云会话失效 = JSON `{"code":"CLOUD_AUTH_REQUIRED"}`。桌面据此区分“重连服务端”与“重新登录云账号” |
| 幂等 | 写操作 body 可带 `idempotency_key`（UUID）；服务端转成 `Idempotency-Key` 转发；缺省时服务端生成新 key（**桌面重试必须复用同一个 key**） |
| 超时 | 服务端 → 云：连接 5s，单请求总 30s（`POST /login` 15s）；桌面 → 服务端沿用 Rust 的 180s |
| 不做自动重试 | 仅 401 刷新后重放一次；网络错误/5xx/429 不自动重试（写操作可能扣费/变更资源） |

状态码映射：

| 场景 | HTTP | `code` |
| --- | --- | --- |
| 云返回 400/403/404/409/429 | 同状态码 | 云 `error.code` |
| 云返回 401（刷新一次后仍 401） | 401 | `CLOUD_AUTH_REQUIRED` |
| 登录接口账号/密码错误 | 401 | `CLOUD_AUTH_FAILED` |
| 未写 `cloud.json` / 缺端点 | 503 | `CLOUD_NOT_CONFIGURED` |
| 云不可达、DNS/TLS/连接失败 | 502 | `CLOUD_UNAVAILABLE` |
| 云超时 | 504 | `CLOUD_TIMEOUT` |
| 云响应无法解析/超限 | 502 | `CLOUD_BAD_RESPONSE` |
| 本地入参错误 | 400 | `CLOUD_BAD_REQUEST` |
| 未知 `{id}` 等路径参数 | 400 | `CLOUD_BAD_REQUEST` |

### 4.2 状态、配置与认证

#### 4.2.1 `GET /v1/cloud/status`

不访问云（`probe=1` 时额外探测一次公开端点）。

```json
{
  "configured": true,
  "api_base_url": "http://127.0.0.1:3000",
  "web_base_url": "http://localhost:5173",
  "gateway_ws_url": "ws://127.0.0.1:7444",
  "logged_in": true,
  "user": { "id": "u_...", "email": "a@b.c", "display_name": "Alice" },
  "token_expires_at": "2026-11-17T10:15:00Z",
  "probe": { "reachable": true, "latency_ms": 12 }
}
```

- `configured=false` 时其余字段仍给默认值（`http://127.0.0.1:3000` 等），供桌面展示配置表单。
- `probe` 仅在 `?probe=1` 时出现；探测 `GET {api_base_url}/api/v1/public/plans`，3s 超时，失败时 `{"reachable":false,"error":"..."}`，**不返回 5xx**。
- 永不返回 refresh token / access token。

#### 4.2.2 `PUT /v1/cloud/config`

```json
{
  "api_base_url": "https://api.example.com",
  "web_base_url": "https://app.example.com",
  "gateway_ws_url": "wss://gateway.example.com/gateway"
}
```

- 校验：`http/https`（网关 `ws/wss`）、无 userinfo/query/fragment、长度 ≤ 255、路径由服务端拼接；**非 loopback 主机禁止 `http://`**（防明文令牌外传）。
- 修改 `api_base_url` 会清除当前会话（token 绑定 origin），返回最新 `status`。
- 环境变量覆盖（只读优先级，见 §11 Q4）：`TIGERAGENT_CLOUD_API_BASE_URL`、`TIGERAGENT_CLOUD_WEB_BASE_URL`、`TIGERAGENT_CLOUD_GATEWAY_WS_URL`。

#### 4.2.3 `POST /v1/cloud/auth/login`

```json
{ "email": "a@b.c", "password": "..." }
```

```json
{ "user": { "id": "u_...", "email": "a@b.c", "display_name": "Alice" },
  "token_expires_at": "2026-11-17T10:15:00Z" }
```

- 服务端调云 `POST /api/v1/auth/mobile/login`（响应含 `refreshToken`），保存会话并立即用 `/auth/me` 校验；**密码不落盘、不进日志**。
- 连续失败 5 次 → 该邮箱 30s 内直接返回 `429 CLOUD_AUTH_THROTTLED`（防爆破）。

#### 4.2.4 `POST /v1/cloud/auth/session`（运维兜底，可选）

```json
{ "refresh_token": "<43 字符>", "kind": "mobile" }
```

导入已有 refresh token（云 Web 登录开启验证码/2FA 时使用）；`kind` ∈ `mobile|desktop`，用于决定 revoke 端点。返回 `status`。

#### 4.2.5 `POST /v1/cloud/auth/logout`

调云 `POST /api/v1/auth/{kind}/revoke`（失败不阻断），清除本地会话，`204`。

### 4.3 目录

| 方法 | 路径 | 云端点 |
| --- | --- | --- |
| `GET` | `/v1/cloud/plans` | `GET /api/v1/plans` |
| `GET` | `/v1/cloud/public-plans` | `GET /api/v1/public/plans` |
| `GET` | `/v1/cloud/machine-images?plan_id=...` | `GET /api/v1/machine-images?planId=...` |
| `GET` | `/v1/cloud/egress-lines` | `GET /api/v1/egress-lines` |

```json
// GET /v1/cloud/machine-images
{ "images": [ { "id": "cloud-machine-ubuntu-24.04", "label": "Ubuntu 24.04",
                "version": "24.04", "architecture": "x86_64",
                "description": "Ubuntu 24.04 LTS", "os_id": "ubuntu" } ] }
```

`plans` 元素：`id/code/name/cpu/memory_mb/disk_gb/gpu_type/gpu_count/region/hourly_price_cents/monthly_price_cents/annual_price_cents`。
`egress-lines` 元素：`id/display_name/is_default`。

### 4.4 云电脑

| 方法 | 路径 | 云端点 |
| --- | --- | --- |
| `GET` | `/v1/cloud/machines` | `GET /api/v1/machines` |
| `POST` | `/v1/cloud/machines` | `POST /api/v1/machines` |
| `GET` | `/v1/cloud/machines/{id}` | `GET /api/v1/machines/{id}` |
| `PATCH` | `/v1/cloud/machines/{id}` | `PATCH /api/v1/machines/{id}` |
| `DELETE` | `/v1/cloud/machines/{id}?deletion_quote_id=...` | `DELETE /api/v1/machines/{id}` + body `{deletionQuoteId}` |
| `POST` | `/v1/cloud/machines/{id}/start` | `POST .../start` |
| `POST` | `/v1/cloud/machines/{id}/stop` | `POST .../stop` |
| `POST` | `/v1/cloud/machines/{id}/reboot` | `POST .../reboot` |
| `POST` | `/v1/cloud/machines/{id}/rebuild` | `POST .../rebuild` |
| `POST` | `/v1/cloud/machines/{id}/deletion-quote` | `POST .../deletion-quote` |
| `GET` | `/v1/cloud/machines/{id}/provisioning` | `GET .../provisioning` |
| `POST` | `/v1/cloud/machines/{id}/provisioning/retry` | `POST .../provisioning/retry` |
| `GET` | `/v1/cloud/machines/{id}/events?limit=&before=` | `GET .../events` |
| `GET` | `/v1/cloud/machines/{id}/subscription` | `GET .../subscription` |
| `PATCH` | `/v1/cloud/machines/{id}/subscription` | `PATCH .../subscription` |
| `PUT` | `/v1/cloud/machines/{id}/egress-line` | `PUT .../egress-line` |
| `GET` | `/v1/cloud/machines/{id}/connection` | `GET .../connection` |

`GET /v1/cloud/machines`：

```json
{ "machines": [ {
  "id": "m_...", "name": "dev-1", "slug": "dev-1",
  "region": "cn-east", "cluster": "c1", "cluster_group": null,
  "image_id": "cloud-machine-ubuntu-24.04", "image_label": "Ubuntu 24.04",
  "plan_id": "p_...", "cpu": 4, "memory_mb": 8192, "disk_gb": 100,
  "gpu_type": null, "gpu_count": 0,
  "egress_line_id": "line_default", "egress_line_applied_id": "line_default",
  "lifecycle_status": "running", "power_state": "on",
  "agent_connection_state": "connected",
  "ready_at": "2026-11-17T09:00:00Z",
  "created_at": "2026-11-17T08:50:00Z", "updated_at": "2026-11-17T09:00:00Z"
} ] }
```

`POST /v1/cloud/machines`：

```json
{
  "name": "dev-1",
  "plan_id": "p_base",
  "image_id": "cloud-machine-ubuntu-24.04",
  "egress_line_id": "line_default",
  "ssh_key_ids": ["k_..."],
  "billing_period": "monthly",
  "idempotency_key": "b0c1..."
}
```

响应 `201` + 单个 machine。`PATCH` 只接受 `{"name": "..."}`；`rebuild` 只接受 `{"ssh_key_ids": [...]}`；`egress-line` 只接受 `{"line_id": "...", "idempotency_key": "..."}`。

`DELETE`：`deletion_quote_id` 必填（先 `POST .../deletion-quote` 取得），返回被删除的 machine；下游请求体为 `{"deletionQuoteId": "..."}`。

`GET .../events`：`limit` 默认 50、最大 200；`before` 为游标。

```json
{ "events": [ { "id": "e_...", "event_type": "provisioning.step",
                "payload": { "step": "agent", "status": "completed" },
                "created_at": "2026-11-17T08:58:00Z" } ],
  "next_before": null }
```

`GET .../provisioning`：

```json
{
  "machine_id": "m_...", "operation_id": "op_...", "status": "in_progress",
  "progress": 60, "current_step": "agent",
  "steps": [ { "key": "queued", "status": "completed" },
             { "key": "tenant_resources", "status": "completed" },
             { "key": "instance", "status": "completed" },
             { "key": "boot", "status": "active" },
             { "key": "agent", "status": "pending" },
             { "key": "workspace", "status": "pending" },
             { "key": "ready", "status": "pending" } ],
  "attempt": 1, "max_attempts": 3, "ready": false, "can_open_workspace": false,
  "default_workspace_id": null, "recovery_action": null, "error": null,
  "updated_at": "2026-11-17T08:57:00Z"
}
```

`recovery_action` 必须原样透传（`retry|renew|refund_pending|repurchase|unavailable`），桌面端**不得**自行推断账务状态。

`subscription`：`status/auto_renew/renewal_price_cents/billing_period/renewal_period_days/current_period_start/current_period_end/grace_ends_at/retention_ends_at/trial{status,started_at,trial_ends_at,retention_ends_at}`。
`connection`：`online/agent_version/contract_version/gateway`（`gateway` 只是展示字符串，P1 不用于建连）。
`deletion-quote`：`quote_id/machine_id/quoted_at/expires_at/total_refund_cents/currency/destination/items[]`（`order_id/order_type/description/amount_cents/refunded_cents/refund_cents/service_period_*/used_days/remaining_days`）。

### 4.5 工作区

| 方法 | 路径 | 云端点 |
| --- | --- | --- |
| `GET` | `/v1/cloud/machines/{machine_id}/workspaces` | `GET /api/v1/machines/{machineId}/workspaces` |
| `POST` | `/v1/cloud/machines/{machine_id}/workspaces` | `POST /api/v1/machines/{machineId}/workspaces` |
| `GET` | `/v1/cloud/workspaces/{workspace_id}` | `GET /api/v1/workspaces/{workspaceId}` |
| `PATCH` | `/v1/cloud/workspaces/{workspace_id}` | `PATCH /api/v1/workspaces/{workspaceId}` |
| `DELETE` | `/v1/cloud/workspaces/{workspace_id}?delete_files=true` | `DELETE ...` + `?deleteFiles=true` |
| `GET` | `/v1/cloud/workspaces/{workspace_id}/status` | `GET .../status` |

```json
// workspace
{ "id": "ws_...", "machine_id": "m_...", "name": "app", "path": "/workspace/app",
  "lifecycle_status": "ready", "delete_files_requested": false,
  "delete_files_downgrade_allowed": false, "last_error": null,
  "created_at": "...", "updated_at": "..." }

// POST /v1/cloud/machines/{machine_id}/workspaces
{ "name": "app", "path": "/workspace/app", "mode": "create" }

// GET .../status
{ "state": "available", "canonical_path": "/workspace/app" }
```

`mode` ∈ `create|register`；`state` ∈ `available|missing|not_directory|forbidden|offline`。删除返回 `204`。

### 4.6 列表响应统一包一层对象

所有列表返回 `{ "items名": [...] }`（`machines/plans/images/egress_lines/workspaces/events`），便于后续加分页字段而不破坏契约。

### 4.7 capability

`GET /v1/version` 的 `capabilities` 增加 `cloud_v1`。桌面端缺少该 capability 时整页提示“服务端版本过旧”（与终端页同一模式，见 `desktop/src/views/terminal/api.js:14`）。

---

## 5. 服务端实现要点

### 5.1 `cloud.json`（唯一持久化）

路径：`filepath.Join(filepath.Dir(config.GlobalConfigData()), "cloud.json")`（与 `terminal-targets.json` 同目录；**绝不读取 workspace 配置**）。

```json
{
  "version": 1,
  "api_base_url": "http://127.0.0.1:3000",
  "web_base_url": "http://localhost:5173",
  "gateway_ws_url": "ws://localhost:7444",
  "session": {
    "kind": "mobile",
    "user_id": "u_...",
    "user_email": "a@b.c",
    "user_display_name": "Alice",
    "refresh_token": "<43 字符>",
    "obtained_at": "2026-11-17T09:00:00Z"
  }
}
```

规则：

- 目录 `0700`、文件 `0600`；写临时文件 + `os.Rename` 原子替换（Windows 下先 `Remove` 旧文件由既有工具兜底，按 `terminal_targets` 同款实现）。
- 读取上限 256 KiB；`version != 1` 视为损坏并返回 `ErrNotConfigured`（不猜测迁移）。
- 损坏/权限不足：记 warn（只记路径与原因），不影响服务端其它功能。
- 任何接口都不回显 `session.refresh_token`；`status` 只给用户信息与过期时间。
- 并发保护：进程内 `sync.Mutex`；文件被外部改写不做热加载（重启生效，P1 够用）。

### 5.2 HTTP 客户端

- 直接用 `net/http`，不新增依赖；`http.Transport` 独立实例（不挂 `httpproxy`，见 §11 Q6）：`DialContext` 5s、`TLSHandshakeTimeout` 5s、`ResponseHeaderTimeout` 20s、`IdleConnTimeout` 90s、`MaxIdleConnsPerHost` 8。
- **禁用重定向**（`CheckRedirect` 返回 `http.ErrUseLastResponse`）与 **Cookie jar**；调用方按状态码处理。
- 每次请求带 `Content-Type: application/json`（有 body 时）、`Accept: application/json`、`User-Agent: tigerAgent/<version>`、非安全方法 `x-requested-with: fetch`；鉴权只有 `Authorization: Bearer`，**绝不把 token 放 query**。
- URL 构造：`api_base_url + "/api/v1/..."`，路径段一律 `url.PathEscape`，query 一律 `url.Values`；不接受客户端传入的完整 URL。
- 响应读取 `io.LimitReader` 8 MiB；非 2xx 先解析 `{"error":{"code","message"}}`，解析失败用状态码兜底。
- 日志：只记 `method path status ms`（不含 query 中的 `before` 以外的敏感字段；本模块无敏感 query），**永不记** email 之外的凭据、密码、token、ticket。

### 5.3 刷新与 401 重放

```go
// 伪代码：单飞 + 双检
func (m *Manager) do(ctx, req) (resp, error) {
    tok := m.session.accessTokenValid()
    if tok == "" { tok, err = m.refresh(ctx) }
    resp, err = m.client.do(ctx, req, tok)
    if isCloud401(err) {
        tok2, rerr := m.refresh(ctx)   // 内部 sync.Mutex + refreshInFlight
        if rerr != nil { return nil, cloud.ErrAuthRequired }
        resp, err = m.client.do(ctx, req, tok2)
    }
    return resp, err
}
```

- `refresh` 用 `singleflight` 语义（一个 `*sync.Cond` 或 channel）；6 个并发 401 只发一次 refresh。
- refresh 成功必须**先原子写回新 refresh token**，再更新内存 access token（与云客户端“持久化失败不得使用新 token”的语义一致，见 `client.ts:245-259`）。
- refresh 返回 401/403：清除 `session`，返回 `ErrAuthRequired`。
- 401 重放只做一次；写操作重放前确认幂等键已存在。

### 5.4 DTO 映射

- 云 wire（camelCase）只存在于 `internal/cloud/types.go`，用 `json.Unmarshal` 宽松解码（云新增字段不报错）；**对外**统一映射到 `internal/proto/cloud.go`（snake_case）。
- 时间一律保留云返回的 RFC3339 字符串（不转 `time.Time`，避免时区/精度漂移）。
- `payload`、`layout` 等结构随类型变化的字段用 `json.RawMessage` 透传。
- 枚举（`lifecycle_status`、`power_state`、`agent_connection_state`、`state`、`recovery_action`、`mode`）只做白名单校验，未知值原样透传（与云做滚动升级时不误杀）。
- 请求侧严格：未知字段忽略、必填缺失报 400；`name` 1–64、`path` 绝对值且 ≤ 1024、`idempotency_key` 为 UUID（长度 ≤ 64）。

### 5.5 注册与 capability

```go
// internal/server/server.go installHandler()
mux.HandleFunc("GET /v1/cloud/status", c.handleGetCloudStatus)
mux.HandleFunc("PUT /v1/cloud/config", c.handlePutCloudConfig)
mux.HandleFunc("POST /v1/cloud/auth/login", c.handlePostCloudLogin)
mux.HandleFunc("POST /v1/cloud/auth/session", c.handlePostCloudSession)
mux.HandleFunc("POST /v1/cloud/auth/logout", c.handlePostCloudLogout)
mux.HandleFunc("GET /v1/cloud/plans", c.handleGetCloudPlans)
mux.HandleFunc("GET /v1/cloud/public-plans", c.handleGetCloudPublicPlans)
mux.HandleFunc("GET /v1/cloud/machine-images", c.handleGetCloudMachineImages)
mux.HandleFunc("GET /v1/cloud/egress-lines", c.handleGetCloudEgressLines)
mux.HandleFunc("GET /v1/cloud/machines", c.handleGetCloudMachines)
mux.HandleFunc("POST /v1/cloud/machines", c.handlePostCloudMachines)
mux.HandleFunc("GET /v1/cloud/machines/{id}", c.handleGetCloudMachine)
mux.HandleFunc("PATCH /v1/cloud/machines/{id}", c.handlePatchCloudMachine)
mux.HandleFunc("DELETE /v1/cloud/machines/{id}", c.handleDeleteCloudMachine)
mux.HandleFunc("POST /v1/cloud/machines/{id}/start", c.handlePostCloudMachineStart)
mux.HandleFunc("POST /v1/cloud/machines/{id}/stop", c.handlePostCloudMachineStop)
mux.HandleFunc("POST /v1/cloud/machines/{id}/reboot", c.handlePostCloudMachineReboot)
mux.HandleFunc("POST /v1/cloud/machines/{id}/rebuild", c.handlePostCloudMachineRebuild)
mux.HandleFunc("POST /v1/cloud/machines/{id}/deletion-quote", c.handlePostCloudMachineDeletionQuote)
mux.HandleFunc("GET /v1/cloud/machines/{id}/provisioning", c.handleGetCloudMachineProvisioning)
mux.HandleFunc("POST /v1/cloud/machines/{id}/provisioning/retry", c.handlePostCloudMachineProvisioningRetry)
mux.HandleFunc("GET /v1/cloud/machines/{id}/events", c.handleGetCloudMachineEvents)
mux.HandleFunc("GET /v1/cloud/machines/{id}/subscription", c.handleGetCloudMachineSubscription)
mux.HandleFunc("PATCH /v1/cloud/machines/{id}/subscription", c.handlePatchCloudMachineSubscription)
mux.HandleFunc("PUT /v1/cloud/machines/{id}/egress-line", c.handlePutCloudMachineEgressLine)
mux.HandleFunc("GET /v1/cloud/machines/{id}/connection", c.handleGetCloudMachineConnection)
mux.HandleFunc("GET /v1/cloud/machines/{machine_id}/workspaces", c.handleGetCloudWorkspaces)
mux.HandleFunc("POST /v1/cloud/machines/{machine_id}/workspaces", c.handlePostCloudWorkspaces)
mux.HandleFunc("GET /v1/cloud/workspaces/{workspace_id}", c.handleGetCloudWorkspace)
mux.HandleFunc("PATCH /v1/cloud/workspaces/{workspace_id}", c.handlePatchCloudWorkspace)
mux.HandleFunc("DELETE /v1/cloud/workspaces/{workspace_id}", c.handleDeleteCloudWorkspace)
mux.HandleFunc("GET /v1/cloud/workspaces/{workspace_id}/status", c.handleGetCloudWorkspaceStatus)
```

（上表为最终注册清单，与 §4 一一对应；`handleError` 增加 `cloud.Err* → 状态码` 分支；每个 handler 带 swag 注解并按现有流程重新生成 `internal/swagger`。）

`Backend.VersionInfo()` 增加 `"cloud_v1"`；登出/切换账号不需要重启服务端。

### 5.6 生命周期与错误

- `Backend` 增加惰性 `cloudOnce/cloudMgr`；第一次 `/v1/cloud/*` 请求时 `cloud.Open()` 读取 `cloud.json`，之后常驻。
- `PUT /v1/cloud/config` 直接调用 manager 的 `Reconfigure`（写文件 + 清会话 + 重置 client）。
- 云错误 → 哨兵错误 → `handleError` 映射（§4.1 表）；未识别的云错误保留原 `code` 与 message，状态码按 4xx 透传。
- 云 5xx/网络错误一律 502/504，**绝不伪造成功或空列表**（与云文档“不返回伪造成功结果”的约束一致）。

### 5.7 审计与限流

- 成功写操作记一条 info：`op=cloud.create_machine machine=dev-1 idempotency=<前 8 位> ms=...`；失败记 warn（不含 body）。
- 登录失败计数按 `email` 维度（5 次/30s）；成功清零。计数只在内存，重启清零。
- 不使用 `agent_proxy`：云 API 默认同机；若将来云 API 在远端，再加显式代理配置（§11 Q6）。

---

## 6. 桌面端接入

> C4 可与本方案同期实施，也可等 C1–C3 验收后单独排期。以下约束按当前 Rust 代理能力给出，**不需要改 `desktop/src-tauri/`**。

### 6.1 视图与文件

| 文件 | 内容 |
| --- | --- |
| `desktop/src/index.html` | 底部 TAB 增加「云电脑」（`#/cloud`）；路由表加 `"/cloud": { load: () => import("./views/cloud.js"), nav: "cloud-btn" }` |
| `desktop/src/views/cloud.js` | 视图入口（挂载/卸载/定时器清理） |
| `desktop/src/views/cloud/api.js` | 复用 `agent_http_request`；GET 单飞、错误归类（复用 `projects/api.js` 的 `httpStatus/errorMessage` 模式）；能力探测 `cloud_v1`；`401 CLOUD_AUTH_REQUIRED` 统一跳登录态 |
| `desktop/src/views/cloud/state.js` | 列表/选中机器/轮询状态（稳定态 30s、过渡态 2s、页面隐藏暂停） |
| `desktop/src/views/cloud/login.js` | 登录表单 + 端点配置（折叠“服务端地址”高级项） |
| `desktop/src/views/cloud/detail.js` | 机器详情：provisioning 步骤条、事件时间线、订阅、删除报价 |
| `desktop/src/i18n.js` | 全部文案（中/英） |

### 6.2 交互要点

- 未配置/未登录：显示登录卡；`status.probe` 失败提示“服务端到云 API 不可达”，给出端点编辑入口。
- 列表：卡片/表格展示 `lifecycle_status/power_state/agent_connection_state`；按钮按状态启用（`running` 才能 stop/reboot，`stopped` 才能 start，`provisioning` 只显示进度）。
- 创建向导：plan → image → egress line → 名称 → 确认（明确提示将产生订阅/扣费）；**幂等键在向导开始时生成，重试复用**。
- 删除：先取 deletion-quote，展示退款明细与有效期，确认后带 `deletion_quote_id` 删除。
- 工作区：机器详情内列表 + 创建/改名/删除（删除文件需二次确认 `delete_files=true`）。
- 所有写操作按钮执行期间禁用自己（防重复点击导致双倍创建）。

### 6.3 为什么不改 Rust

`agent_http_request` 已支持任意 method + JSON body（`agent.rs:2695`），新接口全部是普通 JSON 请求；能力/错误/幂等键都在 body 与响应体中表达。因此 C4 只动前端与 i18n，符合仓库“桌面端纯 UI”的既定方向。

---

## 7. 安全与风险

### 7.1 凭据

- 云 refresh token 只存服务端 `cloud.json`（0600）；access token 只在服务端内存；**任何 API 都不回显**。
- 日志脱敏关键字：`password`、`refresh_token`、`access_token`、`ticket`、`Authorization`；`server/logging.go` 只记 method/url/status，模块自身再兜一层。
- 桌面端不需要云凭据；即使桌面端被完全攻破，也只能通过 tigerAgent token 调用白名单端点。

### 7.2 暴露面

- 模块只有一个凭据：tigerAgent bearer token（与现有终端/文件接口同一信任级；token 即完全信任）。
- 不接受客户端传入的 URL/主机/端口；`api_base_url` 只能通过 `PUT /v1/cloud/config`（本机管理员视角）修改。
- 非 loopback 强制 HTTPS/WSS；禁止重定向到其它源；禁止 Cookie。
- 不暴露票据与 Gateway；P1 桌面端无法把服务端变成任意 WebSocket 代理。

### 7.3 计费

`POST /v1/cloud/machines`、`rebuild`、`provisioning/retry`、`egress-line` 可能产生真实资源/费用变更：写操作不自动重试 + 幂等键 + 桌面二次确认。P1 不暴露订单/支付接口，避免账务状态与云不一致。

### 7.4 云契约漂移

`serverAPI` 是快照且无参考后端；云侧字段/枚举可能变化。缓解：wire 层宽松解码、枚举透传、fixture 契约测试（§8.1）、错误码原样透传；改动时同步本文与 `docs/server-api.md`。

### 7.5 会话竞态与多实例

- 单进程内单飞刷新；refresh token 轮换后旧 token 立即失效。
- 两个 tigerAgent 服务端共用同一 `cloud.json`（复制文件/共享数据目录）会互相踢下线；文档明确“一实例一账号一文件”。
- 进程重启期间 access token 丢失，首个请求会 refresh 一次；若云端同时吊销，需重新登录。

### 7.6 可用性

- 云不可达时所有业务端点 502/504，`GET /v1/cloud/status` 仍可用（本地状态），桌面端可展示可诊断的错误。
- 云 API 与服务端同机时默认 `http://127.0.0.1:3000`，不出网卡；远程部署必须配置 HTTPS。

---

## 8. 测试与验收

### 8.1 Go 单测（`go test ./internal/cloud/ ./internal/server/ -run Cloud`）

| 用例 | 断言 |
| --- | --- |
| store：缺失文件 | `configured=false`；不报错 |
| store：权限/原子写 | 文件 0600（Unix）；写失败不破坏旧文件；损坏 JSON → `ErrNotConfigured` |
| 端点校验 | 非 loopback + `http://` 拒绝；带 userinfo/query 拒绝；`ws` 只允许 gateway |
| login | 假云返回 token → 写文件、status 有用户；密码不出现在任何返回/日志 |
| 401 重放 | 假云第一次 401 → refresh → 重放成功；只刷新一次 |
| refresh 单飞 | 10 并发 401 → 假云只收到 1 次 refresh |
| refresh 失效 | refresh 401 → 清 session；业务请求 401 `CLOUD_AUTH_REQUIRED` |
| 错误映射 | 云 404/409/429/500/超时/非 JSON → 对应状态码与 `code` |
| 幂等 | body 带 key → 转发头一致；缺省 → 生成 UUID；重试复用同一 key |
| DTO 映射 | fixture（照抄 `types.ts`）→ snake_case 字段齐全、时间字符串不变 |
| 鉴权隔离 | 无 tigerAgent token → 401 纯文本；有 token + 云未登录 → JSON `CLOUD_AUTH_REQUIRED` |
| capability | `/v1/version` 含 `cloud_v1` |
| 无敏感日志 | 捕获 slog 输出，断言不含 token/password |

### 8.2 真实云联调（部署在云服务器上）

1. `PUT /v1/cloud/config` 指向本机 API；`GET /v1/cloud/status?probe=1` 通。
2. 登录 → 列表 → 创建一台最低配 → 观察 provisioning/events → start/stop/reboot → 删除（quote）。
3. 工作区 create/register/status/rename/delete（含 `delete_files`）。
4. 重启服务端 → 首个请求自动 refresh → 旧 refresh 失效可观察（云端会话列表）。
5. 断开云 API（改错端口）→ 状态/业务端点的错误码与桌面提示。

### 8.3 验收标准

| 编号 | 验收项 |
| --- | --- |
| AC1 | 未配置时 `/v1/cloud/status` 返回 `configured=false`，其它业务端点 503 `CLOUD_NOT_CONFIGURED` |
| AC2 | 登录后桌面端能列出/创建/开关机/删除云电脑，重启服务端无需重新登录 |
| AC3 | 云 token 被吊销后，业务端点返回 401 `CLOUD_AUTH_REQUIRED`，桌面端出现重新登录入口 |
| AC4 | 同一写操作重复提交（同一 `idempotency_key`）云侧只生效一次 |
| AC5 | 日志与 API 响应中不出现 refresh/access token 或密码 |
| AC6 | `go build ./...`、`go test ./internal/cloud/ ./internal/server/ ./internal/backend/` 通过 |
| AC7 | `docs/server-api.md` §14、`AGENTS.md` 索引、swagger 已同步 |

---

## 9. 分阶段与工作量

| 阶段 | 内容 | 端 | 估算 |
| --- | --- | --- | --- |
| S1 | `internal/cloud`：store/session/client/types/errors + 单测 | 服务端 | 3–4 人日 |
| S2 | `proto/cloud.go`、`backend/cloud.go`、`server/cloud.go` 26 端点、capability、swagger、`docs/server-api.md` §14 | 服务端 | 2–3 人日 |
| S3 | 真实云联调 + 错误/轮询细节修正 | 服务端 | 1 人日 |
| **P1 小计** | | **服务端** | **6–8 人日** |
| C4 | 桌面端 `#/cloud` 视图（登录/列表/创建/详情/工作区/i18n） | 桌面端 | 3–5 人日 |
| P2（另行审核） | 端口/分享/快照/CLI 应用/救援会话/Git 导入/工作台布局/账号与通知 | 跨端 | 3–5 人日 |
| P3（另行审核） | Gateway：服务端取票 + `terminal` 通道桥接为现有终端（`kind=cloud`） | 跨端 | 8–12 人日 |
| P4（另行审核） | `rpc`/`upload`/`download`/`search`/`watch` 桥接（云工作区文件浏览/搜索/上传下载） | 跨端 | 6–10 人日 |

---

## 10. 文档同步清单

| 改动 | 必须同步 |
| --- | --- |
| 新增 `/v1/cloud/*`、capability、错误码 | `docs/server-api.md` 新增 §14「云服务接口」；本文 §4；`internal/swagger`（重新生成） |
| 新增 `docs/cloud-integration-plan.md` | 根 `AGENTS.md`「根文档索引」 |
| `internal/config` 不变 | `schema.json` 无需重新生成（不新增配置字段） |
| 桌面端 C4 | `desktop/doc/frontend-architecture.md`（新视图/路由）、`desktop/doc/frontend-agent-conventions.md`（如需共享状态）、`desktop/src/i18n.js` |
| 云契约变化 | 本文 §2/§4 与 `serverAPI/` 引用行同步；`serverAPI/` 本身只读 |

---

## 11. 需审核的决策点

| # | 问题 | 推荐 | 备选/说明 |
| --- | --- | --- | --- |
| Q1 | 登录方式 | **A：服务端调云 `POST /api/v1/auth/mobile/login`**（直接拿 refresh token，无浏览器依赖） | B：桌面 PKCE（服务端生成 verifier、桌面开系统浏览器、回调后交回 code，需云注册新 client/scheme）；C：`/auth/session` 粘贴 refresh token（保留为兜底）。**请云端确认 mobile grant 是否允许本用途/长期使用** |
| Q2 | 模块边界 | **白名单 26 个端点（本文 §4）** | 通用透传 `/v1/cloud/proxy/*`：实现快但暴露全部云 API 与计费接口，不推荐 |
| Q3 | JSON 风格 | **服务端转 snake_case**（与仓库全部现有 API 一致） | 直接透传 camelCase：省映射代码，但与现有契约割裂、云字段直漏前端 |
| Q4 | 端点配置位置 | **`cloud.json`（0600）+ 环境变量覆盖** | 放 `tigerAgent.json`：会被项目配置/提交污染，且 refresh token 不该进主配置 |
| Q5 | 账号数量 | **单账号** | 多账号需要会话表、切换语义与 UI，P2 再评估 |
| Q6 | 是否走 `agent_proxy` | **不走（直连）** | 云 API 默认同机；若远端部署需要代理，再加 `cloud_proxy` 显式配置 |
| Q7 | 计费/订单/钱包/通知 | **P1 不做** | 涉及真实扣费与账务状态，需单独风控/对账设计 |
| Q8 | 端口/快照/CLI/救援 | **P2** | `rescue-sessions` 与 Gateway 有耦合，建议随 P3 |
| Q9 | Gateway 终端 | **P3，服务端桥接进现有终端页（新增 `kind=cloud`）** | 桌面端直连 Gateway：需改 CSP/URL 白名单并在 Rust/JS 实现 `cmp.ts`，跨端成本更高 |
| Q10 | 事件推送 | **P1 轮询；P2 再评估服务端 SSE** | 现有 Rust SSE 转发只支持 `/v1/workspaces/{id}/events`，全局云事件需另立通道 |
| Q11 | 是否加 `options.cloud_enabled` | **不加**（未配置即惰性） | 若需要管理员级关闭，加布尔选项并重新生成 `schema.json` |
| Q12 | 云 API 地址与 tigerAgent 的部署关系 | **支持同机默认 `127.0.0.1:3000`，也允许远程 HTTPS** | 远程时需确认 CORS 不涉及（Go 客户端无 CORS），但需证书/域名可达 |

---

## 附录 A：端点映射总表

| tigerAgent | 云 API | 幂等键 | 备注 |
| --- | --- | --- | --- |
| `GET /v1/cloud/status` | —（`?probe=1` → `GET /api/v1/public/plans`） | — | 本地状态 |
| `PUT /v1/cloud/config` | — | — | 写 `cloud.json` |
| `POST /v1/cloud/auth/login` | `POST /api/v1/auth/mobile/login` | — | Q1 |
| `POST /v1/cloud/auth/session` | — | — | 导入 refresh token |
| `POST /v1/cloud/auth/logout` | `POST /api/v1/auth/{kind}/revoke` | — | 失败不阻断 |
| `GET /v1/cloud/plans` | `GET /api/v1/plans` | — | |
| `GET /v1/cloud/public-plans` | `GET /api/v1/public/plans` | — | 未登录也可探测 |
| `GET /v1/cloud/machine-images` | `GET /api/v1/machine-images?planId=` | — | |
| `GET /v1/cloud/egress-lines` | `GET /api/v1/egress-lines` | — | |
| `GET /v1/cloud/machines` | `GET /api/v1/machines` | — | |
| `POST /v1/cloud/machines` | `POST /api/v1/machines` | ✅ | 可能产生订阅 |
| `GET /v1/cloud/machines/{id}` | `GET /api/v1/machines/{id}` | — | |
| `PATCH /v1/cloud/machines/{id}` | `PATCH /api/v1/machines/{id}` | — | 仅 `name` |
| `DELETE /v1/cloud/machines/{id}` | `DELETE /api/v1/machines/{id}` | — | body 转 `deletionQuoteId` |
| `POST /v1/cloud/machines/{id}/start|stop|reboot|rebuild` | 同名云端点 | rebuild 云侧无 | |
| `POST /v1/cloud/machines/{id}/deletion-quote` | 同名 | — | |
| `GET /v1/cloud/machines/{id}/provisioning` | 同名 | — | |
| `POST /v1/cloud/machines/{id}/provisioning/retry` | 同名 | ✅ | |
| `GET /v1/cloud/machines/{id}/events` | 同名 | — | `limit/before` |
| `GET/PATCH /v1/cloud/machines/{id}/subscription` | 同名 | — | |
| `PUT /v1/cloud/machines/{id}/egress-line` | 同名 | ✅ | |
| `GET /v1/cloud/machines/{id}/connection` | 同名 | — | 只读展示 |
| `GET/POST /v1/cloud/machines/{machine_id}/workspaces` | 同名 | —（云侧无） | |
| `GET/PATCH/DELETE /v1/cloud/workspaces/{workspace_id}` | 同名 | — | 删除支持 `delete_files` |
| `GET /v1/cloud/workspaces/{workspace_id}/status` | 同名 | — | |

## 附录 B：代码位置索引

| 用途 | 位置 |
| --- | --- |
| 路由注册 | `internal/server/server.go:200-323` |
| 错误映射/JSON 工具 | `internal/server/proto.go:1354-1427` |
| bearer 鉴权与公开路径 | `internal/server/auth.go:432-461` |
| capabilities | `internal/backend/backend.go:899-925` |
| 全局数据目录 | `internal/config/load.go:986-1006` |
| 独立配置文件先例（权限/校验/原子写） | `internal/backend/terminal_targets.go:59-200` |
| 终端后端扩展点（P3 参考） | `internal/backend/terminal.go:28-70`、`internal/terminal/` |
| 桌面 HTTP 代理（无自定义头） | `desktop/src-tauri/src/pages/agent.rs:2695-2758`、`desktop/src-tauri/src/common/agent_http.rs:361-391` |
| 前端错误/能力探测 | `desktop/src/views/projects/api.js:38-65` |
| 云契约（只读） | `serverAPI/docs/backend-api.md`、`serverAPI/packages/api-client/src/client.ts`、`types.ts`、`serverAPI/packages/client-contracts/src/cmp.ts` |
