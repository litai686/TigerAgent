# 日志分析：为什么会重复调用工具

分析对象：`F:/tmp/football/.admAgent/logs/admAgent.log`（2026-07-15 23:04–23:23，5 个 session，model=`localModel`，context_window 由 `max_output_tokens≈19660` 反推为 ≈65536）。

## 一、结论速览

日志里出现 **两类截然不同的"重复调用"**，根因不同：

| 模式 | 触发工具 | 现象 | 根因 |
|------|---------|------|------|
| **A. 失败重试用尽** | `web_search` | 每次都 `error:true`，且固定耗时 ≈21.3s，连点 4–5 次后才换 `web_fetch` 成功 | `web_search` 工具本身超时/报错，模型反复重试同一失败工具 |
| **B. 空转死循环** | `todos` | 同一 turn 内连续 13 次 `todos`（step 7→19），每次都成功但模型不收尾 | 弱本地模型陷入"发工具调用→拿到结果→再发同一个工具"的退化循环，从未输出 `finish_reason=stop` |

两个问题都被 **max-steps 上限（≈20 步）** 或用户手动 `ctrl+b` 撤销兜住，但没有被框架主动识别与中断。

---

## 二、详细时间线

### Session 1（fc6eb214…，23:04–23:06）
主 agent step1 调 `agentic_fetch`（会派生**嵌套子会话**，工具从 21 降到 6）。嵌套会话内：
- step1 `web_search` → `error:true`，dur 21372ms
- step2 `web_search` → `error:true`
- step3 `web_fetch` → **成功**（875 tokens，从 9844 压缩）
- step4 `stop`

随后主会话 step2 直接 `stop`（非编程 prompt，走 `narrative answer` 分支）。

### Session 2（0903e098…，prompt_len=21，23:07–23:10）
嵌套子会话跑了 **10 步**：
- `web_search` ×4（step1–4 全部 `error:true`，每次 ≈21.3s）
- `web_fetch` ×1（step5 成功 1063 tok）
- `web_search` ×1（step6 失败）
- `web_fetch` ×3（step7 成功13tok / step8 成功1828tok / step9 `error:true`）
- step10 `stop`

→ 这一轮 `web_search` 被点了 **5 次全部失败**，模型靠 `web_fetch` 才把活干完。

### Session 3（23:11–23:12）
初始化 + 一次 `undoConversationOnly`（23:11:53）。

### Session 4（0903e098…，prompt_len=21，23:12）
**todos 空转现场**：
- step1 `todos`（成功）
- step2 `bash`（成功，建立 undo checkpoint，动了文件）
- step3 `bash`、step4 `todos`、step5 `bash`、step6 `bash`
- **step7→19 连续 13 次 `todos`**：每次 `output_tokens=26`、`input_bytes=12`、`dur_ms=0/1`、`error:false`，step 之间仅隔 ≈0.6s。模型完全在空转，从不产出最终文字。
- step20 请求刚发出即被 `Undo complete`（23:12:45）打断。

### Session 5（e7f58238…，23:22）
prompt_len=9，step1 直接 `stop` + narrative answer，干净收尾（对照组：短问答不触发工具循环）。

---

## 三、根因剖析

### 模式 A：web_search 超时 → 重试风暴
- 日志里 **每一次 `web_search` 都 `error:true`，且 `dur_ms` 恒定在 21360–21378ms**（8 次全部如此）。这种"精确到 ~21.3s 的恒定失败"几乎只能是**工具侧硬编码超时/连接超时**——不是模型在变，是工具在到点返回 error。
- 模型看到的是"我点了 web_search，它报错了"，于是下一轮又点 `web_search`。弱本地模型**不会从失败结果里学会换工具**，直到碰巧改用 `web_fetch` 才成功。
- 该重试发生在 **agentic_fetch 派生的嵌套子会话** 里（所以主会话日志只看到一次 `agentic_fetch`），但代价翻倍：主会话等了 74s（dur_ms 74018）才拿到子代理结果。

### 模式 B：todos 退化循环
- `todos` 是个本地状态工具（`dur_ms=0`，返回当前清单 60 tok）。模型一旦进入"每步都吐一个 tool call"的状态，就反复吐 `todos`，**永远不输出 `finish_reason=stop`**。
- 这正好绕过了已修好的 `narrative-stop-retry` 逻辑（见 MEMORY：2026-07-15 的 `isLikelyCodingTask` 修复）——那条逻辑只在 `finish_reason=stop`（有文字但没工具）时介入。**当前循环是 `finish_reason=tool-calls` 一路到底，narrative 分支根本不触发**，所以没有任何护栏把模型拉回来。
- 框架有 `maxToolCallsPerStep`（单步内工具数闸门）和孤儿调用丢弃，但**没有"跨步连续重复同一工具/同一参数"的护栏**，于是空转到 max-steps 才停。

---

## 四、修复建议（按性价比排序）

1. **修 `web_search` 工具本体（最高优先）**
   - 21.3s 恒定超时是硬伤：检查其 HTTP client / 上游 API 的超时与错误返回。先确认是网络、密钥、还是 endpoint 问题。
   - 在工具层加 **"连续失败 N 次即短路返回明确错误提示"**，避免把"超时错误"原样喂给模型诱使它无限重试。

2. **加"同工具连续失败上限"护栏**
   - 在 `runMainLoopWithLLM` 主循环统计 `consecutiveToolFailures[toolName]`；同一工具连续失败 ≥2–3 次时，注入 nudge（"web_search 已连续失败，请改用 web_fetch 或直接回答"），或在第 3 次直接强制 `stop` 并附说明。
   - 这能直接斩断模式 A。

3. **加"同工具同参数连续空转"护栏（斩断模式 B）**
   - 记录最近若干步的 `tools_called`；若同一 `(tool, 归一化参数)` 连续出现 ≥3 次且未改变上下文，强制插入 nudge 或 `stop`。
   - 这是防止弱模型陷入 tool-call 死循环的关键缺口，目前完全缺失。

4. **把 narrative-stop-retry 的防护面扩大**
   - 当前只在 `stop` 分支生效。建议对"连续多步都是 `tool-calls` 但无实质进展"（如 todos 空转）也触发终结/提示，而不是等 max-steps 撞墙。

5. **降低嵌套 agentic_fetch 的超时放大**
   - 主会话为子代理等了 74s。若 web_search 超时修不好，至少给子代理的 web_search 设更短的单次超时，避免一次 fetch 把整轮拖垮。

---

## 附：关键证据行索引
- web_search 全部失败且固定 ≈21.3s：行 6/10/38/42/46/50/58
- web_fetch 成功：行 14/54/62/66
- todos 连续空转（step7→19）：行 116/120/124/128/132/136/140/144/148/152/156/160
- 嵌套子会话工具数从 21→6：行 4/8/12/16
- 主会话等子代理 74s：行 20（dur_ms 74018）
- 对照组干净收尾：行 167–170

---

## 五、已修复（2026-07-15）

代码改动：`internal/agent/agent_loop_llm.go` + `internal/agent/loop_detection.go`。

1. **让已有的循环检测器真正生效**。原 `hasRepeatedToolCalls` 读 `steps[i].Content`，但主循环每步 `append` 的 `StepResult` 只填了 `FinishReason`/`Usage`，`Content` 恒为空 → 签名永远 `""` → 检测器形同虚设（todos 连点 13 次也拦不住）。现每步执行工具后把真实「调用+结果」组装进独立的 `stepContents []fantasy.ResponseContent`（不污染返回的 `AgentResult`），喂给检测器。签名 = `SHA256(toolName \0 input \0 output \0)`，identical 交互在 10 步窗口内重复 >5 次即 `break` 斩断 todos 式空转。

2. **新增单工具连续失败熔断** `consecutiveToolFailures map[string]int`：某工具连续 `error` 累计。
   - ≥ `maxConsecutiveToolFailures`(3)：注入 nudge——"工具 X 已连续失败 N 次（多半是网络/超时），别再调它，换 fetch/web_fetch 或用已有信息作答"，下一轮生效；
   - ≥ `maxConsecutiveToolFailuresHard`(5)：直接 `break` 结束 turn，杜绝 web_search 超时无限重试；
   - 任意一次成功即清零。

3. 阈值集中在 `loop_detection.go`：`loopDetectionWindowSize=10`、`loopDetectionMaxRepeats=5`、`maxConsecutiveToolFailures=3`、`maxConsecutiveToolFailuresHard=5`；新增 helper `maxFailure(map)`。

**未动的部分**：web_search 工具自身 ~21.3s 硬编码超时未改（属独立组件）；但熔断已把症状兜住（连败 3 次即提示换工具、5 次硬停）。若想治本，再去调 web_search 的 HTTP client 超时。

**验证**：`loop_detection_test.go` 随签名改写并新增 `TestMaxFailure` 与「identical input+error 算循环」「不同 input 同名 error 不算循环（留给熔断）」用例；`go test ./internal/agent/`、`go build ./...`、`gofmt`+`gofumpt -l` 全绿。
