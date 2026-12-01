# Tiger Agent（tigerAgent）

> 本地优先的 AI 编码助手：单个 Go 二进制同时提供 Agent 服务端与内嵌 Web UI，模型由你决定。

Go 服务端驱动 Agent 回合循环与工具执行（读代码、改文件、跑命令、修测试、提交 Git）。浏览器打开 `/app/` 即可使用 Agent、模型管理、项目管理、技能与设置 **5 个视图**；模型可以是任意 OpenAI 兼容的云端 API，也可以是本机的 llama.cpp / Ollama / vLLM。

| 组成 | 位置 | 说明 |
| --- | --- | --- |
| 服务端 + CLI + Web UI | [`main.go`](main.go)、[`internal/`](internal/) | 单个 Go 二进制，**只提供 server 模式**；Web UI 由 `go:embed` 内嵌，对外提供 HTTP API + SSE 事件流 |
| Web UI 源码 | [`internal/server/webui/`](internal/server/webui/) | 原生 HTML/CSS/JS，无构建步骤；与二进制同版本分发 |
| 协议与设计文档 | [`docs/`](docs/) | API 契约、hooks、项目管理等 |

- API 文档：[docs/server-api.md](docs/server-api.md)
- 预编译包：[GitHub Releases](https://github.com/litai686/TigerAgent/releases)

---

## 核心能力

- **自主回合循环**：观察 → 规划 → 执行 → 校验；空输出重试、重复调用检测、假完成检测，长任务不会莫名中断。
- **内置工具集**：内置 bash、view / edit / multiedit / write、grep / glob / ls、todos、job_output / job_kill、fetch / web_search / download、sourcegraph、recall、子代理等工具，MCP 工具按配置动态追加。
- **Skills 按需加载**：内置 skill 嵌入二进制分发，仓库级 skill 放在 `.agents/skills/`，同一套流程写一次、跨会话复用。
- **MCP 直连**：接入任意 MCP 服务器，工具 JSON Schema 原样透传（`$ref` 与组合关键字不丢）。
- **长上下文不崩**：自动压缩 + 确定性事实块 + 归档编号 `#N`，需要细节时用 `recall` 取回。
- **每轮可撤销**：git 仓库中每轮开始前保存工作树快照，一键回退本轮改动。
- **多会话并行**：可选同目录多会话并行（最多 3 个），进程级文件写锁 + 读后写守卫。
- **模型自由**：任意 OpenAI 兼容接口；推理强度、思考开关、子代理独立模型均可配置。
- **Hooks**：`PreToolUse` 钩子可拦截、改写工具输入、注入上下文或自动批准。
- **边界与安全**：权限请求、bash 只读白名单、hooks 拦截、工作区包含性校验与符号链接防护。

---

## 架构

```
浏览器
  │  HTTP 同源请求 + HttpOnly cookie 会话
  ▼
tigerAgent 服务端（Go 单二进制）
  ├─ /app/     内嵌 Web UI（go:embed）
  ├─ /v1/*     REST + SSE 事件流
  └─ /web/api  登录 / 会话 / 登出
  ▼
模型（云端 API 或本机推理服务，OpenAI 兼容协议）
```

服务端只支持 **tcp** 监听（默认 `tcp://127.0.0.1:6464`），以纯 HTTP 提供 Web UI 与 API。浏览器通过启动日志打印的 token 登录，登录后使用 `tiger_web` HttpOnly cookie 鉴权；服务端不提供桌面安装包、Admin 页面或 Bearer/连接串模式。

远程访问建议只绑定可信内网，或在前置反向代理 / 隧道（WireGuard、Tailscale、Nginx 等）后面终止 TLS；服务端自身不管理证书。

---

## 快速开始

### 1. 启动服务端

```bash
# 默认只监听本机（127.0.0.1:6464）
tigerAgent

# 监听所有网卡（请配合防火墙 / VPN 使用）
tigerAgent --host tcp://:6464

# 指定数据目录与调试日志
tigerAgent --data-dir /path/to/data --debug
```

启动后终端会打印：

```
Web UI: http://127.0.0.1:6464/app/
Web token: <token>
```

### 2. 打开 Web UI

浏览器访问 `http://<服务端地址>:6464/app/`，输入启动日志中的 token 登录。token 只保存在 HttpOnly cookie 中，退出登录或会话过期后需要重新输入。

### 3. 配置模型

首次启动会在数据目录写入 `tigerAgent.json`，默认使用内置池模型 `tigerAgent/adm-models`（自动轮询可用后端），无需本地推理服务；可在 Web 设置页修改 provider 与模型。

### 4. 部署脚本

`scripts/install-server.sh` 会按当前系统的 OS / 架构挑选 GitHub Releases 中最新的 `*_server` 产物，校验 sha256 后安装到 `~/.local/bin`，用 nohup 后台启动，并回显 Web UI 地址与 token：

```bash
bash scripts/install-server.sh
# 指定版本 / 安装目录 / 监听地址
TIGER_VERSION=0.0.1 TIGER_INSTALL_DIR=/opt/tiger TIGER_HOST=tcp://:6464 bash scripts/install-server.sh
```

Linux 服务器要开机自启、崩溃自动拉起时使用 systemd 版本（仅 Linux）：

```bash
bash scripts/install-server-systemd.sh          # 用户级单元
sudo bash scripts/install-server-systemd.sh     # 系统级单元
```

---

## 认证与安全

- 登录端点：`POST /web/api/login`，请求体 `{"token":"<token>"}`；成功后返回 `tiger_web` HttpOnly cookie。
- 会话有效期 1 年；`GET /web/api/session` 查询当前会话，`POST /web/api/logout` 退出登录。
- 除 `GET /v1/health`、`GET /v1/version` 与登录端点外，其余 `/v1/*` 与 `/web/api/session` 均要求有效 cookie。
- 写请求需携带 `X-Requested-With: tigerAgent-web`（同源 CSRF 防护）。
- token 保存在 `<data-dir>/web/tokens.json`（0600），支持多个；`--rotate-token` 轮换全部 token（运行中的服务端 1 秒内生效）。
- **HTTP 是明文传输**：请只监听环回或可信内网；跨机访问请使用 VPN、SSH 隧道或前置 TLS 反向代理。

> token 就是全部凭据，服务端没有多用户账号体系；任何持有 token 的人登录后都是完整权限。

---

## 启动参数

服务端只有一个入口：直接启动即运行 Web 服务，不再提供 `dirs` / `models` / `projects` / `session` / `logs` / `stats` / `schema` / `eval` / `completion` 等本地子命令。

| 参数 | 说明 |
| --- | --- |
| `--host tcp://host:port` | 监听地址（默认 `tcp://127.0.0.1:6464`） |
| `--data-dir <path>` | 数据目录 |
| `--debug` | 调试日志 |
| `--rotate-token` | 轮换 Web 登录 token 并退出 |
| `--auto-exit` | 最后一个工作区移除后退出 |
| `--version` | 打印版本 |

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
.\build.ps1     # Windows：dist\tigerAgent.exe + dist\tigerAgent_<version>_Windows_x86_64_server.zip
./build.sh      # Linux / macOS：只编译本机二进制 dist/tigerAgent（发布包由 CI 生成）
```

### 测试 / 评测

```bash
go build ./...
go test ./internal/... -count=1
scripts/eval.ps1        # Windows；scripts/eval.sh 为 Linux / macOS
```

`eval` 是手动入口、**不接入构建链路**：退出码 `0` 通过 / `1` 回归 / `2` 跳过（无云端模型）。发布前建议跑一次。

---

## CI 与发布

[`.github/workflows/build.yml`](.github/workflows/build.yml) 只构建服务端：推送 `v*` 标签后 3 个平台并行编译，全部成功后由 `publish` 任务汇总产物、生成 `checksums.txt` 并发布 GitHub Release；手动触发（`workflow_dispatch`）只编译并上传 workflow artifact。

| 任务 | 运行环境 | 产物 |
| --- | --- | --- |
| `server-windows` | `windows-latest` | `tigerAgent_<版本>_Windows_x86_64_server.zip` |
| `server-darwin` | `macos-latest` | `tigerAgent_<版本>_Darwin_x86_64_server.tar.gz`、`tigerAgent_<版本>_Darwin_arm64_server.tar.gz` |
| `server-linux` | `ubuntu-latest` | `tigerAgent_<版本>_Linux_x86_64_server.tar.gz` |

服务端压缩包包一层同名目录，内含二进制、`LICENSE.md`、`README.md`、`completions/`、`manpages/`。

---

## 仓库结构

| 路径 | 内容 |
| --- | --- |
| `main.go`、`internal/` | Go 服务端 + CLI + 内嵌 Web UI（cobra 入口 `internal/cmd`，API 实现 `internal/server`，Agent 与工具 `internal/agent`） |
| `internal/server/webui/` | Web UI 源码与静态资源（`go:embed`） |
| `docs/` | 服务端 API、hooks、项目管理等协议 / 设计文档 |
| `.agents/skills/` | 仓库级 skill（`shell-builtins`、`builtin-skills` 等） |
| `scripts/` | 部署脚本、agent 行为 eval 与辅助脚本 |

## 文档导航

| 文档 | 内容 |
| --- | --- |
| [`docs/server-api.md`](docs/server-api.md) | 服务端 HTTP API 权威文档（端点、SSE 事件、认证） |
| [`docs/project-management-plan.md`](docs/project-management-plan.md) | 项目管理视图与服务端文件、Git 接口 |
| [`docs/hooks/README.md`](docs/hooks/README.md) | hooks 机制、示例与扩展规划 |
| [`docs/web-mode-refactor-plan.md`](docs/web-mode-refactor-plan.md) | Web 模式重构方案与实施记录 |
| [`AGENTS.md`](AGENTS.md) | 仓库总入口：范围、硬规则、命令速查 |

## 许可证

[FSL-1.1-MIT](LICENSE.md)（Functional Source License 1.1，每个版本在发布两年后自动转为 MIT）。
