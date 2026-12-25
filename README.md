# Tiger Agent（tigerAgent）

> 本地优先的 AI 编码助手：单个 Go 二进制同时提供 Agent 服务端与内嵌 Web UI，模型由你决定。

Go 服务端驱动 Agent 回合循环与工具执行（读代码、改文件、跑命令、修测试、提交 Git）。浏览器打开 `/app/` 即可使用 **Agent、模型、项目、技能、统计、设置** 6 个视图；模型可用内置池模型 `tigerAgent/auto-model`（无需自备推理服务），也可接任意 OpenAI 兼容 API，或 Anthropic / Google / Vertex / Bedrock / OpenRouter / Vercel / Azure 等协议的云端服务。

| 组成 | 位置 | 说明 |
| --- | --- | --- |
| 服务端 + CLI + Web UI | [`main.go`](main.go)、[`internal/`](internal/) | 单个 Go 二进制，**只提供 server 模式**；Web UI 由 `go:embed` 内嵌，对外提供 HTTP API + SSE 事件流 |
| Web UI 源码 | [`internal/server/webui/`](internal/server/webui/) | 原生 HTML/CSS/JS，无构建步骤；与二进制同版本分发 |
| 协议与设计文档 | [`docs/`](docs/) | API 契约、hooks、项目管理、云电脑等 |

- API 文档：[docs/server-api.md](docs/server-api.md)
- 官方网站：[website/index.html](website/index.html)（原生 HTML/CSS/JS，拟物化 + 毛玻璃，可直接静态托管）
- 预编译包：[GitHub Releases](https://github.com/litai686/TigerAgent/releases)（Linux / macOS / Windows 服务端产物）

---

## 核心能力

- **自主回合循环**：观察 → 规划 → 执行 → 校验；输出退化 / 流中断自动重试（逐字 2048B 与归一化 80 字符两道复读门，判定写 `llm.output.degraded`）；会话级复读 / 空转闸门跨轮持久，暂停提示改用别的做法继续；正文停止即终稿，未完成 todo 不再自动续跑（`run_complete.incomplete_todos` 仍上报，用户可发送「继续」）。
- **内置工具集**：`bash`、`view` / `edit` / `multiedit` / `write`、`grep` / `glob` / `ls`、`todos`、`job_output` / `job_kill`、`fetch` / `web_fetch` / `web_search` / `agentic_fetch` / `download`、`sourcegraph`、`agent`（子代理）、`recall`、MCP 资源工具、`tigerAgent_info` / `tigerAgent_logs`；可选 `browser`（`browser.enabled=true` 开启，固定无头运行，需本机 Chrome/Chromium/Edge；空闲回收或服务重启后非 start 动作自动重开）；MCP 工具按配置动态追加。后台任务按工作区归属隔离，仅运行中任务占用全局并发配额，已完成任务保留 8 小时 / 128 条供 `job_output` 读取。
- **Skills 按需加载**：内置 skill（`git-commit`、`jq`、`tigerAgent-config`）嵌入二进制分发，仓库级 skill（含 hooks 编写指南 `tigerAgent-hooks`）放在 `.agents/skills/`；Web「技能」页支持技能商店安装与 zip 上传。
- **MCP 直连**：接入任意 MCP 服务器，工具 JSON Schema 原样透传（`$ref` 与组合关键字不丢），并可读取 MCP 资源。
- **长上下文不崩**：自动压缩（按上下文窗口取 62% / 70% 阈值）+ 压缩摘要固定六小节（目标 / 已确认 / 改动 / 检查 / 死路 / 下一步，篇幅按档位预算动态给出）+ 代码生成的 `[Session Facts]` 事实块 + 归档编号 `#N`，需要细节时用 `recall` 取回。
- **每轮可撤销**：git 工作树中每轮开始前保存快照；跨轮撤销保留最近 `undo_checkpoints`（默认 10）轮，撤销会删除该轮消息并把文件回退到本轮开始前。
- **多会话并行**：默认关闭；开启后同一工作目录最多 3 个会话并行，进程级文件写锁 + 读后写守卫。
- **模型自由**：单一 ActiveModel 驱动全部 Agent 工作，另有可选视觉模型为纯文本模型转述图片；支持推理强度与 thinking 开关；PDF 自动按页分批发送。
- **Hooks**：`PreToolUse` 钩子可拦截、改写工具输入、注入上下文或自动批准，与 Claude Code 兼容；编写指南为项目级 skill（`.agents/skills/`）。
- **统一设置与统计**：`/v1/settings` 统一读写桌面端配置（工作目录、启动参数、界面偏好、模型/代理/视觉模型等），提供工作目录管理、旧配置一次性导入与客户端租约（空闲退出开启时租约保持服务常驻）；`/v1/stats/overview` 按工作目录汇总轮次、用时、工具调用与 Token 构成，带近 30 天趋势与增量缓存。
- **边界与安全**：服务端固定 YOLO 自动放行全部工具调用（无权限弹窗与跳过开关）、bash 危险命令 deny-list、hooks 拦截、工作区包含性校验与符号链接防护。

---

## 架构

```
浏览器
  │  HTTP 同源请求 + HttpOnly cookie 会话 + CSRF 头
  ▼
tigerAgent 服务端（Go 单二进制）
  ├─ /app/     内嵌 Web UI（go:embed）
  ├─ /v1/*     REST + SSE 事件流
  └─ /web/api  登录 / 会话 / 登出
  ▼
模型（内置池、云端 API 或本机推理服务，OpenAI 兼容协议）
```

服务端只支持 **tcp** 监听（默认 `tcp://127.0.0.1:6464`，`--host` 可直接写 `host:port` 或 `tcp://host:port`），以纯 HTTP 提供 Web UI 与 API。浏览器用启动日志打印的 token 登录，登录后使用 `tiger_web` HttpOnly cookie（SameSite=Strict，有效期 1 年）鉴权；写请求还需带 `X-Requested-With: tigerAgent-web`。服务端不提供桌面安装包、Admin 页面、Bearer 或连接串模式。

远程访问建议只绑定可信内网，或在前置反向代理 / 隧道（WireGuard、Tailscale、Nginx 等）后面终止 TLS；服务端自身不管理证书。已登录的 Web 会话（`tiger_web` cookie + CSRF 头）可通过任意绑定地址执行设置、模型切换与统计查询；设置/配置写接口仍拒绝未认证的非回环请求。

---

## 快速开始

### 1. 启动服务端

```bash
# 默认只监听本机（127.0.0.1:6464）
tigerAgent

# 监听所有网卡（请配合防火墙 / VPN 使用；日志会打印首个非环回 IPv4）
tigerAgent --host :6464

# 指定数据目录与调试日志
tigerAgent --data-dir /path/to/data --debug
```

启动后终端会打印：

```
Web UI: http://127.0.0.1:6464/app/
Web token: <token>
WARNING: HTTP is unencrypted; bind loopback or use an external TLS tunnel.
```

### 2. 打开 Web UI

浏览器访问 `http://<服务端地址>:6464/app/`，输入启动日志中的 token 登录。token 只保存在 HttpOnly cookie 中，退出登录、会话过期或服务端重启后需要重新输入。

### 3. 配置模型

首次启动会在全局配置目录写入 `tigerAgent.json`，默认使用内置池模型 `tigerAgent/auto-model`：在远端后端池中粘性随机选一个后端，失败自动换下一个，图片请求会路由到支持图片的后端，无需本地推理服务。可在 Web「模型」页添加 / 修改 / 删除 provider、切换模型、设置视觉模型，也可直接编辑配置文件。

流式响应按「两次数据块之间的间隔」判定超时，默认 10 分钟：本地模型加载大上下文时可能数分钟不产出首个 token，不会被误判为断流。个别 provider 可在 `tigerAgent.json` 的 provider 对象里设 `idle_timeout_seconds`（秒）：正数覆盖默认值，`0` 用默认，`-1` 关闭空闲超时（适合极慢的本地推理）。修改后需重启服务生效。

### 4. 部署脚本

Linux 服务器无需克隆源码，一行命令即可完成部署：按系统架构下载 GitHub 最新 Release、校验 sha256、安装为 `tiger.service`（立即启动 + 开机自启 + 崩溃自动拉起），并打印访问地址与 token；重复执行会自动检测最新版本，有更新才下载并重启：

```bash
curl -fsSL https://raw.githubusercontent.com/litai686/TigerAgent/main/install.sh | sudo bash
```

也可以在仓库内本地执行（非 root 自动 sudo 提权）：

```bash
bash install.sh
sudo bash install.sh
```

| 变量 | 默认值 |
| --- | --- |
| `TIGER_VERSION` / `TIGER_FORCE` | `latest`（可指定版本）/ 强制重新下载 |
| `TIGER_HOST` | `tcp://:6464`（全部网卡，远程可访问） |
| `TIGER_INSTALL_DIR` / `TIGER_DATA_DIR` | `/usr/local/bin` / `/var/lib/tigerAgent` |
| `TIGER_SERVICE_NAME` / `TIGER_SERVICE_USER` | `tiger`（即 `tiger.service`）/ sudo 调用者 |

需要装到用户目录、不写系统级服务时用下面的脚本。

`scripts/install-server.sh` 会按当前系统的 OS / 架构挑选 GitHub Releases 中最新的 `*_server` 产物，校验 sha256 后安装到 `~/.local/bin`，用 nohup 后台启动，并回显 Web UI 地址与 token；重复执行即升级：

```bash
bash scripts/install-server.sh
# 指定版本 / 安装目录 / 监听地址
TIGER_VERSION=0.0.9 TIGER_INSTALL_DIR=/opt/tiger TIGER_HOST=tcp://:6464 bash scripts/install-server.sh
```

| 变量 | 默认值 |
| --- | --- |
| `TIGER_REPO` | `litai686/TigerAgent` |
| `TIGER_VERSION` | `latest`（可指定版本 / 标签） |
| `TIGER_HOST` | `tcp://:6464` |
| `TIGER_INSTALL_DIR` | `$HOME/.local/bin` |
| `TIGER_DATA_DIR` | `${XDG_DATA_HOME:-$HOME/.local/share}/tigerAgent/data` |
| `TIGER_NO_START` / `TIGER_DEBUG` / `TIGER_FORCE` | 只安装不启动 / `--debug` 启动 / 强制重装 |

需要用户级 systemd 单元（不写 `/etc`、不需要 root）时用：

```bash
bash scripts/install-server-systemd.sh          # 用户级单元
sudo bash scripts/install-server-systemd.sh     # 系统级单元
```

---

## 认证与安全

- 登录端点：`POST /web/api/login`，请求体 `{"token":"<token>"}`；成功后返回 `tiger_web` HttpOnly cookie（SameSite=Strict，1 年有效，服务端重启后内存会话失效）。
- 会话端点：`GET /web/api/session` 查询当前会话，`POST /web/api/logout` 退出登录。
- 除 `GET /v1/health`、`GET /v1/version` 与登录端点外，其余 `/v1/*` 与 `/web/api/session` 均要求有效 cookie。
- 写请求需携带 `X-Requested-With: tigerAgent-web`；带 `Origin` 时必须同源，否则 403。
- 登录失败按 IP 限流（每分钟最多 8 次）。
- token 保存在全局数据目录的 `web/tokens.json`（0600），支持多个；`--rotate-token` 作废旧 token、生成新的 default token 并打印后退出（运行中的服务端 1 秒内生效）。
- **HTTP 是明文传输**：请只监听环回或可信内网；跨机访问请使用 VPN、SSH 隧道或前置 TLS 反向代理。

> token 就是全部凭据，服务端没有多用户账号体系；任何持有 token 的人登录后都是完整权限。

---

## 启动参数

服务端只有一个入口：直接启动即运行 Web 服务，不再提供 `dirs` / `models` / `projects` / `session` / `logs` / `stats` / `schema` / `eval` 等本地子命令。`completion` 与 `man` 由 fang 提供，发布包内附带补全脚本与 manpage。

| 参数 | 说明 |
| --- | --- |
| `--host host:port`（`-H`） | 监听地址，`host:port` 或 `tcp://host:port` 均可（默认 `tcp://127.0.0.1:6464`） |
| `--data-dir <path>`（`-D`） | 覆盖运行时数据目录（会话 / SQLite 等），默认基于工作目录的 `.tigerAgent` |
| `--debug`（`-d`） | 调试日志（同时提高日志级别） |
| `--rotate-token` | 作废旧 Web 登录 token、生成新 token 并打印后退出 |
| `--auto-exit` | 移除最后一个工作区后退出（默认常驻，适合 nohup / systemd） |
| `--version` | 打印版本 |
| `--help`（`-h`） | 打印帮助 |

---

## 配置与运行时数据

| 内容 | 位置 |
| --- | --- |
| 全局配置 | `~/.config/tigerAgent/tigerAgent.json`（`XDG_CONFIG_HOME` / `TIGERAGENT_GLOBAL_CONFIG` 可覆盖） |
| Web 登录 token | 全局数据目录下 `web/tokens.json`（0600）：Windows `%LOCALAPPDATA%\tigerAgent\web\tokens.json`，Linux / macOS `~/.local/share/tigerAgent/web/tokens.json`（`TIGERAGENT_GLOBAL_DATA` 可覆盖） |
| 日志 | 缓存目录下 `tigerAgent.jsonl`：Windows `%LOCALAPPDATA%\tigerAgent\cache\tigerAgent.jsonl`，Linux / macOS `~/.cache/tigerAgent/tigerAgent.jsonl`（`TIGERAGENT_CACHE_DIR` / `XDG_CACHE_HOME` 可覆盖）；Web「设置 → 服务端日志」可查看与清空 |
| 项目状态 | 默认 `<workingDir>/.tigerAgent`（`--data-dir` 可覆盖），含会话数据库 `tigerAgent.db` 等 |

其他环境变量：`TIGERAGENT_PROFILE=1` 会在 `localhost:6060` 额外启动 pprof；`TIGERAGENT_DISABLE_DEFAULT_PROVIDERS=1` 只使用配置文件里显式声明的 provider。

---

## 从源码构建

### 服务端（Go 1.26.4+，见 `go.mod`）

```bash
# 快速编译（本地调试）
go build -o dist/tigerAgent .        # Linux / macOS
go build -o dist\tigerAgent.exe .    # Windows
```

带版本信息编译（与发布包一致；构建脚本同时设置 `CGO_ENABLED=0` 与 `GOEXPERIMENT=greenteagc`）：

```bash
# Windows (PowerShell)
$VERSION = (Select-String -Path internal/version/version.go -Pattern 'Version = "([^"]*)"').Matches.Groups[1].Value
$COMMIT = git rev-parse --short=6 HEAD
go build -trimpath -ldflags "-s -w -X github.com/tigerAgent/tigerAgent/internal/version.Version=$VERSION -X github.com/tigerAgent/tigerAgent/internal/version.Commit=$COMMIT -X github.com/tigerAgent/tigerAgent/internal/version.BuildID=$COMMIT" -o dist\tigerAgent.exe .
```

```bash
# Linux / macOS
VERSION="$(sed -n 's/.*Version = "\([^"]*\)".*/\1/p' internal/version/version.go)"
COMMIT="$(git rev-parse --short=6 HEAD 2>/dev/null || echo unknown)"
CGO_ENABLED=0 GOEXPERIMENT=greenteagc go build -trimpath \
  -ldflags "-s -w -X github.com/tigerAgent/tigerAgent/internal/version.Version=${VERSION} -X github.com/tigerAgent/tigerAgent/internal/version.Commit=${COMMIT} -X github.com/tigerAgent/tigerAgent/internal/version.BuildID=${COMMIT}" \
  -o dist/tigerAgent .
```

一键打包：

```bash
.\build.ps1     # Windows：dist\tigerAgent.exe + dist\tigerAgent_<version>_Windows_x86_64_server.zip
./build.sh      # Linux / macOS：只编译本机二进制 dist/tigerAgent（发布包由 CI 生成）
```

### 测试 / 检查

```bash
go build ./...
go test ./internal/... -count=1
go test ./internal/server -run 'TestWeb' -count=1      # CI 中的 Web UI 测试
node --check internal/server/webui/views/<改动的>.js    # 改前端后至少跑一次
```

行为 eval 的任务与评分器保留在 [`internal/eval/`](internal/eval/)（任务 JSON、fixtures、基线），当前没有独立运行命令，随 `go test ./internal/eval/ -count=1` 做自检；完整跑分需要配置云端模型。

---

## CI 与发布

[`.github/workflows/build.yml`](.github/workflows/build.yml) 只构建服务端：推送 `v*` 标签后 3 个矩阵任务并行编译，每个任务先跑 `go test ./internal/server -run 'TestWeb'`；全部成功后由 `publish` 任务汇总产物、生成 `checksums.txt` 并发布 GitHub Release。手动触发（`workflow_dispatch`）只编译并上传 workflow artifact。

| 任务 | 运行环境 | 产物 |
| --- | --- | --- |
| `server-windows` | `windows-latest` | `tigerAgent_<版本>_Windows_x86_64_server.zip` |
| `server-darwin` | `macos-latest` | `tigerAgent_<版本>_Darwin_x86_64_server.tar.gz`、`tigerAgent_<版本>_Darwin_arm64_server.tar.gz` |
| `server-linux` | `ubuntu-latest` | `tigerAgent_<版本>_Linux_x86_64_server.tar.gz` |

压缩包内包一层同名目录，含二进制、`LICENSE.md`、`README.md`、`completions/`、`manpages/`。

---

## 仓库结构

| 路径 | 内容 |
| --- | --- |
| `main.go`、`internal/` | Go 服务端 + CLI + 内嵌 Web UI（cobra 入口 `internal/cmd`，API 实现 `internal/server`，Agent 与工具 `internal/agent`） |
| `internal/server/webui/` | Web UI 源码与静态资源（`go:embed`） |
| `website/` | 官方网站静态页（`index.html` / `styles.css` / `app.js` / `favicon.svg`），无构建步骤 |
| `internal/skills/builtin/` | 嵌入二进制的内置 skill |
| `docs/` | 服务端 API、hooks、项目管理、云电脑等协议 / 设计文档 |
| `.agents/skills/` | 仓库级 skill（`builtin-skills`、`shell-builtins`、`upstream-sync`） |
| `scripts/`、`install.sh` | 部署脚本：根目录 `install.sh`（一键 systemd）、`scripts/install-server.sh`（nohup）、`scripts/install-server-systemd.sh`（用户级 / 系统级 systemd），以及发布与辅助脚本 |
| `.github/workflows/` | CI：多平台编译、测试与 Release 发布 |

## 文档导航

| 文档 | 内容 |
| --- | --- |
| [`docs/server-api.md`](docs/server-api.md) | 服务端 HTTP API 权威文档（端点、SSE 事件、认证） |
| [`docs/project-management-plan.md`](docs/project-management-plan.md) | 项目管理视图与服务端文件、Git 接口 |
| [`docs/hooks/README.md`](docs/hooks/README.md) | hooks 机制与示例；扩展规划见 [`docs/hooks/FUTURE.md`](docs/hooks/FUTURE.md) |
| [`docs/cloud-integration-plan.md`](docs/cloud-integration-plan.md) | 云电脑集成设计稿（待审核） |
| [`docs/web-mode-refactor-plan.md`](docs/web-mode-refactor-plan.md) | Web 模式重构方案与实施记录 |
| [`docs/web-only-refactor-plan.md`](docs/web-only-refactor-plan.md) | 纯 Web 化（移除桌面端）重构方案 |
| [`AGENTS.md`](AGENTS.md) | 仓库总入口：范围、硬规则、命令速查 |

## 许可证

[FSL-1.1-MIT](LICENSE.md)（Functional Source License 1.1，每个版本在发布两年后自动转为 MIT）。
