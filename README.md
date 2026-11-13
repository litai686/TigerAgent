# tigerAgent

基于 [crush](https://github.com/charmbracelet/crush) 二次开发的 AI 编码助手。

当前版本**只提供 server 模式**：二进制启动即运行 HTTP API 服务（交互式 TUI 已移除），GUI / 其它客户端统一通过 API 驱动。

- API 文档：[docs/server-api.md](docs/server-api.md)
- 配置文件：`tigerAgent.json`（`tigerAgent dirs` 可查看实际路径）

---

## 环境要求

- Go **1.26.4+**（见 `go.mod`）

## 编译方式

### 1. 快速编译（本地调试）

```bash
# Windows
go build -o dist\tigerAgent.exe .

# Linux / macOS
go build -o dist/tigerAgent .
```

### 2. 带版本信息的编译（与发布包一致）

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

### 3. 一键打包（生成 dist/ 发布包）

```bash
# Windows：生成 dist\tigerAgent.exe 和 dist\tigerAgent_<version>_Windows_x86_64.zip
.\build.ps1

# Linux / macOS：生成本机包 + 交叉编译 Windows exe/zip
./build.sh
```

产物中包含 `completions/`（bash/zsh/fish 补全脚本）与 `manpages/`。

---

## CI 与发布

`.github/workflows/build.yml` 是服务端与桌面客户端统一的 CI：推送 `v*` 标签后 **6 个任务并行编译**（服务端 Windows / macOS / Linux + 客户端 Windows / macOS / Linux），全部成功后再由 `publish` 任务汇总产物、生成 `checksums.txt` 并发布 GitHub Release。

| 任务 | 运行环境 | 产物 |
| --- | --- | --- |
| `server-windows` | `windows-latest` | `tigerAgent_<版本>_Windows_x86_64.zip` |
| `server-darwin` | `macos-latest` | `tigerAgent_<版本>_Darwin_x86_64.tar.gz`、`tigerAgent_<版本>_Darwin_arm64.tar.gz` |
| `server-linux` | `ubuntu-latest` | `tigerAgent_<版本>_Linux_x86_64.tar.gz` |
| `desktop-windows` | `windows-latest` | `Tiger_<版本>_x64-setup.exe`（NSIS，自签名） |
| `desktop-macos` | `macos-latest` | `Tiger_<版本>_aarch64.dmg`（自签名） |
| `desktop-linux` | `ubuntu-22.04` | `.deb`、`.AppImage` |

服务端压缩包统一包一层同名目录，内含二进制、`LICENSE.md`、`README.md`、`completions/`、`manpages/`。手动触发（`workflow_dispatch`）只编译并上传 workflow artifact，不发布 Release。

---

## 启动方式

```bash
# 使用默认 host 启动 API 服务
tigerAgent

# 指定监听地址
tigerAgent --host tcp://127.0.0.1:18471

# 指定数据目录与调试日志
tigerAgent --data-dir /path/to/data --debug
```

### 支持的 `--host` 协议

| 协议 | 写法示例 | 说明 |
|------|----------|------|
| `unix` | `unix:///tmp/tigerAgent.sock` | Linux / macOS 默认；启动时自动清理残留的失效 socket 文件 |
| `npipe` | `npipe:////./pipe/tigerAgent.sock` | Windows 专用（go-winio），Windows 默认值 |
| `tcp` | `tcp://127.0.0.1:18471` | 全平台，便于外部客户端访问（服务本身无鉴权，请勿直接暴露到公网） |

默认 host 取值：

- Windows：`npipe:////./pipe/tigerAgent-<SID>.sock`
- Linux / macOS：`unix://<runtime-dir>/tigerAgent-<uid>.sock`（路径过长时回退到 `/tmp/tigerAgent-<uid>.sock`）

启动后可访问的健康检查与接口示例：

```bash
GET /v1/health
GET /v1/version
GET /v1/docs/     # Swagger UI
```

### 常用 CLI 命令

| 命令 | 说明 |
|------|------|
| `tigerAgent` | 启动 API 服务（默认行为） |
| `tigerAgent dirs` | 显示配置 / 数据目录 |
| `tigerAgent models` | 列出已配置 provider 的可用模型 |
| `tigerAgent projects` | 列出项目目录 |
| `tigerAgent session list\|show\|last\|delete\|rename` | 管理会话（支持 `--json`） |
| `tigerAgent logs [-f] [-t N]` | 查看日志 |
| `tigerAgent stats` | 生成使用统计报告 |
| `tigerAgent eval` | 运行 agent 行为评测（开发用） |
| `tigerAgent completion <shell>` | 输出 shell 补全脚本 |
