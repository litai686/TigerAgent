# Tiger Agent（tigerAgent）

> 本地优先的 AI 编码助手：服务端跑 Agent，桌面端做界面，模型由你决定。

Go 服务端驱动 Agent 回合循环与工具执行（读代码、改文件、跑命令、修测试、提交 Git），Tauri 桌面端提供 Agent、模型管理、项目管理、源码管理、终端、技能与设置 **7 个视图**。两端独立构建、独立升级，一条连接串接入；模型可以是任意 OpenAI 兼容的云端 API，也可以是本机的 llama.cpp / Ollama / vLLM。

| 组成 | 位置 | 说明 |
| --- | --- | --- |
| 服务端 + CLI | [`main.go`](main.go)、[`internal/`](internal/) | 单个 Go 二进制，**只提供 server 模式**（交互式 TUI 已移除），对外暴露 HTTP API + SSE 事件流 |
| 桌面客户端 | [`desktop/`](desktop/) | Tauri 2 + 原生 HTML/CSS/JS；不打包、也不启动服务端，只做客户端 |
| 协议与设计文档 | [`docs/`](docs/) | API 契约、TLS 方案、hooks、项目管理、终端管理等 |

- API 文档：[docs/server-api.md](docs/server-api.md)
- 安全连接方案：[docs/tcp-tls-ecdsa.md](docs/tcp-tls-ecdsa.md)
- 预编译包与桌面安装包：[GitHub Releases](https://github.com/litai686/TigerAgent/releases)

---

## 核心能力

**Agent 侧（服务端）**

- **自主回合循环**：观察 → 规划 → 执行 → 校验；空输出重试、重复调用检测、假完成检测，长任务不会莫名中断。
- **内置工具集**：27 个内置工具（bash、view / edit / multiedit / write、grep / glob / ls、todos、job_output / job_kill、fetch / web_search / download、sourcegraph、recall、子代理，含 8 个 LSP 工具），MCP 工具按配置动态追加。
- **LSP 代码智能**：诊断、定义、引用、符号、调用层次、跨文件重命名与按符号替换，直接对接项目自己的语言服务器。
- **Skills 按需加载**：内置 skill 嵌入二进制分发，仓库级 skill 放在 `.agents/skills/`，同一套流程写一次、跨会话复用。
- **MCP 直连**：接入任意 MCP 服务器，工具 JSON Schema 原样透传（`$ref` 与组合关键字不丢）。
- **长上下文不崩**：自动压缩 + 确定性事实块 + 归档编号 `#N`，需要细节时用 `recall` 取回，128k 窗口也能跑完整段重构。
- **每轮可撤销**：git 仓库中每轮开始前保存工作树快照，一键回退本轮改动；非 git 目录会提前提示。
- **多会话并行**：可选同目录多会话并行（最多 3 个），进程级文件写锁 + 读后写守卫。
- **模型自由**：任意 OpenAI 兼容接口；推理强度、思考开关、子代理独立模型均可配置。
- **决策模式**：`choice` / `bool` / `score` 结构化输出，供前端做选择、确认与评分。
- **Hooks**：`PreToolUse` 钩子可拦截、改写工具输入、注入上下文或自动批准，兼容 Claude Code 写法。
- **边界与安全**：权限请求、bash 只读白名单、hooks 拦截、工作区包含性校验与符号链接防护。

**桌面端**

- **Agent 对话**：工具调用、文件改动、任务清单与撤销入口都在对话里；运行中可切换页面并保持状态，底部常驻服务端硬件与连接状态。
- **模型管理**：独立的模型管理 TAB，provider 增删改即时生效，云端模型改完无需重启服务端。
- **项目管理**：懒加载文件树浏览工作区，右侧「预览 / 差异」双 TAB；有 Git 变更的文件直接看差异并暂存，双击跳转。
- **源码管理**：VSCode 风格 Git 工作流——分支、提交信息、更改 / 已暂存与提交图一屏完成；split / unified 差异、子目录仓库与 SSE 自动刷新。
- **交互终端**：内嵌 xterm.js；服务端本机 PTY 或 `terminal-targets.json` 中的 SSH 目标，支持接管控制与只读模式，也能查看 Agent 后台作业输出。
- **Skills 与设置**：技能安装 / 卸载、服务端配置（provider / MCP / 代理 / 工作目录）全部落到服务端，桌面端保持纯 UI。
- **本地化与附件**：中英双语界面；剪贴板粘贴（三平台差异处理）与 PDF 分批转图。

---

## 架构

```
Tiger 桌面端（Tauri）
        │  TCP + TLS 1.3 · ECDSA P-256 指纹钉扎 · Bearer token
        ▼
tigerAgent 服务端（Go 单二进制）
        │  HTTP/1.1 + h2c：REST /v1 + SSE 事件流 + Swagger /v1/docs/
        ▼
模型（云端 API 或本机推理服务，OpenAI 兼容协议）
```

服务端同时支持 Unix Socket / Windows 命名管道 / TCP 三种宿主方式，多台设备可各用一条连接串接入；回合循环、上下文压缩、撤销、权限、hooks、会话持久化、LSP、MCP、Skills 全部在服务端完成。

### 支持的主机协议

| 协议 | 写法示例 | 说明 |
| --- | --- | --- |
| `unix` | `unix:///tmp/tigerAgent.sock` | Linux / macOS 默认；启动时自动清理残留的失效 socket |
| `npipe` | `npipe:////./pipe/tigerAgent.sock` | Windows 专用（go-winio），Windows 默认值 |
| `tcp` | `tcp://:18471` | 全平台；host 留空 = IPv4 + IPv6 双栈，桌面端 / 远程客户端通过它连接，默认启用 TLS + token |

默认 host 取值：

- Windows：`npipe:////./pipe/tigerAgent-<SID>.sock`
- Linux / macOS：`unix://<runtime-dir>/tigerAgent-<uid>.sock`（路径过长时回退到 `/tmp/tigerAgent-<uid>.sock`）

---

## 快速开始

### 1. 启动服务端

```bash
# 默认 host（Windows 命名管道 / Unix Socket）
tigerAgent

# 供桌面端或其它设备连接：暴露 TCP（host 留空 = IPv4+IPv6 双栈，默认启用 TLS 与 Bearer token）
tigerAgent --host tcp://:18471

# 指定数据目录与调试日志
tigerAgent --data-dir /path/to/data --debug
```

没有现成二进制时，`desktop/install-server.sh` 会按当前系统的 OS / 架构挑选 GitHub Releases 中最新的 `*_server` 产物，校验 sha256 后安装到 `~/.local/bin`，用 nohup 后台启动，并在终端回显管理界面地址 / 指纹 / token / 连接串；已安装同一版本时跳过下载，再次执行会自动停掉正在运行的服务端、覆盖二进制并重新启动：

```bash
bash desktop/install-server.sh
# 指定版本 / 安装目录 / 监听地址：TIGER_VERSION=0.0.1 TIGER_INSTALL_DIR=... TIGER_HOST=tcp://:18471
```

官方 Release 目前只提供 Linux x86_64 与 macOS x86_64 / arm64 服务端产物。

启动 TCP 监听后，服务端会在 stderr 打印一条客户端连接串（地址 + 服务端指纹 + token）：

```
tigerAgent://192.168.1.20:18471?fp=sha256:…&token=…
```

### 2. 连接桌面端

安装 [Releases](https://github.com/litai686/TigerAgent/releases) 中的 Tiger 安装包，在「设置 → 服务端连接」粘贴上面的连接串即可。桌面端只负责界面，不启动服务端进程。

### 3. 配置模型

首次启动会在数据目录写入 `tigerAgent.json`，并预置一个指向 `http://127.0.0.1:1010/v1` 的本地 OpenAI 兼容 provider 作为占位；把 base URL / API key / 模型改成你自己的即可。`tigerAgent models` 可列出当前可用模型，`tigerAgent dirs` 可查看实际配置路径。

常用入口：

```bash
GET  /v1/health    # 存活探测（免认证）
GET  /v1/version   # 版本与认证模式（免认证）
GET  /v1/docs/     # Swagger UI
GET  /admin/       # 浏览器管理界面（token 管理、活跃连接）
```

---

## 传输、认证与安全

- `unix` / `npipe` 监听不启用 TLS 与 token，依靠文件系统 / 管道 ACL 保护。
- `tcp://` 监听默认启用 **TLS 1.3**：服务端使用自签 ECDSA P-256 证书，客户端通过 SPKI 指纹钉扎服务端身份；每个请求需携带 `Authorization: Bearer <token>`。
- 除 `GET /v1/health`、`GET /v1/version`、`GET /v1/tls/info` 外，其余 `/v1/*`（含 SSE）缺少或带错 token 时返回 `401`。
- token 保存在 `<data-dir>/tls/tokens.json`（0600），支持多个；`--print-connection` 重新打印连接串，`--rotate-token` 轮换全部 token（运行中的服务端 1 秒内生效）。
- 浏览器打开 `https://<服务端地址>/admin/`，用服务端指纹 + 任一有效 token 登录，可生成 / 删除 token、复制连接串、查看客户端活跃连接。
- 相关参数：`--tls auto|on|off`、`--tls-cert` / `--tls-key`（自定义证书，密钥须为 ECDSA P-256）、`--tls-regenerate`、`--allow-plaintext-tcp`（危险）。

> token 就是全部凭据，服务端没有多用户账号体系；请只监听本机或可信内网，跨机访问保留 TLS 与指纹校验，不要直接暴露到公网。

---

## CLI 命令

| 命令 | 说明 |
| --- | --- |
| `tigerAgent` | 启动 API 服务（默认行为） |
| `tigerAgent dirs` | 显示配置 / 数据目录 |
| `tigerAgent models` | 列出已配置 provider 的可用模型 |
| `tigerAgent projects` | 列出项目目录 |
| `tigerAgent session list\|show\|last\|delete\|rename` | 管理会话（支持 `--json`） |
| `tigerAgent logs [-f] [-t N]` | 查看 / 跟踪日志 |
| `tigerAgent stats` | 生成使用统计报告 |
| `tigerAgent schema` | 输出 `tigerAgent.json` 的 JSON Schema |
| `tigerAgent eval` | 运行 agent 行为评测（开发用，见 [脚本](scripts/eval.sh) / [计划](desktop/doc/agent-eval-harness-plan.md)） |
| `tigerAgent completion <shell>` | 输出 shell 补全脚本 |
| `tigerAgent --print-connection` / `--rotate-token` / `--print-fingerprint` | 打印连接串 / 轮换 token / 打印指纹后退出 |

全局参数：`--host`、`--cwd`、`--data-dir`、`--debug`。

---

## 从源码构建

### 服务端（Go 1.26.4+，见 `go.mod`）

```bash
# 快速编译（本地调试）
go build -o dist/tigerAgent .        # Linux / macOS
go build -o dist\tigerAgent.exe .    # Windows
```

带版本信息编译（与发布包一致）：

```bash
# Windows (PowerShell)
$VERSION = "0.4.5"
go build -trimpath -ldflags "-s -w -X github.com/tigerAgent/tigerAgent/internal/version.Version=$VERSION -X github.com/tigerAgent/tigerAgent/internal/version.Commit=unknown -X github.com/tigerAgent/tigerAgent/internal/version.BuildID=unknown" -o dist\tigerAgent.exe .
```

```bash
# Linux / macOS
VERSION="$(sed -n 's/.*Version = "\([^"]*\)".*/\1/p' internal/version/version.go)"
CGO_ENABLED=0 go build -trimpath \
  -ldflags "-s -w -X github.com/tigerAgent/tigerAgent/internal/version.Version=${VERSION} -X github.com/tigerAgent/tigerAgent/internal/version.Commit=unknown -X github.com/tigerAgent/tigerAgent/internal/version.BuildID=unknown" \
  -o dist/tigerAgent .
```

一键打包：

```bash
.\build.ps1     # Windows：dist\tigerAgent.exe + dist\tigerAgent_<version>_Windows_x86_64_server.zip（含 completions/ 与 manpages/）
./build.sh      # Linux / macOS：只编译本机二进制 dist/tigerAgent（发布包由 CI 生成）
```

### 桌面端（一律使用 `pnpm`）

```bash
cd desktop
pnpm install
pnpm tauri:dev                     # 热重载开发
pnpm tauri:build:windows           # 生产构建（另有 :macos / :linux）
pnpm typecheck                     # 前端类型检查
```

Rust 工具链与各平台系统依赖见 [`desktop/AGENTS.md`](desktop/AGENTS.md) 与 [`desktop/doc/build-and-release.md`](desktop/doc/build-and-release.md)。

### 测试 / 评测

```bash
go build ./...
go test ./internal/... -count=1
scripts/eval.ps1        # Windows；scripts/eval.sh 为 Linux / macOS
cd desktop && pnpm typecheck
```

`eval` 是手动入口、**不接入构建链路**：退出码 `0` 通过 / `1` 回归 / `2` 跳过（无云端模型）。发布前建议跑一次。

---

## CI 与发布

[`.github/workflows/build.yml`](.github/workflows/build.yml) 是服务端与桌面端统一的 CI：推送 `v*` 标签后 **6 个任务并行编译**，全部成功后由 `publish` 任务汇总产物、生成 `checksums.txt` 并发布 GitHub Release；手动触发（`workflow_dispatch`）只编译并上传 workflow artifact。

| 任务 | 运行环境 | 产物 |
| --- | --- | --- |
| `server-windows` | `windows-latest` | `tigerAgent_<版本>_Windows_x86_64_server.zip` |
| `server-darwin` | `macos-latest` | `tigerAgent_<版本>_Darwin_x86_64_server.tar.gz`、`tigerAgent_<版本>_Darwin_arm64_server.tar.gz` |
| `server-linux` | `ubuntu-latest` | `tigerAgent_<版本>_Linux_x86_64_server.tar.gz` |
| `desktop-windows` | `windows-latest` | `Tiger_<版本>_x64-setup_desktop.exe`（NSIS，自签名） |
| `desktop-macos` | `macos-latest` | `Tiger_<版本>_aarch64_desktop.dmg`（自签名） |
| `desktop-linux` | `ubuntu-22.04` | `Tiger_<版本>_amd64_desktop.deb`、`Tiger_<版本>_amd64_desktop.AppImage` |

产物名统一带类型标记：服务端 `_server`、客户端 `_desktop`，避免同一 Release 里两类包混淆。`publish` 只上传带这两个后缀的产物，并在发布前清空该标签 Release 的既有资产，同一标签重跑不会残留旧文件。

服务端压缩包包一层同名目录，内含二进制、`LICENSE.md`、`README.md`、`completions/`、`manpages/`。

---

## 仓库结构

| 路径 | 内容 |
| --- | --- |
| `main.go`、`internal/` | Go 服务端 + CLI（cobra 入口 `internal/cmd`，API 实现 `internal/server`，Agent 与工具 `internal/agent`） |
| `desktop/src/` | 桌面端前端 SPA（原生 HTML / CSS / JS，无框架；视图：agent / models / projects / scm / terminal / skills / settings） |
| `desktop/src-tauri/` | Tauri Rust 后端（命令、下载链路、自升级） |
| `desktop/doc/`、`desktop/website/` | 桌面端文档与官网 |
| `docs/` | 服务端 API、TLS 方案、hooks、项目管理、终端管理等协议 / 设计文档 |
| `.agents/skills/` | 仓库级 skill（`shell-builtins`、`builtin-skills` 等） |
| `scripts/` | agent 行为 eval 与辅助脚本 |

## 文档导航

| 文档 | 内容 |
| --- | --- |
| [`docs/server-api.md`](docs/server-api.md) | 服务端 HTTP API 权威文档（端点、SSE 事件、认证） |
| [`docs/tcp-tls-ecdsa.md`](docs/tcp-tls-ecdsa.md) | TCP + TLS（ECDSA P-256）传输、连接串与管理界面 |
| [`docs/desktop-server-settings.md`](docs/desktop-server-settings.md) | 桌面端纯 UI 化：配置全部落到服务端 |
| [`docs/project-management-plan.md`](docs/project-management-plan.md) | 项目管理 / 源码管理视图与服务端文件、Git 接口 |
| [`docs/terminal-management-plan.md`](docs/terminal-management-plan.md) | 终端标签页：本机 PTY + SSH 目标（服务端代理） |
| [`docs/hooks/README.md`](docs/hooks/README.md) | hooks 机制、示例与扩展规划 |
| [`desktop/AGENTS.md`](desktop/AGENTS.md) | 桌面端开发命令、代码地图与文档索引 |
| [`AGENTS.md`](AGENTS.md) | 仓库总入口：范围划分、硬规则、命令速查 |

## 许可证

[FSL-1.1-MIT](LICENSE.md)（Functional Source License 1.1，每个版本在发布两年后自动转为 MIT）。
