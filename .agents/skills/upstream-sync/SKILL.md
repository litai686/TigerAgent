---
name: upstream-sync
description: Use when syncing upstream admAgent (Go server) commits into tigerAgent — 同步上游 admAgent 更新到 tigerAgent、移植上游提交、更新同步基线、同步 ADM 文档提交。Covers patch export, module-path rewrite, 3-way apply, fork divergence merging, docs/schema/baseline updates and cleanup.
---

# admAgent → tigerAgent 上游同步

根目录 `main.go` + `internal/` 由 admAgent（Go 服务端）移植而来，上游持续演进，需按本
流程按批同步。**只同步上游 Go 服务端改动；上游 `src/`、`src-tauri/` 桌面端不搬**（本仓库
桌面端 `desktop/` 独立实现）。上游仓库定义、已同步基线、分叉清单以 `AGENTS.md` 的
「上游同步」一节为准，动手前先读那一节。

> **LSP 已从本仓库整体移除**：`internal/lsp/`（含 `managed/`）、LSP 工具（`lsp_*` /
> `diagnostics` / `references`）、`/v1/lsp/*` 与 `/lsps*` 接口、`lsp` 子命令、配置键和
> 桌面端 LSP 面板都不存在。上游涉及 LSP 的提交（`internal/lsp/**`、LSP 工具/接口/文档）
> **一律跳过**，不要把 LSP 代码重新引回来；混在其它功能里的 LSP 片段按同样原则剔除。

## 输入

| 项 | 来源 |
| --- | --- |
| 上游仓库 | `F:/trae/adm/admAgent`（或 `https://github.com/autoDeploymentModel/admAgent`） |
| 同步基线 | `AGENTS.md`「已同步基线：`<sha>`（日期）」 |
| 文档基线 | `AGENTS.md`「文档已同步到 ADM `<sha>`」（ADM 桌面仓库 = `F:/trae/adm`） |
| 本仓库 | 根目录（Go 服务端），`desktop/` 是独立 git 仓库 |
| 上游桌面端（参考） | `F:/trae/adm` 的 `src/`、`src-tauri/`：**只取 API 消费方改动**，纯 UI 特性不搬（见第 8 步） |

## 步骤

### 1. 列出新提交

```bash
git -C F:/trae/adm/admAgent log --oneline <基线>..HEAD
git -C F:/trae/adm/admAgent show --stat <sha> ...   # 看每个提交动了哪些文件
```

版本号提交（如 `v0.4.6` 只改 `internal/version/version.go`）**不采纳**——tigerAgent 维护
自有版本线（`0.0.2`），合并时保留本地值。

### 2. 导出补丁并替换模块路径

```bash
mkdir -p .adm-sync
cd F:/trae/adm/admAgent && for sha in <sha1> <sha2> ...; do git diff ${sha}^ ${sha} > F:/trae/tigerAgent/.adm-sync/${sha}.patch; done
cd F:/trae/tigerAgent/.adm-sync && for f in *.patch; do python -c "
import sys
p=sys.argv[1]
s=open(p,encoding='utf-8').read().replace('github.com/admAgent/admAgent','github.com/tigerAgent/tigerAgent')
open(p,'w',encoding='utf-8',newline='').write(s)
" \"\$f\"; done
```

注意：该 shell 是 mvdan/sh，**没有 `sed`/`awk`**，文本替换一律用 python（或 perl）。

### 3. 逐个 `git apply --check`，先应用干净补丁

```bash
for sha in ...; do echo "=== $sha ==="; git apply --check .adm-sync/$sha.patch && echo OK; done
git apply .adm-sync/<clean>.patch
```

### 4. 冲突补丁：3-way 应用

`git apply -3` 需要 pre-image blob。把上游对象取进本仓库（**不带 tags**，见 `AGENTS.md`「不同步上游 tag」）：

```bash
git fetch --no-tags F:/trae/adm/admAgent HEAD:refs/adm-upstream
git apply -3 .adm-sync/<sha>.patch
```

要点：

- **`-3` 是整单原子的**：任何一个文件失败，整个补丁全部回滚（输出里大量
  `Falling back to direct application...` 后跟一个 `error:` 即全失败）。
- 大补丁先用 `--include=` 逐文件应用干净部分，再手工合并失败文件：
  ```bash
  for f in <clean files>; do git apply --include="$f" .adm-sync/<sha>.patch || echo "FAIL: $f"; done
  ```
- 冲突文件用 `view` 对照上游 `git show <sha> -- <file>` 的 diff 手工 `multiedit`，
  **不要整文件覆盖**（见下方分叉表）。
- `-3` 成功应用的文件会被 stage，留下 `MM`/`AM`/`UU` 混合状态；解决后
  `git add` 冲突文件，收尾统一 `git reset -q` 取消暂存。

### 5. 分叉点核对清单（每次必查）

| 位置 | 分叉 | 处理 |
| --- | --- | --- |
| `internal/version/version.go` | 版本行 | 保留本地 `0.0.2`，丢弃上游 bump |
| `internal/agent/agent_loop_llm.go` | `parallelSafeTools` 等引用 `AdmAgentInfoToolName/AdmAgentLogsToolName` | 改为 `TigerAgentInfoToolName/TigerAgentLogsToolName` |
| `internal/agent/coordinator.go` | `TigerAgentInfoTool` 命名、ProjectMemory、桌面端字段 | 手工合并，不覆盖 |
| `internal/agent/tools/bash.go` | shell denylist、`BashAllowAll` | 手工合并 |
| `internal/server/*.go` | 本地新增辅助函数 | 上游新文件重复声明时删新文件里的那份，保留已有的 |
| `internal/config/config.go` | `example=tigerAgent-config` 等本地文案 | 保留本地文案，只并入新字段 |

合并后全仓库搜一遍残留：`grep -rn "admAgent" internal/ --include="*.go" | grep -v "^Binary"`，
只允许出现配置示例/builtin skill 名（`admAgent-config`、`admAgent-hooks`）等既有例外。

### 6. 格式化、编译、测试

```bash
# 只 gofmt 改动文件；gofmt -l 会把全仓库 CRLF 文件都列出来（core.autocrlf=true，属伪报）
gofmt -w <每个改动的 .go 文件或新目录/>
go build ./...
go test ./internal/agent/... ./internal/config/... ./internal/llm/agent/... \
  ./internal/proto/... ./internal/app/... ./internal/backend/... -count=1
```

已知环境抖动（可在未改动的 HEAD 上复现，不算回归）：Windows 上 `internal/shell` 的
shebang 测试缺 `/bin/bash`；`internal/server` / `internal/backend` / `internal/workspace`
偶发 TempDir 句柄、`rail3.db` 文件锁失败。失败信息是 `TempDir RemoveAll cleanup ...
rail3.db ... used by another process` 即可忽略。

### 7. 文档同步（三层，缺一视为改动未完成）

**a. 服务端行为文档**：ADM 桌面仓库（`F:/trae/adm`）里的 `docs(agent)`/`docs(server)`
提交要逐条移植到 `desktop/doc/agent-server.md`：

```bash
cd F:/trae/adm && git log --oneline <文档基线>..HEAD -- doc/
git show <docs-sha> -- doc/admAgent-server.md
```

移植时按本仓库命名适配（这是既有文档的约定，别直接照抄）：

| 上游写法 | 本仓库写法 |
| --- | --- |
| `admAgent/internal/...`（作为路径前缀） | `Agent/internal/...` |
| `admAgent_info` / `admAgent_logs` | `tigerAgent_info` / `tigerAgent_logs` |
| `admAgent-panic.log` | `Agent-panic.log` |
| `example=admAgent-config` | 保留（builtin skill 名未改） |

**b. HTTP 契约文档**：新增/变更端点、事件类型、结构体字段 → 更新 `docs/server-api.md`
（本仓库已无 LSP 接口/事件；上游 LSP 相关文档段落不同步，其余按实际新增端点补写）。

**c. JSON Schema**：`internal/config/config.go` 新增字段后重新生成根目录 `schema.json`：

```bash
go run . schema > /tmp/schema-new.json   # 用仓库内 .adm-sync/ 等临时目录亦可
python -c "
import json,copy
a=json.load(open('schema.json',encoding='utf-8'))
b=json.load(open('.adm-sync/schema-new.json',encoding='utf-8'))
print('identical' if json.dumps(a,sort_keys=True)==json.dumps(b,sort_keys=True) else 'differs')
"
```

differs 时确认差异只包含本次新增字段（顺带修补旧遗漏也可接受），再覆盖写回
`schema.json`（保持 2 空格缩进、末尾换行）。

### 8. 桌面端消费方对齐（服务端 API 变化时必做）

服务端契约（端点、响应体语义、字段、SSE 事件）变化时，`desktop/` 的消费方必须在**同一次
同步**里改完，不能只写进最终报告当后续项。只搬 API 消费方；上游纯 UI 特性（新视图、交互改版）
仍不搬。

1. **找上游消费方提交**（桌面端改动在 ADM 仓库 `src/`、`src-tauri/`）：
   ```bash
   cd F:/trae/adm && git log --oneline <桌面端基线>..HEAD -- src/views/agent/ src-tauri/src/
   git show <sha> -- src/views/agent/tools.js src-tauri/src/pages/agent.rs   # 看具体 diff（LSP 相关文件已删除，跳过）
   ```
2. **逐段移植，禁止整文件复制**：本地 `desktop/` 是独立实现（命名/i18n/模块拆分不同，还有
   `desktop/doc/` 自有文档），以上游 diff 为参考手工 `multiedit`。常改落点：
   - `desktop/src-tauri/src/pages/*.rs`：传输层语义（如 `agent_http_request` 的 2xx/202 响应体解析）；
   - `desktop/src/views/agent/*.js`：`api`/`tools`/`sse`/`template`/`i18n` 等消费方（LSP 相关消费方已删除，跳过）；
   - `desktop/doc/`：见第 3 条。
3. **契约必须端到端验证**：新接口在 Rust 传输层透传 body（如 202 + job JSON）、SSE 新字段透传
   （如 `state_changed` 的 `reason`/`fix`/`guide`）、面板 gating 按新字段更新（如 `state=1/2`
   不展示安装）。`desktop/doc/server-api.md` 与根 `docs/server-api.md` 同一契约两边都改；行为类
   同步 `desktop/doc/agent-server.md`、`frontend-agent-conventions.md`、`rust-backend.md`
   （映射见 `desktop/doc/conventions.md`）。
4. **验证**：`cd desktop && pnpm typecheck`；改了 Rust 跑 `cd desktop/src-tauri && cargo check`。
   前端无测试框架，不要新增。
5. **LSP 例外**：本仓库已删除全部 LSP 消费方（`lsp_fix.js`、LSP 工具面板、`lsp_event`），上游 LSP 相关
   的桌面端改动一律跳过，不再移植（包括 `/v1/lsp/*` 的 202 job 轮询、`state` 面板逻辑等）。

### 9. 更新基线

`AGENTS.md`「上游同步」两条都要改：

- `已同步基线：<新HEAD>（<日期>）`，逐提交列出本次内容与分叉处理；
- `文档已同步到 ADM <最新docs提交>`，括号里列本次补齐的段落。

### 10. 清理

```bash
git tag -d <误带入的本地上游 tag>        # 只为清理，正常不应有（fetch 用 --no-tags，不同步上游 tag）
git update-ref -d refs/adm-upstream
rm -rf .adm-sync
git reset -q                             # 取消 -3 留下的暂存状态
git status --short                       # 确认只剩本次改动
```

### 11. 收尾检查与提交

- `git diff --stat` 过一遍改动面；`go build ./...` + 第 6 步测试再跑一次。
- **用户未明确要求提交时不要 commit/push**。要提交时遵守仓库约定：根仓库
  （Go 服务端 / `docs/` / `AGENTS.md` / `schema.json`）一笔；若同时改了
  `desktop/`（如 `desktop/doc/agent-server.md`）必须在 `desktop/` 内单独提交一笔，
  根仓库再镜像提交同一批文件；两笔提交互相点出对方对应文件。
- 提交说明注明对应的上游 commit sha 与分叉处理；提交流程本身走 `git-commit` skill。

## 常见坑

- 上游大 feature 补丁（20+ 文件）通常整单 3-way 失败：拆 `--include`
  先落干净文件，再手合并 3–5 个冲突文件是最快路径。
- 上游 LSP 提交（即使是大 feature）整单跳过：本仓库无 `internal/lsp`、无 LSP 工具/接口/事件，
  不要为了“补齐上游”把 LSP 引回来。
- `git apply` 在 Windows 上把新文件写成 CRLF，`gofmt -l` 会整文件报；`gofmt -w` 后
  git 按 `* text=auto` 正常只显示内容差异。
- 上游补丁里的 `doc/`、`docs/` 引用路径与本地文档命名不同，移植文档时逐句适配，
  不要机械替换（`admAgent-config` 这类 builtin 名在本地仍是旧名）。
- 上游 `vX.Y.Z` 提交只 synced 代码不 synced 版本号；`AGENTS.md` 基线里写明未采纳。
- 桌面端消费方**不是可选项**：服务端 API/契约变了就必须按第 8 步同步 `desktop/`（否则会出现
  `202 + job JSON` 被丢成 `{}`、面板还按旧端点轮询之类的错位）；没有 API 变化的纯 UI 提交仍不搬。
