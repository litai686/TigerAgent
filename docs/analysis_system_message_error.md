# 错误分析：Provider Error 400 — "System message must be at the beginning"

## 结论速览

报错不是 admAgent 的逻辑错误，而是**本地模型服务端（llama.cpp / CoPaw-Flash-9B）的 chat template 限制**与 admAgent 发请求的方式不兼容导致的：

> llama.cpp 的 Jinja chat template 只允许**一个** `system` 消息，且必须在开头。
> admAgent 在“首次 summarize 之后的恢复轮”会额外注入一段 `recalled` 上下文作为**第二个 `system` 消息**，于是被服务端拒绝。

首轮正常、恢复轮才报错，原因正在于此（见下）。

---

## 证据链

1. **日志定位**
   - `ui.go:1069` 上报 `Error reported`，内容是 400 响应：`Unable to generate parser for this template ... raise_exception('System message must be at the beginning.')`。
   - 该错误出现在 `layered summarize complete`（18:16:12）之后新起的一轮 `Loop step start step:1`（18:16:16，messages:13），紧接着立即 400。
   - 同会话前 3 步（steps 1-3）都成功返回 `tool_calls`，说明首轮请求是被服务端接受的。

2. **服务端身份**
   - `admAgent.json`：`providers.local.base_url = http://127.0.0.1:1010/v1`。
   - `GET /v1/models` 返回 `llamacpp` 类型模型 `CoPaw-Flash-9B-Q4_K_M-imat.gguf`。
   - 该端点用 llama.cpp 的 Jinja 模板渲染消息，模板内含 `raise_exception('System message must be at the beginning.')`。

3. **对 127.0.0.1:1010 实测复现（关键）**
   | 请求 messages 结构 | 结果 |
   |---|---|
   | `[user]`（无 system） | ✅ OK |
   | `[system(""), user]`（空 system） | ✅ OK |
   | `[system("real"), user]`（单个 system） | ✅ OK |
   | `[user, system, user]`（system 不在开头） | ❌ 触发该错误 |
   | `[system, system, user]`（**两个 system 在开头**） | ❌ 触发该错误 |
   | `[system, user, system]` | ❌ 触发该错误 |

   → 服务端**只接受至多一个 system 消息，且必须在开头**。

4. **代码定位**
   - `internal/agent/agent_loop_llm.go` `runMainLoopWithLLM` 组装请求时，把以下内容作为**独立的 `system` 消息**依次追加：
     - `promptPrefix`（`SystemPromptPrefix`，本地 provider 未配置 → 空）
     - `systemPrompt`（主系统提示）
     - `recalled`（`recallContextForStep` 的 Rail 3 归档召回，line ~157-159，作为 wire-only system 消息注入）
   - 短会话时 `recalled == ""` → 只有 1 个 system 消息 → 首轮通过。
   - **summarize 之后**，`recallContextForStep` 返回被压缩掉的归档历史 → 产生**第 2 个 system 消息** → llama.cpp 模板拒绝。这正是“首次 summarize 后的恢复轮才报错”的原因。

---

## 修复

把多个 system 前缀**折叠成单个 system 消息**（用 `\n\n` 拼接），对所有 provider 都安全（支持多 system 的 provider 本就会合并）。

- `internal/agent/agent_loop_llm.go`：用 `sysBuilder` 累加 `promptPrefix` + `systemPrompt` + `recalled`，最后一次性 `append` 一个 `RoleSystem`。
- `internal/agent/agent.go` `summarizeInto`：原本 `systemPromptPrefix` 与 `summaryPrompt` 也是两个独立 system，同样折叠为单个（防御本地 provider 配置了 prefix 时触发同一错误）。
- 其余站点（`compressToolResult`、`GenerateTitle`）本就只有 1 个 system（prefix 已内联），无需改动。

验证：`CGO_ENABLED=0 GOEXPERIMENT=greenteagc go build ./internal/agent/` 通过。

---

## 复现 / 验证建议

- 不修代码时：长会话跑到底触发 summarize，恢复轮必然 400。
- 修复后：用同一本地模型跑一个足够长、会触发 summarize 的会话，确认恢复轮不再报 "System message must be at the beginning"，且 Rail 3 召回内容仍出现在模型可见的单个 system 消息里。
