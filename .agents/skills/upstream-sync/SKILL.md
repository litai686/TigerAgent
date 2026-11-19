---
name: upstream-sync
description: Use when syncing upstream admAgent (Go server) commits into tigerAgent — 同步上游 admAgent 更新到 tigerAgent、移植上游提交、更新同步基线、同步 ADM 文档提交。Covers patch export, module-path rewrite, 3-way apply, fork divergence merging, docs/schema/baseline updates and cleanup.
---

# admAgent → tigerAgent 上游同步

根目录 `main.go` + `internal/` 由 admAgent（Go 服务端）移植而来，上游持续演进，需按本
流程按批同步。**只同步上游 Go 服务端改动；上游 `src/`、`src-tauri/` 桌面端不搬**（本仓库
桌面端 `desktop/` 独立实现）。上游仓库定义、已同步基线、分叉清单以 `AGENTS.md` 的
「上游同步」一节为准，动手前先读那一节。

## 输入

| 项 | 来源 |
| --- | --- |
| 上游仓库 | `F:/trae/adm/admAgent`（或 `https://github.com/autoDeploymentModel/admAgent`） |
| 同步基线 | `AGENTS.md`「已同步基线：`<sha>`（日期）」 |
| 文档基线 | `AGENTS.md`「文档已同步到 ADM `<sha>`」（ADM 桌面仓库 = `F:/trae/adm`） |
| 本仓库 | 根目录（Go 服务端），`desktop/` 是独立 git 仓库 |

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

`git apply -3` 需要 pre-image blob。把上游对象取进本仓库（顺便带进 tags）：

```bash
git fetch F:/trae/adm/admAgent HEAD:refs/adm-upstream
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
| `internal/lsp/manager.go` | 本地 `StartNamed`（强制启动）vs 上游 `StartByName`/`RestartByName` | 以上游结构为准（带 `lockStart` 启动锁），调用方 `internal/backend/events.go` 同步改名；本地"清除冷却"逻辑并入 `startByNameLocked` |
| `internal/server/*.go` | 本地新增辅助函数（如 `decodeOptionalJSON` 已在 `terminal.go`） | 上游新文件重复声明时删新文件里的那份，保留已有的 |
| `internal/config/config.go` | `example=tigerAgent-config` 等本地文案 | 保留本地文案，只并入新字段 |

合并后全仓库搜一遍残留：`grep -rn "admAgent" internal/ --include="*.go" | grep -v "^Binary"`，
只允许出现配置示例/builtin skill 名（`admAgent-config`、`admAgent-hooks`）等既有例外。

### 6. 格式化、编译、测试

```bash
# 只 gofmt 改动文件；gofmt -l 会把全仓库 CRLF 文件都列出来（core.autocrlf=true，属伪报）
gofmt -w <每个改动的 .go 文件或新目录/>
go build ./...
go test ./internal/agent/... ./internal/config/... ./internal/llm/agent/... \
  ./internal/lsp/... ./internal/proto/... ./internal/app/... ./internal/backend/... -count=1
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
（LSP 托管接口在 §6.7 的写法可直接复用：目录/体检/install-fix-uninstall/jobs/按名启动，
以及 `lsp_event` 的 `install_progress`/`job_finished`）。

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

### 8. 更新基线

`AGENTS.md`「上游同步」两条都要改：

- `已同步基线：<新HEAD>（<日期>）`，逐提交列出本次内容与分叉处理；
- `文档已同步到 ADM <最新docs提交>`，括号里列本次补齐的段落。

### 9. 清理

```bash
git tag -d <fetch 带进来的新 tag>        # fetch 上游会顺带拉 tags
git update-ref -d refs/adm-upstream
rm -rf .adm-sync
git reset -q                             # 取消 -3 留下的暂存状态
git status --short                       # 确认只剩本次改动
```

### 10. 收尾检查与提交

- `git diff --stat` 过一遍改动面；`go build ./...` + 第 6 步测试再跑一次。
- **用户未明确要求提交时不要 commit/push**。要提交时遵守仓库约定：根仓库
  （Go 服务端 / `docs/` / `AGENTS.md` / `schema.json`）一笔；若同时改了
  `desktop/`（如 `desktop/doc/agent-server.md`）必须在 `desktop/` 内单独提交一笔，
  根仓库再镜像提交同一批文件；两笔提交互相点出对方对应文件。
- 提交说明注明对应的上游 commit sha 与分叉处理；提交流程本身走 `git-commit` skill。

## 常见坑

- 上游大 feature 补丁（如托管 LSP，20+ 文件）通常整单 3-way 失败：拆 `--include`
  先落干净文件，再手合并 3–5 个冲突文件是最快路径。
- `git apply` 在 Windows 上把新文件写成 CRLF，`gofmt -l` 会整文件报；`gofmt -w` 后
  git 按 `* text=auto` 正常只显示内容差异。
- 上游补丁里的 `doc/`、`docs/` 引用路径与本地文档命名不同，移植文档时逐句适配，
  不要机械替换（`admAgent-config` 这类 builtin 名在本地仍是旧名）。
- 上游 `vX.Y.Z` 提交只 synced 代码不 synced 版本号；`AGENTS.md` 基线里写明未采纳。
- 桌面端消费方（如 LSP 面板调用托管接口）属独立功能改造，默认不在同步范围内，
  在最终报告里列为后续项。
