# TCP 传输安全设计：TLS 1.3 + Ed25519 双向认证

> 状态：**已实现（v0.6）** — 服务端/CLI/Go 客户端/桌面端均已完成；桌面端**默认不打包服务端**，设备身份本机自签；基础单测与端到端用例全绿
>
> 范围：`server` 模式在 `tcp://` 传输下为远程客户端（首要目标是 `desktop/` 桌面端）提供加密与双向身份认证
>
> 相关源码（服务端）：`internal/server/server.go`、`internal/server/socket.go`、`internal/server/net_windows.go`、`internal/server/net_other.go`、`internal/cmd/server.go`、`internal/config/load.go`、`internal/client/client.go`、`internal/proto/version.go`
>
> 相关源码（桌面端）：`desktop/src-tauri/src/common/agent_http.rs`、`desktop/src-tauri/src/pages/agent.rs`、`desktop/src-tauri/src/common/types.rs`、`desktop/src-tauri/src/app_state.rs`、`desktop/src-tauri/Cargo.toml`、`desktop/src/views/settings.js`、`desktop/src/i18n.js`
>
> 关联文档：`docs/server-api.md`、`desktop/doc/admAgent-server.md`、`desktop/doc/rust-backend.md`
>
> **变更记录**
>
> - v0.1：TLS + SPKI pinning；客户端认证可选 token 或 mTLS。
> - v0.2：**取消 token**。客户端与服务端一律使用 **Ed25519 签名（客户端证书）** 完成双向认证，应用层不再有任何凭据；新增配对/撤销流程、mTLS 下禁用会话恢复的约束。
> - v0.3：按**仓库中真实存在的桌面端实现**（Tauri v2 + Rust hyper 本地传输）重写 §11，补齐桌面端传输改造、设备密钥、pin 存储、配对 UX、错误分类与文件级改动清单；修正三处与代码不符的设计：① mTLS 下 `/v1/tls/info` 无法用于首连指纹发现（§9.3/§11.5）；② 客户端不得"先发明文再改 TLS 重试"（§15.2）；③ 桌面端 `AgentTransport::default_host()` 被 11 处硬编码调用，远程模式前必须先收敛（§11.2/§11.10）。
> - v0.4：明确桌面端**两种启动模式**——同机 `local`（不走 TCP、不需要 TLS）与异机 `remote`（服务端在远程，桌面端只是操作界面，工作目录/数据全在服务端），并新增**自动识别算法**（§11.2.2–11.2.3）与**远程模式能力边界**（§11.2.4：配置写入只能走 `config/set`、禁用本机目录选择与启停按钮、硬件信息必须标注本机、附件只能 base64 内联）。
> - v0.5：**按本文完成开发**。新增 `internal/server/tls.go`、`clientauth.go`、`conn_track.go`、`tls_handlers.go`；`internal/cmd/tls.go`、`clients.go`、`device.go`；`internal/client/tls.go`；桌面端 `common/agent_http.rs`（Tcp+TLS）、`common/device_identity.rs`、`common/server_mode.rs`、设置页 4 个命令 + 「服务端连接」面板。与设计稿的三处实现偏差列入 §18：`pair --qr` 只输出配对 URI（仓库无二维码编码依赖）；桌面端设备身份由内置 sidecar 的 `device` 子命令生成（不在 Rust 里再引证书签发库）；远程撤销通过轮询 `clients.json` 跨进程生效。
> - v0.6：**桌面端默认不打包服务端**（`tauri.conf.json` 去掉 `bundle.externalBin` 与 prepare 钩子，CI 不再 checkout `adm-binaries`）。连带调整：设备身份改由本机 rcgen 自签（不再调用 sidecar 的 `device` 子命令）；`local` 模式改为「程序目录 → PATH」发现用户自行安装的 `admAgent`/`tigerAgent`，都没有且本机无已运行 server 时报错并引导改用远程模式。

---

## 目录

- [1. 背景与问题](#1-背景与问题)
- [2. 目标与非目标](#2-目标与非目标)
- [3. 概念澄清：Ed25519 与 TLS 的分工](#3-概念澄清ed25519-与-tls-的分工)
- [4. 威胁模型](#4-威胁模型)
- [5. 方案选型与决策记录](#5-方案选型与决策记录)
- [6. 总体设计](#6-总体设计)
- [7. 证书与密钥生命周期](#7-证书与密钥生命周期)
- [8. 双向 Ed25519 认证](#8-双向-ed25519-认证)
- [9. 配置与 CLI 接口](#9-配置与-cli-接口)
- [10. 代码实现清单](#10-代码实现清单)
- [11. 桌面客户端接入规范（Tauri / Rust）](#11-桌面客户端接入规范tauri--rust)
- [12. 安全约束与已知限制](#12-安全约束与已知限制)
- [13. 测试计划](#13-测试计划)
- [14. 性能评估](#14-性能评估)
- [15. 兼容性与迁移](#15-兼容性与迁移)
- [16. 里程碑](#16-里程碑)
- [17. 待审核决策点](#17-待审核决策点)
- [18. 实施状态（v0.5）](#18-实施状态v05)
- [附录 A：错误码](#附录-a错误码)
- [附录 B：验证命令与远程部署清单](#附录-b验证命令与远程部署清单)

---

## 1. 背景与问题

### 1.1 现状

server 模式当前是一个标准的 `net/http` 服务（`internal/server/server.go:157`）：

```go
var p http.Protocols
p.SetHTTP1(true)
p.SetUnencryptedHTTP2(true)
```

- 传输层：Unix socket / Windows 命名管道 / **TCP 明文**
- 应用层：**无任何鉴权**，`/v1/*` 全部匿名可访问
- 监听地址来自 `--host`，可以绑 `0.0.0.0`

### 1.2 风险

一旦用 `--host tcp://0.0.0.0:18471` 暴露，攻击者无需任何凭据即可：

| 风险 | 触发端点 | 后果 |
|------|----------|------|
| 远程执行命令 | `POST /v1/workspaces/{id}/agent/sessions/{sid}/shell` | 以当前用户身份任意执行 |
| 读写用户文件 | agent 工具链、`/v1/workspaces/{id}/filetracker/*` | 信息泄露 / 文件篡改 |
| 窃取 API Key | `GET /v1/workspaces/{id}/providers`、`/v1/config` | 第三方模型账号被盗 |
| 明文窃听 | 全部请求与 SSE 事件 | 对话内容、代码、附件全裸奔 |
| 中间人篡改 | 全部请求 | 篡改工具调用参数或返回结果 |
| 仿冒客户端 | 任意 `/v1/*` | 多终端场景下无法区分来源 |

`unix` / `npipe` 依靠文件系统权限（0600 / 用户级管道 ACL）提供保护，问题不突出；**TCP 是唯一需要补安全层的地方**。

### 1.3 现状小结

> 加密解决"别人看不到"，认证解决"别人进不来"。当前两者都缺。

---

## 2. 目标与非目标

### 2.1 目标

1. TCP 传输下的机密性与完整性（抗窃听、抗篡改）。
2. **服务端**身份可验证：Ed25519 自签证书 + 客户端 SPKI pinning，不需要 CA、域名、公网。
3. **客户端**身份可验证：**Ed25519 客户端证书 + 服务端公钥白名单**，不使用 token、不使用口令。
4. 认证发生在 TLS 握手阶段，未授权设备进不到 HTTP 层（默认拒绝）。
5. 零外部依赖（仅 Go 标准库），不改变现有 REST/SSE 协议语义。
6. **桌面端（`desktop/`，Tauri v2 + Rust）为第一目标客户端**：在现有 hyper 连接器上新增一个 TCP+TLS 变体，`send` / `stream_get` / `health_check` 的调用方零改动；桌面端**默认不打包服务端**，本地模式连接用户自行安装的服务端（unix socket / named pipe，不做 TLS）。
7. **两种启动模式自动识别**：同机（服务端 + 桌面端在同一操作系统）走本地传输、不加密；异机（服务端在远程服务器）走 TCP + TLS + 双向认证，桌面端降为纯操作界面，工作目录与数据全部留在服务端。识别过程不得用明文探测，也不得跨模式自动回退（§11.2）。

### 2.2 非目标

- 不提供 token / 口令 / API Key 形式的客户端认证（已明确取消）。
- 不替代 WireGuard / Tailscale 之类网络层方案（见 §12.5）。
- 不做应用层"信封加密"或"每请求签名"协议（理由见 §8.2）。
- 不引入公共 CA / ACME / 域名体系。
- 不做 `unix` / `npipe` 的 TLS（本地传输由 OS 权限覆盖，见 §12.6）。

---

## 3. 概念澄清：Ed25519 与 TLS 的分工

| | Ed25519 | TLS 1.3 |
|---|---|---|
| 层次 | 密码原语（签名算法 EdDSA） | 安全传输协议 |
| 职责 | 用私钥签名、公钥验证，证明"这条消息由持有该私钥的一方发出" | 密钥协商、对称加密与完整性、握手编排、算法协商、证书交换与校验入口 |
| 是否加密数据 | **否** | 是（AES-GCM / ChaCha20-Poly1305） |
| 本项目中的用途 | 服务端证书（客户端 pin）+ 客户端证书（服务端白名单） | 全部加解密、握手流程、Ed25519 签名的验证时机 |

**Ed25519 如何真正参与"签名认证"**：TLS 1.3 握手最后一步，客户端用自己证书对应的私钥对握手 transcript 签名（`CertificateVerify`），服务端用客户端证书里的公钥验证该签名。这个签名验证就是"Ed25519 签名认证"，由 TLS 标准流程完成，**无需自研挑战应答协议**。

结论：Ed25519 提供身份与签名，TLS 提供加密与握手编排，两者组合即"双向 Ed25519 认证 + 全程加密"。

---

## 4. 威胁模型

| # | 威胁 | 缓解措施 | 本方案是否覆盖 |
|---|------|----------|----------------|
| T1 | 同网段被动窃听（明文抓包） | TLS 1.3 全程加密 | ✅ |
| T2 | 主动中间人（ARP/DNS 欺骗、透明代理） | 服务端 Ed25519 证书 + SPKI pinning | ✅ |
| T3 | 未授权设备连接 | Ed25519 客户端证书 + 服务端白名单（握手期拒绝） | ✅ |
| T4 | 攻击者重放历史流量 | TLS AEAD + 每连接独立密钥；禁用 0-RTT | ✅ |
| T5 | 服务端私钥泄露 | 私钥 0600 / 用户级 ACL，仅存本地；支持轮换 | ✅ |
| T6 | 客户端私钥被复制到另一台设备 | 私钥存 OS Keychain（不可导出优先）；白名单按 SPKI 绑定，复制私钥文件才可能冒用 | ⚠️ 取决于客户端存储 |
| T7 | 本机其他用户读取证书/私钥 | 数据目录 0700、私钥 0600 | ✅ |
| T8 | 攻击者拿到旧的会话票据绕过认证 | **启用客户端认证时禁用会话票据**（§12.2） | ✅ |
| T9 | 恶意服务端冒充（客户端连错地址） | 指纹不匹配即硬失败，不回退明文 | ✅ |
| T10 | 降级攻击（诱导客户端走明文） | 服务端 `tcp` 默认要求 TLS；客户端无"无认证"代码路径 | ✅ |
| T11 | 已配对的设备丢失/被盗 | `tigerAgent pair --revoke <fp>` 立即撤销并断开既有连接（§8.6） | ✅ |

---

## 5. 方案选型与决策记录

### 5.1 候选方案

| 方案 | 加密 | 服务端身份 | 客户端身份 | 依赖 | 实现风险 |
|------|------|-----------|-----------|------|----------|
| A0 现状（明文 + 无鉴权） | ❌ | ❌ | ❌ | 无 | — |
| A1 仅加 Token（无 TLS） | ❌ | ❌ | ⚠️ 可复制 | 无 | 低，但 T1/T2 未解决，**已废弃** |
| A2 TLS + Token | ✅ | ✅ | ⚠️ 可复制 | 仅 stdlib | 低，**已废弃（用户决策：不用 token）** |
| **B 自签 Ed25519 双向证书 + TLS 1.3 + SPKI pin/白名单** | ✅ | ✅ | ✅ 私钥不出设备 | 仅 stdlib | **低** |
| C 公共 CA（Let's Encrypt） | ✅ | ✅ | ✅ | 需域名 + 公网 | 中，部署成本高 |
| D 自定义 Noise_IK / 自研挑战应答 | ✅ | ✅ | ✅ | 仅 stdlib | **高**：自己实现握手/分帧/重协商/重放防护 |

### 5.2 决策：采用 B，双向都用 Ed25519 证书

理由：

1. **零依赖**：`crypto/tls`、`crypto/ed25519`、`crypto/x509` 全在标准库。
2. **不需要 CA**：服务端自签 + 客户端 pin；客户端自签 + 服务端白名单。两端互信锚点都是"公钥指纹"。
3. **Ed25519 签名即认证**：TLS 的 `CertificateVerify` 就是客户端私钥对握手 transcript 的 Ed25519 签名，服务端验证通过才继续握手——不自研协议（见 §8.2）。
4. **默认拒绝**：未配对设备在 TLS 阶段就被拒绝，HTTP 层不存在匿名入口。
5. **客户端成本低**：桌面端（Rust）rustls 的 `with_client_auth_cert` + 自定义 verifier 即可完成"出示客户端证书 + pin 服务端"；Go 侧用 `tls.Config.Certificates` + `VerifyConnection`。均为各自生态的一等公民，无需自研协议（具体落地见 §11.3）。
6. **协议无侵入**：REST/SSE 语义、路由、proto 结构全部不变。

### 5.3 为什么不选 D（自研握手）

- 运行时性能与 B 基本持平（同为 AEAD，AES-GCM 走 AES-NI 达 GB/s 级；每帧开销仅差 1 字节）。
- 握手性能差距小于测量噪声（都是 1-RTT、2 次 ECDH + 1 次签名）。
- 但 D 要自己实现状态机、分帧、nonce 管理、重放窗口、密钥更新，**任何一处实现错误都会造成静默失效的安全**；且桌面客户端要照抄同一套握手。
- B 免费获得经审计的握手、证书交换、签名验证与密钥更新。

> 结论：性能不是决策因子，**正确性成本才是**。

---

## 6. 总体设计

### 6.1 分层

```
┌─────────────────────────────────────────────┐
│ 应用层：REST /v1/*  + SSE /events           │  ← 不变，无凭据逻辑
├─────────────────────────────────────────────┤
│ 传输层：HTTP/1.1 (+ 可选 h2 via ALPN)        │
├─────────────────────────────────────────────┤
│ 安全层：TLS 1.3 双向 Ed25519 证书认证        │  ← 新增
├─────────────────────────────────────────────┤
│ net.Listener：tcp / unix / npipe             │  ← 不变
└─────────────────────────────────────────────┘
```

### 6.2 行为矩阵

| host scheme | TLS 默认 | 客户端认证 | 说明 | 桌面端对应 |
|-------------|----------|-----------|------|------------|
| `unix` | off | off | OS 文件权限（socket 文件 0600） | `AgentTransport::Unix`（默认模式） |
| `npipe` | off | off | Windows 用户级管道 ACL | `AgentTransport::NamedPipe`（默认模式） |
| `tcp://127.0.0.1:*` | on | **Ed25519 客户端证书** | 环回也加密，防同机其他用户嗅探 | 远程模式；桌面端不主动 spawn 环回 server |
| `tcp://<非环回地址>` | **on（强制）** | **Ed25519 客户端证书** | 需显式 `--tls=off --allow-plaintext-tcp` 才允许明文 | 远程模式（跨机器 / 内网） |

> 桌面端只有"本地服务端"（无 TLS）与"远程服务端"（强制 TLS + mTLS）两种模式，没有"环回 TCP"这一档：需要加密就不该在本机跑 TCP，直接走 unix/npipe 更安全也更快（§11.2）。两种模式由桌面端**自动识别**，但识别结果一旦确定就不中途切换（§11.2.2）。

### 6.3 连接建立时序

```mermaid
sequenceDiagram
    participant U as 用户
    participant S as tigerAgent server
    participant C as 桌面客户端

    Note over C: 首次启动：生成 Ed25519 密钥 + 自签客户端证书
    Note over S: 首次启动：生成 Ed25519 密钥 + 自签服务端证书
    C->>U: 显示本设备指纹 sha256:xxxx
    U->>S: tigerAgent clients 查看待配对 → tigerAgent pair --approve <fp>
    C->>S: TCP connect
    C->>S: ClientHello (TLS1.3, ALPN)
    S->>C: ServerHello + Certificate(自签 Ed25519) + CertificateVerify + Finished
    C->>C: 计算 SPKI SHA-256 与本地 pin 比对（不符 → 硬失败）
    S->>C: CertificateRequest
    C->>S: Certificate(自签 Ed25519) + CertificateVerify(对 transcript 的 Ed25519 签名)
    S->>S: 验证签名 → 计算 SPKI → 与白名单比对（未命中 → 终止握手）
    C->>S: GET /v1/workspaces
    S->>C: 200 OK
```

### 6.4 TLS 参数

| 参数 | 值 | 理由 |
|------|-----|------|
| MinVersion / MaxVersion | TLS 1.3 | 只允许 1.3，避免降级 |
| 证书密钥类型 | Ed25519（两端） | 体积小、签名快、无专利 |
| ClientAuth | `tls.RequireAnyClientCert` + 自定义白名单校验 | 白名单即信任锚，不需要客户端 CA |
| SessionTicketsDisabled | **true（启用客户端认证时）** | 恢复的会话不再验证客户端证书，会让撤销失效（§12.2） |
| 0-RTT / early data | 禁用 | 抗重放 |
| NextProtos | 不手工设置 | `adjustNextProtos` 按 `http.Server.Protocols` 自动生成；手工设置会被覆盖/过滤 |

> 注意：现有 `installHandler()` 只开启了 `SetHTTP1` 与 `SetUnencryptedHTTP2`。启用 TLS 后必须额外 `p.SetHTTP2(true)` 才能协商 h2，否则 ALPN 里没有 `h2`。

---

## 7. 证书与密钥生命周期

### 7.1 文件布局

存储根目录：`filepath.Join(config.GlobalWorkspaceDir(), "tls")`
（Windows：`%LOCALAPPDATA%\tigerAgent\tls\`；Linux/macOS：`$XDG_DATA_HOME/tigerAgent/tls/` 或 `~/.local/share/tigerAgent/tls/`）

| 文件 | 内容 | 权限 |
|------|------|------|
| `server.key` | 服务端 Ed25519 私钥（PKCS#8 DER） | 0600 |
| `server.crt` | 服务端自签证书（DER） | 0644 |
| `clients.json` | 已配对客户端公钥白名单（SPKI 指纹 + 名称 + 配对时间 + 最近连接） | 0600 |
| `pending.json` | 待配对客户端指纹（握手被拒时记录，含来源地址、时间，TTL 24h） | 0600 |

目录权限 `0700`。**不保存任何 token、口令或共享密钥。**

### 7.2 证书内容

服务端：

```text
Subject:      CN=tigerAgent
SANs:         DNS:tigerAgent.local, DNS:localhost, IP:127.0.0.1, IP:::1, IP:<--host 中的 IP>
SerialNumber: 随机 128-bit
NotBefore:    生成时间 - 5min（容忍时钟偏差）
NotAfter:     生成时间 + 3650 天
KeyUsage:     DigitalSignature
ExtKeyUsage:  ServerAuth
BasicConstraints: CA=false
SignatureAlgorithm: PureEd25519
```

客户端（由客户端自己生成，不应由服务端签发）：

```text
Subject:      CN=<设备名，例如 MacBook-Pro>（仅用于展示）
KeyUsage:     DigitalSignature
ExtKeyUsage:  ClientAuth
BasicConstraints: CA=false
SignatureAlgorithm: PureEd25519
有效期:        3650 天（或不过期）
```

`san` 里的 `tigerAgent.local` 只是给客户端一个固定 SNI；**真正的服务端身份校验靠 SPKI pin**，用 IP / 域名 / 反代地址连接都不影响安全性。

### 7.3 指纹定义

```
fingerprint = "sha256:" + base64url_nopad(SHA256(cert.RawSubjectPublicKeyInfo))
```

- 用 **SPKI**（公钥信息）而不是整张证书 DER：换证不换钥时指纹不变。
- 与 ssh-ed25519 指纹风格一致，便于用户口头核对。
- 展示示例：`sha256:3q2-7wq0kKz0Yb6Nq1m_XJ0r6cQdP1sT4vY8uH2jL5o`
- 服务端与客户端都需实现**完全相同**的计算方式（这是唯一需要跨语言对齐的算法约定）。

### 7.4 生成时机

- 服务端启动时检查 `server.key` + `server.crt`：缺失或过期则自动生成，无需手动申请。
- 私钥存在但证书丢失 → 用原私钥重签（指纹不变，客户端无需重新配对）。
- 私钥损坏 → 生成新密钥，指纹变化，客户端首次连接会进入"指纹变更"流程（§11.4），**所有客户端需重新配对**。
- 强制重新生成：`tigerAgent --tls-regenerate --yes`。

### 7.5 轮换流程

1. 默认 10 年，不自动轮换（避免无人值守环境意外中断）。
2. 到期前 30 天启动日志告警。
3. 只换证书、保留密钥：指纹不变，两端零影响。
4. 换密钥：服务端指纹变化 → 所有客户端重新配对；客户端换密钥 → 服务端删除旧白名单项并重新配对。

---

## 8. 双向 Ed25519 认证

### 8.1 模型

| 方向 | 身份凭据 | 验证方 | 信任锚 |
|------|----------|--------|--------|
| 服务端 → 客户端 | 服务端自签 Ed25519 证书 | 客户端 | 客户端本地保存的 SPKI pin（首次由用户确认） |
| 客户端 → 服务端 | 客户端自签 Ed25519 证书 | 服务端 | 服务端 `clients.json` 白名单（配对时写入） |

两端都不需要 CA、不需要联网、不需要共享秘密。

### 8.2 为什么这就是"Ed25519 签名认证"

TLS 1.3 握手对客户端证书的处理分两步：

1. 服务端发 `CertificateRequest`（`ClientAuth != NoClientCert`）；
2. 客户端发 `Certificate` + **`CertificateVerify`** —— 后者是客户端用证书对应私钥对握手 transcript 的签名；
3. 服务端用客户端证书里的公钥验证该签名。**签名验证通过 ⇔ 客户端确实持有私钥**；随后服务端再比对公钥是否在白名单中 ⇔ 这是**已授权**的设备。

因此不需要再做应用层"挑战-应答"（`GET /challenge` + 每请求签名）或 token 校验：

| 自研挑战应答 / token | 本方案 |
|---|---|
| 需要额外端点、nonce 缓存、时钟偏移处理、重放窗口 | TLS 标准流程，零自研 |
| 每请求一次签名/比较，漏挂一个路由就是漏洞 | 握手期一次性判定，HTTP 层无匿名入口 |
| 签名载荷要自己设计（metric/path/body hash），易漏字段被重放 | transcript 覆盖整个握手，标准做法 |
| 需要在 unix socket 上也实现一遍 | 只在 TCP 生效，本地传输沿用 OS 权限 |

> 若后续确有“每请求可审计签名”的需求（例如多用户共享一个 server），可在 TLS 之上再加一层请求签名；但那是**审计**需求，不是认证需求，不进 M1–M5。

### 8.3 客户端密钥与设备指纹

- 客户端首次启动生成 Ed25519 密钥：32 字节 seed。
- 存储优先级：OS Keychain / Windows Credential Manager / libsecret（标记不可导出）> 应用私有目录 0600 文件（`~/.config/<client>/device.key`）。
- 自签客户端证书（§7.2），DER 与私钥一起保存。
- 设备指纹 = 客户端证书 SPKI 指纹（§7.3），UI 上显示前 8 位 + 复制完整值。
- 私钥丢失 = 设备身份丢失 → 重新配对；服务端侧旧条目由用户手动撤销。

### 8.4 配对流程

**方式 1：待配对列表 + 显式批准（默认，最安全）**

1. 客户端首次连接 → TLS 握手进行到客户端证书，服务端发现指纹不在白名单：
   - 记录到 `pending.json`（指纹、来源 IP、时间）；
   - 服务端日志：`client certificate not paired fp=sha256:xxxx from=192.168.1.30:51234`；
   - 握手中止，客户端收到 TLS 错误。
2. 客户端 UI 提示："本设备指纹 `sha256:xxxx`，请在服务端执行 `tigerAgent pair --approve sha256:xxxx`"。
3. 用户在服务端执行 `tigerAgent clients`（同时列出已配对与待配对）→ `tigerAgent pair --approve <fp> [--name "MacBook-Pro"]`。
4. 客户端重试 → 成功。

**方式 2：配对窗口（便捷，需显式开启）**

```bash
# 打开 5 分钟窗口；窗口内未知证书不会握手中止，而是被记录并放行到"待批准"状态？
# 否：窗口内的未知证书直接视为已批准（auto-approve），结束后自动关闭。
tigerAgent pair --window 5m --auto-approve
```

- 仅建议在受信网络下的首次部署使用；`--auto-approve` 必须显式给出，且默认只允许环回/私有网段来源。
- 窗口状态在内存中，重启即失效；期间批准的设备仍然写入 `clients.json`。

**方式 3：离线导入（企业批量）**

```bash
tigerAgent pair --import ./client.crt --name "build-agent-01"
```

直接读取客户端证书、计算 SPKI、写入白名单，适用于镜像预置/无人值守部署。

**方式 4：配对 URI / 二维码（便捷分发，不含秘密）**

```bash
tigerAgent pair --qr --addr tcp://192.168.1.20:18471
# 输出 tigerAgent://pair?addr=tcp%3A%2F%2F192.168.1.20%3A18471&fp=sha256%3A3q2-7wq0...
# 同时在终端渲染二维码
```

- URI 里只有**公开信息**（地址 + 服务端 SPKI 指纹），可以贴到聊天窗、放进部署文档或渲染成二维码；
- 终端用户把它粘贴进桌面端设置页即可自动填写地址与 pin（桌面端不需要摄像头/解码依赖，§11.5）；
- **不包含任何授权信息**：扫到/粘贴 URI 只是省掉手输，真正的授权仍然走 `pair --approve`（方式 1）。

### 8.5 白名单文件

```json
{
  "version": 1,
  "clients": [
    {
      "fingerprint": "sha256:3q2-7wq0kKz0Yb6Nq1m_XJ0r6cQdP1sT4vY8uH2jL5o",
      "name": "MacBook-Pro",
      "paired_at": "2026-11-13T10:20:30Z",
      "last_seen": "2026-11-13T10:31:02Z",
      "last_addr": "192.168.1.30:51234"
    }
  ]
}
```

- 写入使用原子替换（临时文件 + rename），避免并发写坏。
- `last_seen` 在握手成功后异步更新（每设备最多每分钟写一次，减少磁盘 IO）。
- 白名单为空时 **不** 表示"允许所有"——空白名单表示"没有设备被授权"，与安全默认一致。

### 8.6 撤销

```bash
tigerAgent pair --revoke sha256:xxxx [--drop-connections]
```

- 对**新握手**立即生效（下次连接即失败）。
- 对**已建立的连接**：默认不主动断开（符合直觉的"撤销"应即时生效，故建议实现 `--drop-connections`，服务端遍历活跃连接、比对连接上记录的客户端指纹后 `Close()`）。
- **会话恢复是例外**：若启用了会话票据，被撤销的客户端可用旧票据恢复而不重新验证证书。因此启用客户端认证时**必须 `SessionTicketsDisabled = true`**（§12.2），代价是每次连接都做完整 1-RTT 握手。

### 8.7 实现要点

```go
// 服务端 TLS 配置
cfg := &tls.Config{
	MinVersion:             tls.VersionTLS13,
	MaxVersion:             tls.VersionTLS13,
	Certificates:           []tls.Certificate{serverCert},
	ClientAuth:             tls.RequireAnyClientCert, // 只要"提供了证书"，是否可信由回调判定
	SessionTicketsDisabled: true,                     // 否则撤销对恢复连接无效
	VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
		if len(raw) == 0 {
			return ErrNoClientCert
		}
		cert, err := x509.ParseCertificate(raw[0])
		if err != nil {
			return fmt.Errorf("parse client certificate: %w", err)
		}
		if _, ok := cert.PublicKey.(ed25519.PublicKey); !ok {
			return ErrClientKeyNotEd25519
		}
		if !hasClientAuthEKU(cert) {
			return ErrClientCertMissingEKU
		}
		fp := SPKIFingerprint(cert)
		if !store.IsPaired(fp) {
			store.recordPending(fp) // 落 pending.json + 日志，便于用户批准
			return fmt.Errorf("%w: %s", ErrClientNotPaired, fp)
		}
		return nil
	},
}
```

关键点：

- `RequireAnyClientCert` 只保证"客户端发了证书"，**不做链校验**；信任判定完全在 `VerifyPeerCertificate` 中，代码评审必须确认**没有任何提前 return nil 的分支**。
- 只接受 Ed25519 公钥（`cert.PublicKey.(ed25519.PublicKey)` 类型断言），拒绝 RSA/ECDSA 客户端证书，保持算法统一。
- 校验 `ExtKeyUsageClientAuth`：否则某些客户端库（rustls）会拒绝使用不合规证书，另一些则可能把"服务端证书"误当客户端证书发送。
- 客户端身份的持有证明由 TLS 的 `CertificateVerify` 完成，回调中**不需要**再验签。
- 应用层无中间件、无 `Authorization` 头；`identity`（指纹）通过 `r.TLS.PeerCertificates` 或 `ConnContext` 注入日志上下文即可。

### 8.8 设备密钥丢失后的重新配对

前提：设备身份就是私钥，**没有恢复码、没有找回通道**（有意为之，见 Q9）。私钥丢失 = 身份丢失，只能重新配对；系统不会因为"设备名相同"或"IP 相同"就自动信任新密钥。

**推荐流程：显式原子替换**

1. 客户端启动时检测私钥异常（文件不存在 / 解析失败 / 与本地证书不匹配）→ 生成新的 Ed25519 密钥与新的自签客户端证书，清除本地旧客户端证书与设备信息。
   - **保留**服务端 pin（服务端身份没变），不需要重新核对服务端指纹。
2. 客户端展示新指纹，并提示"本设备曾配对，服务端需要执行 `--replace` 替换旧身份"。
3. 服务端 `tigerAgent clients` 同时可见两条记录：
   - 旧指纹（带 `last_seen`，可看出失联时间）
   - 待配对的新指纹（来自同一设备名 / 同一网段）
4. 管理员确认后**原子替换**：

   ```bash
   tigerAgent pair --approve sha256:new --name "MacBook-Pro" --replace sha256:old
   ```

   `--replace` 语义：白名单新增 `sha256:new`、删除 `sha256:old`、继承 `paired_at`/`name`、写审计日志。原子性保证不存在"新旧并存"的窗口。
5. 客户端重试 → 连接成功。其他已配对设备不受影响。

**只批准不删旧条目（不推荐）**：`--approve` 会新增一条记录，旧记录继续留在白名单。若旧密钥是"丢失"，它只是一条死记录；若旧密钥实际落在他人手里，它仍是**有效凭据**。因此默认建议用 `--replace`，或事后补 `--revoke` 清理。

**设备被盗 / 怀疑被盗：先撤销，再谈重配**

```bash
tigerAgent pair --revoke sha256:old --drop-connections
```

`--drop-connections` 关闭该设备的活跃连接（前提是会话恢复已禁用，§12.2），否则旧连接会一直用到自然断开。

**不需要做的三件事**

- **不需要**轮换服务端密钥/证书：服务端身份没变。
- **不需要**清空 `clients.json` 从头开始：逐设备替换，爆炸半径最小。
- **不接受**客户端自助替换：任何"同名 / 同 IP 即自动替换"的规则都等于绕过审批，攻击者可用任意新密钥顶掉合法设备。

**配对本身是纯本地操作**：`clients` / `pair` 子命令直接读写服务端主机上的 `clients.json` / `pending.json`（0600），**不通过 TCP 暴露任何管理接口**，因此审批权限 = 服务端主机的本地账户权限。

**密钥丢失的常见成因与对策（客户端实现要求）**

| 成因 | 对策 |
|------|------|
| 重装应用清空应用目录 | 私钥存 OS Keychain / DPAPI / libsecret（service 名固定，与安装路径无关），**不要**与配置文件同目录 |
| OS 重装 / Keychain 迁移失败 | 只能重新配对 |
| 用户手工删除 | 同上；如需导出备份见 Q9 |
| 容器 / 临时环境 | `--import` 预置 + 外部卷持久化私钥 |

**待配对列表治理**：`pending.json` 设 24h TTL、最多 100 条；同一指纹重复握手只更新时间与次数，不新增条目，避免随机密钥连接把文件撑大。

---

## 9. 配置与 CLI 接口

### 9.1 CLI

```bash
# 默认：TCP 自动启用 TLS + Ed25519 双向认证
tigerAgent --host tcp://0.0.0.0:18471

# 打印服务端指纹（启动日志也会打印）
tigerAgent --print-fingerprint

# 设备管理
tigerAgent clients                       # 已配对 + 待配对列表
tigerAgent pair --qr --addr tcp://192.168.1.20:18471   # 输出 tigerAgent://pair?addr=…&fp=… 与终端二维码
tigerAgent pair --approve sha256:xxxx [--name "MacBook-Pro"]
tigerAgent pair --revoke sha256:xxxx --drop-connections
tigerAgent pair --window 5m --auto-approve
tigerAgent pair --import ./client.crt --name "build-agent-01"

# 设备密钥丢失后重新配对：新增新指纹并原子删除旧指纹
tigerAgent pair --approve sha256:new --name "MacBook-Pro" --replace sha256:old

# 证书维护
tigerAgent --tls-regenerate-cert         # 只换证书，指纹不变
tigerAgent --tls-regenerate --yes        # 彻底换密钥（所有客户端需重新配对）

# 显式关闭 TLS + 客户端认证（仅限用户明确知道风险）
tigerAgent --host tcp://0.0.0.0:18471 --tls=off --tls-client-auth=none --allow-plaintext-tcp
```

| Flag | 取值 | 默认 | 说明 |
|------|------|------|------|
| `--tls` | `auto` \| `on` \| `off` | `auto` | `auto`：`tcp` 开，`unix/npipe` 关 |
| `--tls-cert` / `--tls-key` | 路径 | 空（用自签） | 同时提供才生效 |
| `--tls-client-auth` | `none` \| `mtls` | `mtls`（tcp） | `mtls` = 要求 Ed25519 客户端证书 |
| `--allow-plaintext-tcp` | bool | false | 允许非环回 TCP 明文（危险） |
| `--tls-regenerate` / `--tls-regenerate-cert` | bool | false | 重新生成密钥/证书 |
| `--print-fingerprint` | bool | false | 打印服务端指纹后退出 |
| `pair --qr` | bool | false | 输出配对 URI（`tigerAgent://pair?addr=…&fp=…`，不含秘密）及终端二维码，供桌面端粘贴/扫码（§11.5） |

### 9.2 配置结构（`Options`）

```go
// ServerOptions 控制 server 模式的传输安全。仅作用于 tcp 传输。
type ServerOptions struct {
	TLS               string   `json:"tls,omitempty"`              // auto|on|off
	CertFile          string   `json:"cert_file,omitempty"`
	KeyFile           string   `json:"key_file,omitempty"`
	CertValidityDays  int      `json:"cert_validity_days,omitempty"` // 默认 3650
	ClientAuth        string   `json:"client_auth,omitempty"`      // none|mtls
	PinnedClients     []string `json:"pinned_clients,omitempty"`   // 与 clients.json 合并（便于镜像预置）
	PairWindow        string   `json:"pair_window,omitempty"`      // 例如 "5m"，空=不开启
	PairAutoApprove   bool     `json:"pair_auto_approve,omitempty"`
	AllowPlaintextTCP bool     `json:"allow_plaintext_tcp,omitempty"`
}
```

```json
{
  "options": {
    "server": {
      "tls": "auto",
      "client_auth": "mtls",
      "cert_validity_days": 3650,
      "pinned_clients": ["sha256:3q2-7wq0kKz0Yb6N..."]
    }
  }
}
```

> 环境变量覆盖（容器部署）：`TIGERAGENT_TLS`、`TIGERAGENT_TLS_CERT`、`TIGERAGENT_TLS_KEY`、`TIGERAGENT_PINNED_CLIENTS`（逗号分隔）。

### 9.3 新增 API 端点

`GET /v1/tls/info`（**应用层免凭据端点**，仅暴露公开信息）：

```json
{
  "tls_required": true,
  "fingerprint": "sha256:3q2-7wq0kKz0Yb6Nq1m_XJ0r6cQdP1sT4vY8uH2jL5o",
  "client_auth": "mtls",
  "server_name": "tigerAgent.local",
  "protocol": "tls1.3"
}
```

`proto.VersionInfo` 增加字段，供客户端在配对引导阶段判断安全要求：

```go
TLSRequired  bool   `json:"tls_required"`
ClientAuth   string `json:"client_auth"` // none|mtls
```

> **`/v1/tls/info` 的定位必须写清（v0.3 更正）**：它“免凭据”只是指**不需要应用层头/参数**，`client_auth=mtls` 时握手仍要求客户端证书，**未配对客户端根本到不了这个端点**。因此：
>
> - 已配对客户端可用它校验 `fingerprint` 与本地 pin 是否一致、读取 `client_auth` / `protocol`；
> - `client_auth=none` 的降级部署可用它让客户端发现指纹；
> - **不能**把它当作“首连发现服务端指纹”的手段（v0.2 的写法在 mTLS 下不成立），首连 pin 必须带外获取（§11.5）。

---

## 10. 代码实现清单

### 10.1 文件级改动

| 文件 | 类型 | 内容 |
|------|------|------|
| `internal/server/tls.go` | **新增** | `CertStore`：生成/加载/签发服务端证书、SPKI 指纹、`ServerTLSConfig(...)` |
| `internal/server/clientauth.go` | **新增** | 客户端白名单：`clients.json`/`pending.json` 读写、`IsPaired`、`Approve`、`Revoke`、`recordPending`、配对窗口状态 |
| `internal/server/clientauth_test.go` | **新增** | 白名单命中/未命中、pending 记录、原子写入、Ed25519 类型校验、EKU 校验 |
| `internal/server/tls_test.go` | **新增** | 指纹稳定、证书字段、私钥权限、过期重签 |
| `internal/server/server.go` | 修改 | `installHandler()` 增加 `SetHTTP2(true)`、注册 `/v1/tls/info`；`ListenAndServe()` 按配置走 `ServeTLS` |
| `internal/server/e2e_tls_test.go` | **新增** | 端到端：双向证书、未配对拒绝、撤销、SSE、错误指纹 |
| `internal/cmd/server.go` | 修改 | 新增 flag、初始化 `CertStore`/白名单、打印服务端指纹与配对指引、明文 TCP 守卫 |
| `internal/cmd/clients.go` | **新增** | `clients` / `pair` 子命令（approve/revoke/window/import） |
| `internal/config/config.go` | 修改 | `Options.Server *ServerOptions` |
| `schema.json` | 修改 | `go generate` 重新生成 |
| `internal/client/client.go` | 修改 | `DialTLSContext` / `TLSClientConfig`（含客户端证书）、错误分类 |
| `internal/client/tls.go` | **新增** | `PinVerifier`（SPKI pin）、设备密钥加载/生成、客户端自签证书 |
| `internal/proto/version.go` | 修改 | 增加 `TLSRequired`、`ClientAuth` |
| `docs/server-api.md` | 修改 | 补充 TLS/双向认证章节（另开 PR） |
| `desktop/src-tauri/src/common/agent_http.rs` 等 | 修改 | 桌面端改动清单见 §11.10（与服务端可独立发布） |

### 10.2 服务端生成与校验

```go
func SPKIFingerprint(cert *x509.Certificate) string {
	sum := sha256.Sum256(cert.RawSubjectPublicKeyInfo)
	return "sha256:" + base64.RawURLEncoding.EncodeToString(sum[:])
}

func (cs *CertStore) generate() error {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	tmpl := &x509.Certificate{
		SerialNumber:          newSerial(),
		Subject:               pkix.Name{CommonName: "tigerAgent"},
		NotBefore:             time.Now().Add(-5 * time.Minute),
		NotAfter:              time.Now().AddDate(0, 0, cs.validityDays),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		DNSNames:              []string{"tigerAgent.local", "localhost"},
		IPAddresses:           []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, pub, priv)
	// 写 server.crt(0644) / server.key(0600, PKCS#8)
}
```

监听侧（只改一处，路由不动）：

```go
func (s *Server) ListenAndServe() error {
	ln, removedStale, err := listen(s.network, s.Addr)
	// ...
	if s.tlsCfg != nil {
		s.h.TLSConfig = s.tlsCfg
		return s.h.ServeTLS(ln, "", "") // 证书来自 TLSConfig.Certificates
	}
	return s.Serve(ln)
}
```

> `ServeTLS(ln, "", "")` 在 `TLSConfig.Certificates` 已就绪时合法；不要再用 `tls.NewListener` 手动包，否则 `http.Server` 的 ALPN/h2 处理不会被激活。

### 10.3 设备身份注入日志

```go
// 握手成功后把客户端指纹挂到连接上下文，日志里可直接带出设备身份。
s.h.ConnContext = func(ctx context.Context, c net.Conn) context.Context {
	if tc, ok := c.(*tls.Conn); ok {
		if st := tc.ConnectionState(); len(st.PeerCertificates) > 0 {
			return context.WithValue(ctx, ctxClientFP, SPKIFingerprint(st.PeerCertificates[0]))
		}
	}
	return ctx
}
```

日志示例：`level=INFO msg="request" method=POST path=/v1/... client=sha256:3q2-7wq0... status=200`

### 10.4 客户端（Go）侧

```go
// 1) 设备密钥与证书（首次生成后持久化，优先存 OS Keychain）
cert, err := device.LoadOrCreateCertificate() // tls.Certificate，ExtKeyUsage=ClientAuth

// 2) TLS 配置：服务端 pin + 出示客户端证书
cfg := &tls.Config{
	MinVersion:   tls.VersionTLS13,
	ServerName:   "tigerAgent.local",
	Certificates: []tls.Certificate{cert},
	// 自签服务端证书不走链校验，但必须显式 pin
	InsecureSkipVerify: true,
	VerifyConnection: func(cs tls.ConnectionState) error {
		if len(cs.PeerCertificates) == 0 {
			return ErrNoServerCert
		}
		got := SPKIFingerprint(cs.PeerCertificates[0])
		if subtle.ConstantTimeCompare([]byte(got), []byte(pinned)) != 1 {
			return fmt.Errorf("%w: got %s want %s", ErrFingerprintMismatch, got, pinned)
		}
		return nil
	},
}

// 3) 自定义拨号（unix/npipe/tcp 统一入口）
tr.DialTLSContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
	raw, err := c.dialer(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	tc := tls.Client(raw, cfg)
	if err := tc.HandshakeContext(ctx); err != nil {
		raw.Close()
		return nil, classifyTLSError(err) // 映射 ErrClientNotPaired / ErrFingerprintMismatch
	}
	return tc, nil
}
```

关键点：
- 用 `VerifyConnection`（每次握手后都会调用）而不是 `VerifyPeerCertificate`（恢复连接时不会回调）。
- `ClientSessionCache` 默认 nil；由于服务端在 mTLS 模式下禁用票据，客户端也不需要开启。
- 不提供任何"跳过证书"或"改用明文重试"的配置项。

---

## 11. 桌面客户端接入规范（Tauri / Rust）

> 本节以仓库里**真实存在**的桌面端为基线（`desktop/src-tauri`，Tauri v2 + Rust 后端 + 原生 JS 前端），取代 v0.2 的"Rust/Node/Go 通用示例"。与本节冲突的通用写法一律以本节为准。

### 11.1 现状基线（改动前必须先确认的事实）

| 事实 | 位置 |
|---|---|
| **桌面端默认不打包服务端**：安装包里没有 admAgent 二进制；`local` 模式按「程序目录 → PATH」查找用户自行安装的 `admAgent`/`tigerAgent`，都找不到且本机没有已运行 server 时报错 | `desktop/src-tauri/tauri.conf.json`、`desktop/src-tauri/src/pages/agent.rs`（`resolve_local_agent`） |
| 启动本地服务端时不传 `--host`，由服务端 `DefaultHost()` 绑定平台默认本地传输 | `desktop/src-tauri/src/pages/agent.rs`、`internal/server/server.go:75` |
| 桌面端**只**通过本地传输连接：`AgentTransport` 仅有 `Unix(PathBuf)` / `NamedPipe(String)` 两个变体 | `desktop/src-tauri/src/common/agent_http.rs:31` |
| HTTP 客户端是 hyper 1 + hyper-util legacy `Client`，连接器 `AgentConnector` 实现 `tower_service::Service<Uri>`；请求 URI 的 scheme 固定 `http`、authority 固定 `agent` | `agent_http.rs:273`、`agent_http.rs:338` |
| SSE 走 `stream_get` 返回 `hyper::body::Incoming`，不设总超时；超时只约束建连 | `agent_http.rs:383`、`agent_http.rs:326` |
| 探活是 `GET /v1/health`（3s），用于"已有 server 就复用、否则拉起本机已安装的服务端" | `agent_http.rs:404`、`pages/agent.rs:2164` |
| 桌面端**没有** rustls / tokio-rustls / keychain 依赖；`reqwest`（`rustls-tls`）只用于更新清单等**非 agent** 请求 | `desktop/src-tauri/Cargo.toml` |
| `AgentTransport::default_host()` 被 **11 处硬编码调用**（`pages/agent.rs` 9 处、`pages/ilink.rs` 2 处），已收敛为 `agent_http::active_transport()` | 见 §11.10 |
| 设置持久化在 `<app_data_dir>/config.json`（`Settings` struct）；`agent_proxy` 等字段会再同步进 `admAgent.json` | `desktop/src-tauri/src/common/types.rs:40`、`pages/agent.rs:25` |
| 前端 i18n 以"原文即 key"，`data-i18n` / `data-i18n-placeholder` 驱动 | `desktop/src/i18n.js:749`、`i18n.js:768` |

结论：**桌面端目前不存在任何 TCP/TLS 代码路径**。TLS + Ed25519 对桌面端是"远程服务端模式"的**新增能力**，不是对本地模式的加固。给本地传输也套 TLS 是净损失（多一次握手、多一份要保护的私钥、多一条失败路径），本方案不做（§12.6）。

两种模式的本质区别不在加密，而在**数据归属**：`local` 下工作目录/会话/附件/配置全在本机；`remote` 下全在服务端，桌面端只负责渲染与交互。因此除传输层外，桌面端还有一批"本机假设"要按模式门控（§11.2.4）。

### 11.2 两种启动模式与自动识别

#### 11.2.1 模式定义

| 模式 | 场景 | 传输 | 加密/认证 | 数据与工作目录 | 桌面端角色 |
|---|---|---|---|---|---|
| `local`（同机，保留现状） | 服务端与桌面端在**同一台电脑、同一操作系统** | unix socket / named pipe | **不做 TLS**（OS 权限已隔离，做 TLS 是净损失） | 全部在本机 | 探测并复用本机服务端；没有则拉起用户自行安装的服务端（程序目录/PATH，桌面端不打包）；读写本机工作目录与 `admAgent.json` |
| `remote`（分离，新增） | 服务端跑在远程服务器（`server --host tcp://…`），桌面端在家用笔记本/台式机上 | TCP | **强制 TLS 1.3 + Ed25519 双向认证** | **全部在服务端**：工作目录、会话、附件、undo 快照、provider/模型配置、MCP/LSP | **纯操作界面**：只连不拉、不读写本机工作目录、不改本机 `admAgent.json`、不提供启停服务端按钮 |

一句话：`local` 是"桌面端自带服务端"，`remote` 是"桌面端只是远端服务端的一块屏幕"。

#### 11.2.2 自动识别算法

启动时**判定一次**，会话期间不再变化（切换模式必须重启或点"重新检测"，理由见 11.2.3）。

```text
resolve_mode(cfg, localProbe, localServerExists) -> Resolved
 1. cfg.server.mode == "local"（显式）            → Local（忽略远程段）
 2. cfg.server.mode == "remote"（显式）
    2a. 远程段不完整（缺 addr / pin / 设备身份）   → Unconfigured{remote_incomplete}
    2b. addr 属于环回（127.0.0.0/8、::1、localhost）
        · localProbe 成功  → Local（附提示：检测到本机服务端，环回地址已改用本地传输，未启用 TLS）
        · localProbe 失败  → Conflict{loopback_remote}（不对环回地址开明文 TCP）
    2c. 其它地址                                    → Remote（只做 TLS 探活，错误分类见 §11.7）
 3. cfg.server.mode 缺失（旧配置 / 全新安装）
    3a. localProbe 成功                    → Local（复用已运行的服务端，多客户端共享）
    3b. 本机已安装服务端存在               → Local（尝试拉起，失败则 Error{spawn_failed}）
    3c. 都不满足                            → Unconfigured{no_local_no_remote}（设置页让用户二选一，不猜）
```

约束：

1. **本地探测只走 unix/npipe**：复用现有 `health_check(&AgentTransport::default_host())`（`agent_http.rs:404`），**绝不允许**为了"看看本机有没有服务端"而向 `127.0.0.1` 发明文 TCP 请求。
2. **远端探测必须是完整 TLS 握手**（出示客户端证书 + pin 校验），不能先明文试；失败原因按 §11.8 四类区分，`ClientNotPaired` 不是"服务端没启动"。
3. **不做跨模式回退**：`remote` 连不上不自动退到 `local`，`local` 起不来不自动连远端。误连的代价是"以为在操作远端，实际改了本机文件"，比多一次点击严重得多。失败就停在 `Error` 态，UI 给两个显式按钮（"改本地模式" / "修改远程配置"）。
4. `remote` 模式**禁止** spawn sidecar；也不再用 `health_check` 判断"是否需要拉起服务端"——多桌面端并发连同一远端是常态（`internal/server/multiclient_test.go`）。
5. `remote` 模式下所有 `AgentTransport::default_host()` 调用点必须改走统一访问器。**前置改造**：在 `app_state.rs` 增加 `fn transport(&self) -> AgentTransport` 与 `fn mode(&self) -> Mode`，把 11 处硬编码（§11.10）收敛成一处；否则会出现"半个界面连远端、半个界面连本地"。

#### 11.2.3 状态机与 UI 呈现

```text
            ┌──────────────┐  缺配置   ┌───────────────┐
 启动 ─────▶│  Resolving   │─────────▶│ Unconfigured  │─设置页填写─┐
            └──────┬───────┘           └───────────────┘            │
         local │    │ remote                                         │
               ▼    ▼                                                │
          ┌────────┐ ┌────────┐   握手/探活失败   ┌──────────────┐  │
          │ Local  │ │ Remote │─────────────────▶│    Error     │──┘
          └────────┘ └────────┘                  └──────────────┘
                │          │                        （可重试/改模式）
                └──── 运行 ─┴──▶ 断线重连（同模式，不做跨模式切换）
```

- **状态栏必须常驻显示当前模式**：`本地 · <transport 显示名>`（如 `npipe://\\.\pipe\admAgent-<sid>.sock`）或 `远程 · <host:port>`，并带服务端版本（`/v1/version`）。用户任何时候都要能一眼看出"我改的是哪台机器"。
- 模式切换只允许在设置页显式操作；切模式后必须**清空界面层缓存**（工作区/会话/消息选中态），因为两边 ID 空间不同。
- 运行中检测到 socket 断开时，只按当前模式重连，不重新走 `resolve_mode`（否则远端临时抖动会被误判成本机服务端）。

#### 11.2.4 远程模式下桌面端的能力边界

`remote` 的核心语义是"**所有工作目录与数据都在服务端**"，因此下列本机假设必须逐项替换：

| 能力 | `local`（现状） | `remote`（要求） |
|---|---|---|
| 工作目录选择 | Tauri 本机目录对话框 + `Settings.agent_workdirs` | **禁用本机对话框**；`POST /v1/workspaces` 传**服务端路径**（手输或服务端目录浏览，见下）；本机不保存工作目录列表 |
| 工作目录来源 | 本机路径 + spawn `--cwd` | `GET /v1/workspaces` 返回的服务端工作区列表；桌面端只缓存 ID 与展示名 |
| 配置写入（provider / 模型 / vision / proxy / `bash_allow_all` / `project_memory_sync`） | 写本机 `admAgent.json` → `POST /v1/workspaces/{id}/config/set` 触发重载（`agent.rs:679`） | **只调** `POST /v1/workspaces/{id}/config/set`（`scope=0` 全局）：该接口由服务端 `ws.Cfg.SetConfigField` 落盘（`internal/backend/config.go:41`）。**禁止**再写本机 `admAgent.json`——那会改错机器且对远端不生效 |
| 附件/图片 | 读本机文件 → base64 → `POST .../agent` | 同左：本机文件只作为**输入**读出后内联进请求；不要求服务端能访问本机路径。需在 UI 侧限制单文件大小与总请求体大小 |
| 打开文件 / 在文件管理器中显示 / 本机编辑器跳转 | 有 | **隐藏**（路径属于服务端）；后续可做"下载到本机"再打开 |
| 首页硬件信息（`get_system_info`：CPU/内存/GPU） | 本机采集（`pages/index.rs:68`） | **必须标注"本机"**，不得当作服务端规格展示；服务端规格如需展示，另做端点（见 Q14） |
| 服务端生命周期（启动/停止/重启/更新本地服务端/版本检查） | 有（需本机已安装服务端） | **隐藏启停按钮**；只读展示服务端版本与平台 |
| 启动日志/模型日志（本地服务端 stdout → `model-log` 事件） | 有 | 无子进程 → 无 stdout 日志流；改由 SSE 工作区事件与 `/v1/version` 呈现，前端不得假设 `model-log` 一定出现 |
| 撤销 / filetracker / LSP / MCP / skills / 决策轮 | 走服务端 API | 同左，天然正确，无需改动 |
| iLink 微信桥 | 本机运行 → 本地 transport | 本机运行 → 远端 transport（同一 `state.transport()`）；需显式绑定一个远端工作区 |
| 本机持久化内容 | 工作区、会话、附件、undo、配置 | 只剩 **UI 偏好**（`config.json`）、**设备身份**（§11.4）、**pin**（§11.5）与服务日志 |

**服务端目录浏览（可选，建议 P1 再做）**：远程选目录的最小可用形态是"手输绝对路径 + 创建失败回显"。若要目录浏览器，需新增只读端点：

```text
GET /v1/fs/dirs?path={abs}
→ { "path": "/srv/project", "parent": "/srv", "entries": [ { "name": "src", "path": "/srv/project/src", "is_dir": true } ] }
```

安全要求（新增任何"按路径读服务端"的端点都必须满足）：

- 仅 mTLS 已配对客户端可访问，匿名/`client_auth=none` 部署下**不注册**该路由；
- 只列目录、不回文件内容；拒绝 `..` 越界，符号链接按 `EvalSymlinks` 后再校验（对齐 `internal/agent/tools/view.go` 的 `resolveForContainment`）；
- 可配置根白名单（如 `options.server.fs_roots`），默认空 = 不做目录浏览，只允许手输路径。

### 11.3 传输层改造（`agent_http.rs`）

最小改动是在现有枚举上加一个变体，`send` / `stream_get` / `health_check` 的调用方**零改动**：

```rust
pub struct TcpTarget {
    pub host: String,           // 用户输入：IPv4 / IPv6 / 域名
    pub port: u16,
    pub sni: String,            // 固定 "tigerAgent.local"（与服务端 SAN 一致）
    pub pin: String,            // "sha256:<base64url-nopad>"，服务端 SPKI 指纹
    pub client_cert_der: Vec<u8>,
    pub client_key_pkcs8: Vec<u8>,
}

pub enum AgentTransport {
    Unix(PathBuf),
    NamedPipe(String),
    Tcp(TcpTarget),             // 新增
}
```

`AgentConnector::connect()`（`agent_http.rs:238`）新增分支：

```rust
AgentTransport::Tcp(t) => {
    let tcp = tokio::net::TcpStream::connect((t.host.as_str(), t.port)).await?;
    tcp.set_nodelay(true)?;                    // SSE 小帧、延迟敏感
    let cfg = rustls_client_config(&t)?;       // SPKI pin verifier + 客户端证书（§11.4/§11.5）
    let sni = rustls::pki_types::ServerName::try_from(t.sni.clone())
        .map_err(|e| io::Error::new(io::ErrorKind::InvalidInput, e))?;
    let stream = tokio_rustls::TlsConnector::from(cfg)
        .connect(sni, tcp)
        .await
        .map_err(map_tls_error)?;              // 错误分类见 §11.7
    Ok(AgentStream::Tls(stream))               // 新变体，实现 AsyncRead/AsyncWrite
}
```

约束：

- `uri_for()`（`agent_http.rs:338`）保持 `scheme=http` + `authority=agent`：连接器忽略 authority，改 scheme 只会影响连接池键与 `Connected` 元数据；收益为零，风险是 hyper 自动启用 h2。
- **ALPN 只报 `http/1.1`**（`alpn_protocols = vec![b"http/1.1".to_vec()]`）。服务端 §6.4 虽打开 `SetHTTP2(true)`，客户端不声明 `h2` 就永远协商不到 h2，现有超时 / SSE / keep-alive 语义全部保持。
- `AgentStream` 增加 `Tls(Box<tokio_rustls::client::TlsStream<TcpStream>>)` 并实现 `AsyncRead` / `AsyncWrite`，与现有 Unix/Pipe 分支同构（`agent_http.rs:80` 起）。
- `hyper_util::...::connect::Connection::connected()` 继续返回空 `Connected`；**不要**调 `negotiated_h2()`。
- `connect_timeout` 语义变为"TCP 连接 + TLS 握手"整体超时——现有 `tokio::time::timeout` 已包住整个 future（`agent_http.rs:287`），无需改动。
- 连接池：现有 `Client::builder(TokioExecutor::new()).build(connector)` 已按 transport 各建一个 client（`agent_http.rs:326`），TLS 连接同样复用；SSE 单独占一条连接。

### 11.4 设备密钥与自签证书（Rust 侧）

- 私钥：32 字节 Ed25519 seed（`ed25519-dalek` 生成），保存为 PKCS#8 DER。
- 证书：自签，`KeyUsageDigitalSignature` + `EKUClientAuth` + `CN=<hostname>`（仅展示用），见 §7.2。
- **实现选择（v0.6）**：桌面端默认不打包服务端，因此身份由**本机 rcgen 自签**（`common/device_identity.rs`：`KeyPair::generate_for(&PKCS_ED25519)`，CN=主机名，KeyUsage=DigitalSignature，EKU=ClientAuth，有效期 2020–2040），私钥 PKCS#8 DER 落 `device.key`（0600）、证书 DER 落 `device.crt`（0644）。指纹用 `x509-parser` 读 SPKI 后算 `sha256(base64url-nopad)`，与 `server.SPKIFingerprint` 逐字节一致。Go 侧 `tigerAgent device` 子命令保留，供 CLI 客户端与测试使用，桌面端不再依赖它。**不要**为此引入 RSA/ECDSA 客户端证书——服务端只接受 Ed25519（§8.7）。
- 存储（v0.5 实现）：`<app_data_dir>/device/device.key`（0600）+ `device.crt`（0644），目录 0700。OS 凭据库（DPAPI / Keychain / libsecret）仍是**未实现的目标**：接入时只改 `common/device_identity.rs` 的读写函数，指纹与配对流程不变（Q11 的“凭据库优先”仍成立）。
- **不要**把设备私钥写进 `config.json`，更不要写进 `admAgent.json`：后者会被服务端读取，且桌面端的 provider 双写逻辑可能覆盖未知字段。
- 私钥解析失败或与证书公钥不匹配 → 按 §8.8 生成新身份并提示管理员 `--replace`；**不改动**已保存的服务端 pin。

### 11.5 服务端指纹 pin：存储与发现

`config.json` 新增（`Settings`，全部 `serde(default)`）：

```json
{
  "server": {
    "mode": "remote",
    "remote": {
      "addr": "192.168.1.20:18471",
      "sni": "tigerAgent.local",
      "fingerprint": "sha256:3q2-7wq0kKz0Yb6Nq1m_XJ0r6cQdP1sT4vY8uH2jL5o",
      "paired_at": "2026-11-13T10:20:30Z"
    }
  }
}
```

**首次 pin 必须带外获取**：`client_auth=mtls` 时未配对客户端在 TLS 阶段就被拒绝，**根本到不了** `/v1/tls/info`（§9.3）。

| 发现方式 | 可用性 |
|---|---|
| 服务端启动日志 / `tigerAgent --print-fingerprint` / `tigerAgent clients` | ✅ 推荐：部署方复制给用户 |
| 服务端输出的配对 URI（`tigerAgent://pair?addr=…&fp=…`，**不含任何秘密**；可用 `tigerAgent pair --qr` 渲染成二维码供任意扫码 App 读取） | ✅ 桌面端只需**解析这段文本**即可自动填地址与 pin，无需摄像头/二维码解码依赖（`qrcode` crate 只能生成，不能解码） |
| `GET /v1/tls/info` | ⚠️ 只能**校验**已存 pin，不能用于首连发现 |

> pin 与设备私钥分属两个信任方向，不要混存：pin = 服务端身份，写 `config.json`；设备私钥 = 本机身份，进凭据库/`device/`。

### 11.6 设置页与文案（前端落点）

- 落点：`desktop/src/views/settings.js` 的"服务端连接"分组；Rust 命令放 `pages/settings.rs`（复用 `pages/agent.rs` 的 `config.json` 读写），返回结构放 `common/types.rs` 的 serde struct。
- 交互最小集：
  1. **模式区**：显示自动识别的当前模式与依据（如"检测到本机服务端" / "远程配置完整"），并提供"改为本地 / 改为远程"与"重新检测"按钮；每次模式变更都需重启会话层（§11.2.3）。
  2. `remote` 字段：`addr`、`sni`（默认 `tigerAgent.local`，可改）、pin 输入框——支持直接粘贴整条配对 URI 自动拆分地址与指纹；环回地址给出"建议用本地模式"的提示（§11.2.2 2b）。
  3. "本设备指纹"只读展示 + 一键复制（复制指纹本身），并给出一条可直接粘到服务端终端的 `tigerAgent pair --approve <fp>` 文本。
  4. "测试连接"按钮：成功则展示服务端版本、`platform`、`client_auth`（`/v1/version` 或 `/v1/tls/info`）并落盘 pin；失败按 §11.7 分类给文案。
  5. "重新配对"拆成两个操作：**只清 pin**（设备身份不变，走 §11.5）与**重建设备身份**（走 §8.8 的 `--replace` 流程）。
- `remote` 模式下本页要**隐藏/禁用**：工作目录选择、服务端启停、本地服务端更新与版本检查（§11.2.4）。
- i18n 约定：`desktop/src/i18n.js` 是"原文即 key"，新增中文原文必须同时补英文映射；文本用 `data-i18n`、占位符用 `data-i18n-placeholder`。**禁止**把指纹/地址拼进可翻译字符串（会破坏 key 稳定性），改用 `{fp}` 占位符替换。

### 11.7 错误分类 → UI 文案

| 失败点 | 底层表现（Rust） | UI 语义 | 可执行动作 |
|---|---|---|---|
| TCP 连不上 | `ConnectionRefused` / `TimedOut` | 服务端未运行 / 网络不可达 | 检查地址与防火墙 |
| 服务端 pin 不匹配 | 自定义 verifier 返回错误 | **红色阻断**：服务端身份变化，可能是重装或中间人 | 仅在用户核对新指纹后允许覆盖 pin（§11.5） |
| 服务端回 `bad certificate` alert | rustls 报告对端 alert | 本设备未配对 / 已被撤销 | 展示本设备指纹 + `pair --approve` 指引 |
| 协议 < 1.3 | `ProtocolVersion` 错误 | 服务端过旧或不是本服务端 | 提示升级服务端 |
| 握手成功后 4xx/5xx | 正常 HTTP | 业务错误 | 与本地模式一致，不特殊处理 |

**关键判定顺序**：远程模式下 `health_check`（`agent_http.rs:404`）在**未配对时必然失败**，不能把它的 `false` 当成"服务端没启动"。必须先分类错误（TLS 层 vs 传输层），再决定文案与引导，否则用户会被引向错误的自查方向。

```rust
fn map_tls_error(e: std::io::Error) -> io::Error {
    // rustls 把 alert 与自身错误都包在 io::Error 里，按 Inner::AlertReceived / InvalidData 拆
    //  - BadCertificate        → ClientNotPaired（服务端拒绝客户端证书）
    //  - HandshakeFailure/其他 → ServerRejected（不可降级，直接阻断）
    //  - 自定义 verifier 错误  → FingerprintMismatch
}
```

### 11.8 桌面端专属安全红线

- 自定义 certificate verifier **只允许**做"SPKI 比对"一件事，且必须转发 `verify_tls12_signature` / `verify_tls13_signature` 的默认实现，**不得** `Ok(())` 直通（否则等于放弃签名校验）。
- 不提供"跳过证书校验"开关，不做"TLS 失败 → 明文重试"，不做"pin 不匹配 → 自动接受新指纹"（§15.2）。
- `debug_logging` 打开时也只记录 `fp=sha256:xxxx`；私钥、证书 DER、任何 PKCS#8 字节不得进日志。
- 本地模式与远程模式**不得共享同一个连接池实例**：`build_client` 已按 transport 构建（`agent_http.rs:326`），保持该语义，勿改成全局单例。

### 11.9 指纹变更处理

- 服务端指纹不匹配 → **红色阻断**界面，不静默接受；可能原因：服务端重装/换机，或中间人攻击。
- 只有用户主动"重新配对"（并重新核对带外获得的新指纹，§11.5）才允许覆盖本地 pin。
- 客户端密钥丢失 → 生成新身份并重新配对；服务端旧条目按 §8.8 用 `--replace` 原子替换。
- 服务端**只换证书不换密钥**（§7.5）时指纹不变，桌面端无感，不需要任何操作。

### 11.10 桌面端文件级改动清单

| 文件 | 类型 | 内容 |
|---|---|---|
| `desktop/src-tauri/Cargo.toml` | 修改 | 新增 `rustls`（ring 后端）、`tokio-rustls`、`rustls-pki-types`、`x509-parser`、`sha2`、`rcgen`（ring 后端，本机自签设备证书） |
| `desktop/src-tauri/src/common/agent_http.rs` | 修改 | `AgentTransport::Tcp`、`AgentStream::Tls`、`AgentConnector::connect()` TLS 分支、`map_tls_error`、SPKI pin verifier（`agent_http.rs:31/72/238/273`） |
| `desktop/src-tauri/src/common/device_identity.rs` | **新增** | 本机 rcgen 自签 Ed25519 设备证书、读写 `device.key`/`device.crt`、`spki_fingerprint`（与服务端 §7.3 逐字节一致） |
| `desktop/src-tauri/tauri.conf.json`、根目录 `.github/workflows/build.yml`（原 `desktop/.github/workflows/build.yml` 已合并） | 修改 | 去掉 `bundle.externalBin` 与 prepare 钩子；CI 不再 checkout `adm-binaries`（默认不打包服务端） |
| `desktop/src-tauri/src/app_state.rs` | 修改 | `fn transport(&self)` / `fn mode(&self)`：按 `Settings.server` 返回 Unix / NamedPipe / Tcp，并缓存 `resolve_mode`（§11.2.2）结果 |
| `desktop/src-tauri/src/common/types.rs` | 修改 | `Settings.server`（`mode` + `remote{addr,sni,fingerprint,paired_at}`），全部 `serde(default)` |
| `desktop/src-tauri/src/pages/agent.rs` | 修改 | 11 处 `default_host()` → `active_transport()`；新增 `resolve_local_agent`（程序目录 → PATH）；`remote` 跳过 spawn/复用判断；本地无服务端且本机无已运行 server 时报错并引导远程模式 |
| `desktop/src-tauri/src/pages/agent.rs`（工作目录） | 修改 | `get_agent_workdir` / `set_agent_workdir` / `agent_workdirs`（`1861`–`1919`）：`remote` 模式下不保存、不回显本机路径，改以 `GET /v1/workspaces` 为准 |
| `desktop/src-tauri/src/pages/index.rs` | 修改 | `get_system_info`（本机 CPU/内存/GPU）在 `remote` 模式标注"本机"，不得当作服务端规格（§11.2.4） |
| `desktop/src/views/agent/workspace.js`、`attach.js`、`settings_dialog.js` | 修改 | 工作目录选择器 / 附件选择 / 服务端信息面板按模式门控；`remote` 下隐藏"在文件管理器中打开"类入口 |
| `desktop/src-tauri/src/pages/settings.rs` + `desktop/src/views/settings.js` | 修改 | 服务端连接分组：模式展示与切换、重新检测、地址/SNI/pin、设备指纹展示与复制、测试连接、重新配对（§11.6） |
| `desktop/src/i18n.js` | 修改 | 新增文案的中英映射（原文即 key） |
| `desktop/doc/rust-backend.md`、`desktop/doc/admAgent-server.md` | 修改 | 记录 transport 两种模式、pin/设备身份的存放位置与红线 |

### 11.11 桌面端验收用例

**Rust 单测 / 集成测**

| 用例 | 断言 |
|---|---|
| SPKI pin verifier | 已知证书 + 正确 pin 通过；改一位即失败，且失败发生在**任何 HTTP 字节写出之前** |
| 未配对 | 服务端拒绝客户端证书 → 错误被分类为 `ClientNotPaired`，不是"网络不可达" |
| 协议版本 | 服务端仅 1.2（测试桩）→ 握手失败，无降级重试 |
| 连接复用 | 同一 transport 上连续 3 个请求只握手一次（服务端侧计数） |
| SSE | `stream_get` 在 TLS 连接上持续收事件，无总超时；断开后重连重新握手 |
| local 模式零影响 | `Settings.server` 缺省时 `transport()` 返回 Unix/NamedPipe，且**不读取**任何证书文件 |
| remote 模式不 spawn | `remote` 下无 `admAgent` 子进程（进程数/日志断言） |
| 自动识别：旧配置 | `server` 段缺失 + 本地探活成功 → `Local`；本地探活失败 + 本机已安装服务端 → `Local`（尝试拉起）；两者都不满足 → `Unconfigured` |
| 自动识别：环回误配 | `mode=remote` + `addr=127.0.0.1:18471` + 本地探活成功 → `Local`（并给出提示）；本地也失败 → `Conflict`，**不做明文 TCP 探测**（断言未建立任何 TCP 连接） |
| 自动识别：不跨模式回退 | `mode=remote` + 握手失败 → `Error`，不得转而 spawn sidecar（进程列表断言） |
| remote 配置写入 | 在 `remote` 下改 provider/模型 → 仅发出 `POST /v1/workspaces/{id}/config/set`，**本机 `admAgent.json` 的 mtime 不变** |
| remote 能力门控 | `remote` 下工作目录选择、服务端启停、本地服务端更新入口均不可达；硬件信息卡片带"本机"标注 |

**手工验收**

1. 服务端 `--host tcp://0.0.0.0:18471` 启动 → 日志打印指纹；桌面端填地址 + 指纹（或粘贴配对 URI）→ 提示未配对 → 服务端 `pair --approve` → 重试成功；**本机无 sidecar 子进程**，所有工作目录/会话均来自服务端。
2. 服务端 `--tls-regenerate --yes` → 桌面端下次连接红色阻断，提示指纹变化。
3. `pair --revoke <fp> --drop-connections` → 桌面端既有 SSE 断开并在重连时被拒。
4. 切回 `local` 模式 → 本机服务端正常拉起、工作区列表与对话功能与改动前一致，且不创建/不读取任何设备证书。
5. 两台机器同名目录场景：在 `remote` 下新建工作区并让模型 `write` 一个文件 → 文件只出现在**服务端**磁盘；本机同名目录不得被修改（以此验证路径没有回退成本机）。

---

## 12. 安全约束与已知限制

### 12.1 0-RTT

不启用 TLS 1.3 early data（服务端不支持 h2 early data 写入路径；客户端也不得开启），避免请求重放。

### 12.2 会话恢复与撤销（重要）

TLS 1.3 的会话恢复不重新发送客户端证书、也不重新执行 `VerifyPeerCertificate`。若保留会话票据：

- 被 `--revoke` 的设备可用旧票据在票据有效期内继续连接，**撤销形同虚设**；
- 服务端重启后票据密钥随机重置，行为不一致，难以测试。

因此：**`ClientAuth=mtls` 时强制 `SessionTicketsDisabled = true`**。代价是每次连接做完整 1-RTT 握手（本地 1–3ms），对本项目完全可接受。

### 12.3 白名单校验的正确性

`ClientAuth: RequireAnyClientCert` 不做链校验，安全性 **100% 依赖** `VerifyPeerCertificate`：

- 未拿到证书 → 拒绝；
- 非 Ed25519 公钥 → 拒绝；
- 缺 ClientAuth EKU → 拒绝；
- 指纹不在白名单 → 拒绝并记 pending；
- 任何分支**不得**提前 `return nil`。

### 12.4 不替代网络层隔离

TLS + 双向认证解决"单条连接的安全"。仍建议：
- 默认只绑环回或内网；
- 公网场景使用 WireGuard / Tailscale / SSH 隧道；
- 高风险端点（`shell`、`filetracker`）的权限机制不因加密而放松。

### 12.5 不替代访问控制

认证只回答"这台设备是否被授权"，不回答"它能做什么"。多设备/多人共享一个 server 时，工作区级权限仍需另行设计（非本期范围）。

### 12.6 本地传输不加密

`unix` / `npipe` 保持无 TLS：
- 优点：现有客户端零改动、无握手开销、调试方便；
- 依据：socket 文件 0600 / 命名管道用户级 ACL 已阻止跨用户访问；
- 风险：同用户的其他进程可以连接（这等价于同用户代码执行权限，已被信任边界覆盖）。

> 桌面端 `local` 模式（§11.2，即默认模式）直接跑在这条路径上，因此本次改造对**绝大多数桌面端用户零影响**：不生成证书、不读凭据库、不增加握手。TLS 仅在用户显式切到 `remote` 模式后生效。

### 12.7 已知限制

| # | 限制 | 影响 | 计划 |
|---|------|------|------|
| L1 | Windows 目录 ACL 未定制 | 同机其他用户理论上可读服务端证书文件 | M3 评估 |
| L2 | 客户端私钥若以明文 PEM 存储 | 同用户代码可复制密钥冒用身份 | 文档要求优先 Keychain/DPAPI；M3 评估 |
| L3 | 无审计日志导出 | 事后追踪能力弱 | 后续接 `internal/server/logging.go` |
| L4 | `/v1/tls/info` 匿名 | 仅暴露公钥指纹（本就是公开信息） | 保持 |
| L5 | 自签证书不被系统信任库接受 | 平台原生 HTTP 栈需自定义 verifier | 文档已说明 |
| L6 | 无 per-request 签名 | 无法在单连接内区分"同一设备的多个用户" | 非本期需求 |
| L7 | 无密钥恢复/找回机制 | 私钥丢失只能重新配对（§8.8），需服务端本机介入 | 有意为之，见 Q9 |
| L8 | 桌面端 `remote` 模式走裸 TCP，不复用 `agent_proxy` 设置 | 需要代理穿透的环境只能用 SSH/WireGuard 隧道或直连 | 保持（TLS 与 HTTP 代理叠层收益低，排障成本高） |
| L9 | 桌面端设备证书依赖 `rcgen` 的 Ed25519 支持 | 若当前版本不支持，需手写证书或由服务端签发（§11.4） | M4 实现时验证并写回本文 |
| L10 | 桌面端重装若私钥回退到文件（无凭据库） | 应用目录被清空即丢身份，需重新配对 | 凭据库优先（Q11）；不建议导出备份（Q9） |

---

## 13. 测试计划

### 13.1 单元测试

| 用例 | 文件 | 断言 |
|------|------|------|
| 服务端指纹稳定 | `internal/server/tls_test.go` | 同密钥重签证书，指纹不变 |
| 指纹格式 | 同上 | `sha256:` 前缀 + 43 字符 base64url |
| 私钥权限 | 同上 | Unix 下 `mode&0777 == 0600` |
| 证书字段 | 同上 | SAN 含 `127.0.0.1`/`::1`/`tigerAgent.local`；EKU=ServerAuth |
| 已过期证书 | 同上 | 启动时自动重签 |
| 白名单命中/未命中 | `internal/server/clientauth_test.go` | 命中握手成功；未命中 `ErrClientNotPaired` |
| pending 记录 | 同上 | 未配对握手失败后 `pending.json` 出现该指纹（含来源地址） |
| 并发写白名单 | 同上 | 原子替换，无损坏 |
| 非 Ed25519 客户端证书 | 同上 | 拒绝（RSA/ECDSA 均拒绝） |
| 缺 ClientAuth EKU | 同上 | 拒绝 |
| 撤销 | 同上 | 撤销后新握手失败；`--drop-connections` 关闭既有连接 |
| `--replace` 原子替换 | 同上 | 批准新指纹后旧条目消失，不存在新旧并存；`name`/`paired_at` 继承 |
| pending TTL 与去重 | 同上 | 同指纹重复失败不新增条目；超 24h 或超 100 条被清理 |
| 明文 TCP 守卫 | `internal/cmd/*_test.go` | 非环回 + `--tls=off` 无 `--allow-plaintext-tcp` → 启动失败并给出可操作提示 |

### 13.2 端到端测试

`internal/server/e2e_tls_test.go`：

1. 服务端启动（临时数据目录）→ 生成服务端密钥/证书 → 打印指纹。
2. 客户端生成 Ed25519 设备证书 → 未配对连接 → 握手失败（`ErrClientNotPaired`），且 `pending.json` 有记录。
3. `Approve(fp)` → 重连成功 → `GET /v1/workspaces` 200。
4. 服务端指纹 pin 错误 → `ErrFingerprintMismatch`（业务请求根本没发出）。
5. 撤销 → 新连接失败；已建立连接在 `--drop-connections` 下被关闭。
6. SSE：认证通过后 `/v1/workspaces/{id}/events` 持续接收事件，连接复用不重复握手。
7. 证明会话恢复未启用：握手后 `ConnectionState().DidResume == false`。
8. 密钥丢失重配：配对成功 → 客户端丢弃密钥并重新生成 → 握手失败且进入 pending → `Approve(new, Replace(old))` → 连接成功，白名单中只剩新指纹，旧指纹连接被拒。
9. 明文请求打到 TLS 端口 → 连接被拒，服务端日志记录 `first record does not look like a TLS handshake`。
10. **桌面端 transport 等价性**（桌面端 Rust 侧，见 §11.11）：同一份 `Settings` 下 `local` 与 `remote` 两种 transport 请求同一组端点返回结构一致。

### 13.3 安全回归清单（每 PR 必跑）

- [ ] `VerifyPeerCertificate` 无早退分支，未配对一律返回错误
- [ ] `SessionTicketsDisabled == true`（mTLS 模式）
- [ ] 客户端无“跳过证书校验”或“明文重试”路径（Go 与桌面端 Rust 双侧检查）
- [ ] 桌面端自定义 verifier 未把 `verify_tls12_signature` / `verify_tls13_signature` 改成 `Ok(())`（§11.8）
- [ ] 桌面端 `remote` 模式无 sidecar spawn、无“失败回退本地”（§11.2）
- [ ] 日志不打印私钥；只打印指纹
- [ ] `clients.json` / `pending.json` / 私钥文件权限为 0600，目录 0700
- [ ] 拒绝 TLS 1.2（`openssl s_client -tls1_2` 应失败）
- [ ] `gosec` / `golangci-lint` 无新增高危告警

---

## 14. 性能评估

| 指标 | 预期 | 验证方式 |
|------|------|----------|
| 首次握手（本地环回，含客户端证书） | 1–3 ms | `go test -bench=Handshake` |
| Ed25519 签名 + 验证 | 各 ~20–50 µs | 微基准 |
| 大响应体吞吐（20MB 附件） | 与明文差 < 5% | `benchstat` 对比 `Serve` vs `ServeTLS` |
| SSE 长期连接开销 | 基本为零（每帧 16B tag） | 事件压测 1k events/s |
| 内存 | 每连接 +~16KB | pprof |

补充：

- 会话恢复被禁用，每次连接都是完整握手；由于客户端使用 keep-alive/长连接，实际握手次数极少。
- 与自研 Noise 相比：单包加解密开销持平，握手同为 1-RTT；TLS 多几十微秒的 X.509 解析。
- 本项目瓶颈在 LLM 调用与 JSON 编解码（秒级），认证与加密开销占比 < 1%。
- **桌面端口径**：`local` 模式（默认）走 unix/npipe，零握手、零证书读取，性能与改动前完全一致；`remote` 模式只在每次建连时多一次 1-RTT 握手（本地环回 1–3 ms，局域网 RTT 量级），SSE 长连接复用后开销可忽略。因此**不要**为性能在桌面端增加"会话票据复用"——它正是撤销失效的根源（§12.2）。

---

## 15. 兼容性与迁移

### 15.1 破坏性变更

`tcp://` 默认要求 TLS + Ed25519 客户端认证，属于**破坏性变更**：现有匿名访问 `tcp://` 的旧客户端会立即失败，且**没有任何"配置一个字符串就能连上"的兼容路径**。

迁移路径：

| 阶段 | 行为 | 时间窗 |
|------|------|--------|
| P0（本 PR） | `tcp` 默认 TLS + mTLS；`--tls=off --tls-client-auth=none --allow-plaintext-tcp` 作为逃生阀 | — |
| P1（+1 版本） | 逃生阀保留，启动日志与 `/v1/version` 标注 `insecure` | 1 个版本周期 |
| P2 | 移除逃生阀：非环回 TCP 需环境变量 `TIGERAGENT_UNSAFE_TCP=1` | 视客户端进度 |

`unix` / `npipe` 行为完全不变，现有 Go 客户端在本地场景零影响。

**桌面端影响面**：桌面端默认 `local` 模式，因此本变更对现有桌面用户是**非破坏性**的——升级后仍是本地服务端 + 本地传输（服务端需另行安装），不需要证书、不需要配对。只有主动切到 `remote` 模式时才涉及 TLS/mTLS。这也是本文档把“桌面端 remote 模式”单独列出里程碑（§16 M4）的原因：服务端先落地，桌面端再跟进，两者可独立发布。

### 15.2 客户端探测与引导

1. 客户端按自己保存的模式直接发起正确协议：`local` 走 unix/npipe，`remote` **第一条字节就是 TLS**；
2. **禁止“先发明文请求、失败再改走 TLS”**：明文请求一旦发出，路径与业务语义已经泄露给链路，且服务端日志会被 `first record does not look like a TLS handshake` 刷屏（v0.3 更正 v0.2 的试探式写法）；
3. 握手错误按 §11.7 / 附录 A 分类：`Unpaired` → 展示设备指纹并引导服务端 `pair --approve`，`FingerprintMismatch` → 红色阻断；
4. 老服务端（`/v1/version` 无 `tls_required`）在 `remote` 模式下直接判为不兼容，**不降级明文**；只有用户在设置里显式选择 `local` 才回到无 TLS 路径，UI 必须标明“本地传输，未加密但受操作系统权限保护”。

### 15.3 回滚

- `--tls=off --tls-client-auth=none --allow-plaintext-tcp` → 立即退回明文（临时排障用）。
- 删除 `clients.json` 不影响服务端证书；删除 `server.key`/`server.crt` 会触发重新生成（所有客户端需重新 pin）。
- `unix`/`npipe` 部署不受任何影响。

---

## 16. 里程碑

| 里程碑 | 内容 | 验收标准 |
|--------|------|----------|
| **M1**（1–2 天） | `CertStore` 生成/加载/指纹、TLS listener、`--tls-*` flags、`/v1/tls/info`、客户端白名单 + pending 记录 | `go test ./internal/server/...` 全绿；`curl` 带客户端证书能连通已配对指纹 |
| **M2**（2–3 天） | Go 客户端设备密钥/证书 + 服务端 pin、`clients`/`pair --approve` 子命令、e2e（未配对拒绝/配对成功/指纹不匹配）、启动日志打印服务端指纹与配对指引 | e2e 全绿；`internal/client` 能连接 TLS server |
| **M3**（2 天） | `--revoke` + `--drop-connections`、配对窗口、`--import`、`Options.Server` 配置 + schema、`version` 新字段、多设备列表 | 撤销/窗口/导入 e2e 通过；schema 校验通过 |
| **M4**（4–5 天，桌面端） | 收敛 `default_host()` → `AppState.transport()`/`mode()`；**模式自动识别**（§11.2.2）与状态栏（§11.2.3）；`AgentTransport::Tcp` + `AgentStream::Tls`；设备身份（§11.4）、pin 存储（§11.5）、设置页/文案（§11.6）；**远程能力门控**（§11.2.4：配置写入走 `config/set`、工作目录以服务端为准、隐藏启停/本机打开入口、硬件信息标注本机） | §11.11 全部用例通过；`local` 模式回归零差异；两台机器手工验收第 5 条通过 |
| **M5**（1 天） | 性能基准、安全回归清单（含 §13.3 桌面端两条）、`docs/server-api.md` + 桌面端文档更新、迁移说明 | benchstat 报告；文档评审通过 |

---

## 17. 待审核决策点

| # | 决策 | 选项 | 结论 |
|---|------|------|------|
| Q1 | `tcp` 是否默认强制 TLS | (a) 强制 (b) 默认 off 但告警 | **(a)**：TCP 无 OS 权限保护，默认必须安全 |
| Q2 | 客户端认证方式 | (a) token (b) mTLS | **已定 (b)**：仅 Ed25519 客户端证书，**不使用 token**（v0.2） |
| Q3 | 是否禁用会话恢复 | (a) 禁用（撤销即时生效） (b) 启用（省握手） | **(a)**：安全 > 1–3ms 握手 |
| Q4 | 证书轮换策略 | (a) 10 年不自动轮换 (b) 到期自动重签 | **(a)+到期告警**：无人值守场景自动轮换易中断 |
| Q5 | 指纹载体 | (a) SPKI (b) 整证书 DER | **(a) SPKI**：换证不换钥免重新配对 |
| Q6 | 是否保留明文逃生阀 | (a) 永久保留 (b) 两版本后移除 | **(b)**：逃生阀是最易被利用的降级路径 |
| Q7 | 首连配对默认策略 | (a) 必须显式 `--approve` (b) 默认自动批准 | **(a)**：自动批准等于无认证 |
| Q8 | `/v1/tls/info` 匿名 | (a) 匿名（仅公钥指纹） (b) 需认证 | **(a)**：但仅“应用层免凭据”；mTLS 下未配对仍握手失败，不能用于首连发现（§9.3） |
| Q9 | 是否提供设备密钥备份/找回 | (a) 不提供，丢失即重配（§8.8） (b) 提供加密导出的恢复文件 | **(a)**：任何恢复通道都是可被窃取的第二把钥匙；如需，后续以"加密导出"形式补充，且默认关闭 |
| Q10 | 桌面端是否默认暴露远程模式 | (a) 默认 `local`，用户显式切换到 `remote` (b) 首次启动让用户二选一 | **(a)**：绝大多数用户是单机部署，不能为一个少数场景增加首屏决策负担 |
| Q11 | 桌面端设备私钥存储 | (a) 优先 OS 凭据库，文件 0600 回退 (b) 只用应用私有文件 | **(a)**：文件回退保证 Windows/Linux 旧环境可用，但重装/复制风险显著更高（T6） |
| Q12 | 是否支持扫码配对 | (a) 只解析配对 URI 文本（服务端负责渲染二维码） (b) 桌面端集成摄像头解码 | **(a)**：桌面端 `qrcode` crate 只能生成不能解码；为一次性场景引入摄像头/解码依赖不划算 |
| Q13 | 远程模式如何选服务端工作目录 | (a) 手输绝对路径 + 创建失败回显 (b) 新增只读目录浏览端点 `GET /v1/fs/dirs` | **(a) 先落地，(b) 作为 P1 可选**：目录浏览是按路径读服务端，必须 mTLS + 白名单 + `EvalSymlinks` 校验（§11.2.4），不跟着首个版本一起上 |
| Q14 | 远程模式首页硬件信息 | (a) 保留本机采集并标注“本机” (b) 新增服务端规格端点 | **(a)**：桌面端本机规格对用户仍有价值（例如判断能否本地跑模型）；服务端规格等到有需求再加端点 |

---

## 18. 实施状态（v0.5）

### 18.1 已实现

| 范围 | 文件 | 说明 |
|---|---|---|
| 服务端身份 | `internal/server/tls.go` | `CertStore`（Ed25519 密钥/自签证书、过期重签、`RegenerateKeys`/`RegenerateCert`）、`SPKIFingerprint`、`ServerTLSConfig`（TLS 1.3、`SessionTicketsDisabled`、`RequireAnyClientCert` + 白名单校验） |
| 客户端白名单 | `internal/server/clientauth.go` | `clients.json`/`pending.json`/`pair_window.json`，原子写、0600、pending 24h/100 条、`last_seen` 每分钟节流、`--replace` 原子替换、跨进程 `Watch` |
| 连接登记 | `internal/server/conn_track.go` | 连接→指纹登记（`ConnContext`/`ConnState`）、`DropConnections`、撤销轮询（2s） |
| 端点 | `internal/server/tls_handlers.go`、`proto.go` | `GET /v1/tls/info`；`/v1/version` 增加 `tls_required`/`client_auth` |
| CLI | `internal/cmd/tls.go`、`clients.go`、`device.go` | `--tls*` 系列 flag、非环回明文守卫、`--print-fingerprint`、`clients`、`pair --approve/--revoke/--import/--window/--replace/--qr/--close-window`、`device` |
| 配置 | `internal/config/config.go`、`schema.json` | `options.server`（tls/cert_file/key_file/cert_validity_days/client_auth/pinned_clients/pair_window/pair_auto_approve/allow_plaintext_tcp） |
| Go 客户端 | `internal/client/tls.go` | `EnableTLS`（SPKI pin、设备证书、TLS 1.3）、`LoadOrCreateDevice`、`ErrFingerprintMismatch`/`ErrClientNotPaired` |
| 桌面端传输 | `desktop/src-tauri/src/common/agent_http.rs` | `AgentTransport::Tcp`、`AgentStream::Tls`、rustls SPKI pin 校验、`active_transport()/set_active_transport()` |
| 桌面端身份/模式 | `common/device_identity.rs`、`common/server_mode.rs` | 本机 rcgen 自签设备身份、SPKI 指纹、`local`/`remote` 解析（环回地址按本地处理） |
| 桌面端 UI/命令 | `pages/settings.rs`、`src/views/settings.js` | `get_server_connection` / `set_server_connection` / `prepare_device_identity` / `test_server_connection` + 设置页「服务端连接」面板 |
| 测试 | `internal/server/tls_test.go`、`clientauth_test.go`、`e2e_tls_test.go`、`internal/client/tls_test.go` | 指纹稳定/格式、私钥权限、过期重签、配对/撤销/替换/pending 去重 TTL、配对窗口跨进程、未配对拒绝、pin 不匹配、TLS 1.2 拒绝、明文拒绝、连接登记与断开 |

验证命令：

```bash
go build ./...
go test ./internal/server/ -run 'TestCertStore|TestClientStore|TestTLS|TestServerTLS|TestParseFingerprint' -count=1
go test ./internal/client/ ./internal/cmd/ ./internal/config/ -count=1
cd desktop/src-tauri && cargo check --lib
```

### 18.2 与设计稿的偏差（均为有意）

1. **`pair --qr` 只输出配对 URI**，不渲染终端二维码：仓库没有二维码编码依赖，为一个可选便利引入新依赖不划算。URI 本身可粘贴进桌面端设置页；需要二维码时用任意二维码 App 自行转换。
2. **桌面端不打包服务端，设备身份本机自签**：`tauri.conf.json` 去掉 `bundle.externalBin` 与 prepare 钩子，CI 不再 checkout `adm-binaries`；身份改由 `rcgen`（ring 后端，Ed25519）在 `common/device_identity.rs` 生成，Rust 侧不再调用 sidecar。`local` 模式因此改为「程序目录 → PATH」发现用户自行安装的服务端，缺失且本机无已运行 server 时报错并引导远程模式（§11.1/§11.2.1）。
3. **远程撤销是跨进程生效**：CLI 写 `clients.json`，运行中的服务端每 2s 轮询比对并在指纹消失时断开活连接；`--drop-connections` 因此只是语义开关（不断言能立即返回断开数量）。配对窗口同理落在 `pair_window.json`。
4. **桌面端环回地址按本地模式处理**：`server.remote.addr` 为 `127.0.0.0/8`、`::1`、`localhost` 时不走 TLS，直接使用本地传输（§11.2.2 2b 的“localProbe 成功”分支，解析阶段无异步探活，直接取更安全的本地路径）。
5. **桌面端 UI 只覆盖设置页**：§11.2.4 的“隐藏本机目录选择/启停按钮/文件管理器入口”随首次真正启用 remote 模式时一并处理；当前 remote 模式已跳过 sidecar 拉起，但工作目录仍沿用设置里的服务端侧路径（需在服务端存在）。

### 18.3 已知未覆盖

- 桌面端 `remote` 模式下“打开文件/在文件管理器中显示”类入口尚未隐藏（§11.2.4 表格最后两行），下次前端迭代处理。
- 桌面端 `local` 模式的服务端路径仅支持「程序目录 / PATH」自动发现，尚未提供“手动选择服务端可执行文件”的设置项。
- 英文 i18n 映射未补齐（新增文案回退中文，符合“原文即 key”的约定）。
- `internal/server/e2e_tls_test.go` 用轻量 handler 覆盖 TLS 层与 `/v1/tls/info`，未跑完整 backend；完整业务端点复用现有 `e2e_test.go`（明文本地传输）回归。

---

## 附录 A：错误码

TLS 层失败不会到达 HTTP 层，因此没有 HTTP 状态码：

| 阶段 | 原因 | 客户端表现 | 服务端日志 |
|------|------|-----------|-----------|
| 握手 | 未提供客户端证书 | `tls: certificate required` | `client certificate missing from=<addr>` |
| 握手 | 非 Ed25519 客户端证书 | `bad certificate` | `client key is not ed25519 fp=<fp>` |
| 握手 | 缺 ClientAuth EKU | `bad certificate` | `client cert missing clientAuth EKU fp=<fp>` |
| 握手 | 指纹不在白名单 | `bad certificate` | `client certificate not paired fp=<fp> from=<addr>`（并写 pending） |
| 握手 | TLS 版本 < 1.3 | `protocol version not supported` | 同上 |
| HTTP | 明文请求打到 TLS 端口 | 连接被拒 | `first record does not look like a TLS handshake` |

客户端错误分类（`internal/client/errors.go` 扩展）：

```go
var (
	ErrFingerprintMismatch = errors.New("server fingerprint mismatch")
	ErrNoServerCert        = errors.New("server presented no certificate")
	ErrClientNotPaired     = errors.New("client certificate not paired")
	ErrPlaintextRejected   = errors.New("server requires TLS")
	ErrServerCertExpired   = errors.New("server certificate expired")
)
```

`classifyTLSError` 需把 Go 的 `tls.RecordHeaderError`、`*tls.CertificateVerificationError`、`remote error: tls: bad certificate` 映射为上表中的语义错误，供 UI 展示"未配对 → 去服务端批准"。

桌面端（Rust）不共用这套 Go 错误值，但**语义必须一一对应**：`FingerprintMismatch` / `ClientNotPaired` / `ProtocolVersion` / `TransportDown` 四类，映射规则见 §11.7。新增客户端语言时，先对齐这四类语义，再决定本地错误类型名。

---

## 附录 B：验证命令与远程部署清单

```bash
# 0) 准备一对客户端 Ed25519 密钥与自签证书（测试用）
openssl genpkey -algorithm Ed25519 -out client.key
openssl req -new -x509 -key client.key -out client.crt -days 3650 \
  -subj "/CN=test-client" -addext "extendedKeyUsage=clientAuth"

# 1) 确认只协商 TLS 1.3（1.2 必须失败）
openssl s_client -connect 127.0.0.1:18471 -tls1_2 </dev/null
openssl s_client -connect 127.0.0.1:18471 -tls1_3 -cert client.crt -key client.key </dev/null

# 2) 计算服务端 SPKI 指纹（应与启动日志一致）
openssl s_client -connect 127.0.0.1:18471 </dev/null 2>/dev/null \
  | openssl x509 -pubkey -noout \
  | openssl pkey -pubin -outform DER \
  | openssl dgst -sha256 -binary \
  | openssl base64 -A | tr '+/' '-_' | tr -d '='

# 3) 计算客户端指纹（用于 tigerAgent pair --approve）
openssl x509 -in client.crt -pubkey -noout \
  | openssl pkey -pubin -outform DER \
  | openssl dgst -sha256 -binary | openssl base64 -A | tr '+/' '-_' | tr -d '='

# 4) 已配对客户端访问（--pinnedpubkey 使用标准 base64，含 '=' 填充）
curl --cert client.crt --key client.key \
     --pinnedpubkey 'sha256//3q2-7wq0kKz0Yb6Nq1m+XJ0r6cQdP1sT4vY8uH2jL5o=' \
     https://127.0.0.1:18471/v1/workspaces

# 5) 未带客户端证书（应失败）
curl -k https://127.0.0.1:18471/v1/workspaces

# 6) 匿名端点
curl -k https://127.0.0.1:18471/v1/tls/info

# 7) 确认明文被拒
curl -v http://127.0.0.1:18471/v1/tls/info
```

### B.2 远程模式最小部署清单（两台机器）

```bash
# ── 服务端（远程 Linux/macOS/Windows 主机）──────────────────
tigerAgent server --host tcp://0.0.0.0:18471     # 首启自动生成 Ed25519 证书，日志打印指纹
tigerAgent --print-fingerprint                   # 需要时单独查看指纹
tigerAgent pair --qr --addr tcp://192.168.1.20:18471   # 可选：把地址+指纹给客户端

# 防火墙放行 18471（仅内网/白名单来源更佳）

# ── 桌面端（家用电脑）────────────────────────────────────
# 1. 设置 → 服务端连接 → 远程：粘贴配对 URI（或手填 addr + 指纹）
# 2. 首次“测试连接”必然失败（未配对）→ 点“复制本设备指纹”
# 3. 回到服务端终端批准：
tigerAgent clients                               # 查看 pending 列表
tigerAgent pair --approve sha256:<设备指纹> --name "家用笔记本"
# 4. 桌面端重新“测试连接” → 成功；此后所有工作目录/会话/附件都在服务端

# ── 回滚到本地模式 ──────────────────────────────────────
# 设置 → 服务端连接 → 本地 → 重新检测（重新拉起/复用本机 sidecar，不再使用 TLS）
```
