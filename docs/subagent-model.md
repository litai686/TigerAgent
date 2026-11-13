# 子代理独立 LLM 模型支持 — 开发设计文档（方案 A）

> 状态：设计稿（待实现）
> 关联代码：`internal/agent/coordinator.go`、`internal/config/config.go`
> 目标：让 `agent`（task 子代理）与 `agentic_fetch`（网络分析子代理）使用与主代理不同的独立 LLM 模型。

---

## 1. 背景与目标

当前 tigerAgent 中，主代理、`agent` 工具子代理、`agentic_fetch` 子代理全部使用同一个模型
（`tigerAgent.json` 中的 `model` 字段，即 `Config.ActiveModel`）。`buildAgentModels` 虽然接收
`isSubAgent` 参数，但**从未使用它**（`internal/agent/coordinator.go:700`）。

目标：

- 新增一个顶层配置项 `subagent_model`，格式与 `model` 完全一致（复用 `SelectedModel`）。
- 配置后，所有子代理（task 子代理 + agentic_fetch 子代理）自动改用该模型。
- 未配置时行为与现在完全一致（回退到 `ActiveModel`），零迁移成本。

## 2. 现状分析：模型解析链路

### 2.1 单一模型解析函数

```go
// internal/agent/coordinator.go:700
func (c *coordinator) buildAgentModels(ctx context.Context, isSubAgent bool) (Model, error)
```

该函数是**唯一**的模型构建入口，流程：

1. `activeCfg := c.cfg.Config().ActiveModel`（`:701`）—— 硬编码取主模型
2. `providerCfg, ok := c.cfg.Config().Providers.Get(activeCfg.Provider)`（`:706`）
3. 在 `providerCfg.Models` 中按 `ID == activeCfg.Model` 找 `modelInfo`（`:712-717`）
4. `modelInfo.Disabled` 校验（`:724`）
5. openrouter 特例：`modelID += ":exacto"`（`:729-731`）
6. 分支构建 Client：
   - 远程池模型：`config.NewRoundRobinRunner(*modelInfo, ...)`（`:737-745`）
   - 本地模型：`c.newLLMClient(providerCfg, activeCfg)`（`:746-756`）
7. 返回 `Model{Client, ModelInfo, ModelCfg: activeCfg, FlatRate}`

### 2.2 三个调用点

| 调用点 | 位置 | isSubAgent |
|---|---|---|
| 主代理 / 周期刷新 | `coordinator.go:478`（`buildAgent`）、`coordinator.go:858`（`UpdateModels`） | `false` |
| task 子代理 | `coordinator.go:478`（`buildAgent`，经 `agent_tool.go:36` 传入 `true`） | `true` |
| agentic_fetch 子代理 | `agentic_fetch_tool.go:145` | `true` |

### 2.3 下游是否已"模型无关"？

对 `buildAgentModels` 返回的 `Model` 的全部下游使用点逐项核查，确认它们都基于
`model.ModelCfg.*` 而非全局 `ActiveModel`，**因此只要返回的 Model 正确，下游零改动**：

| 使用点 | 位置 | 基于 |
|---|---|---|
| `SystemPromptPrefix` | `coordinator.go:487`（`model.ModelCfg.Provider` 查 provider） | ✅ 模型驱动 |
| `prompt.Build(ctx, model.ModelCfg.Provider, model.ModelCfg.Model, ...)` | `coordinator.go:525` | ✅ 模型驱动 |
| `Expander`（LLM 查询扩展） | `coordinator.go:500`（`model.Client` / `model.ModelInfo.ID`） | ⚠️ 见 §5.1 |
| `runSubAgent` 采样参数 | `coordinator.go:1197-1219`（`params.Agent.Model()` + `getProviderOptions(model, providerCfg)`，provider 从 `model.ModelCfg.Provider` 取） | ✅ 模型驱动 |
| agentic_fetch 系统提示词 / provider | `agentic_fetch_tool.go:150,155` | ✅ 模型驱动 |
| `effectiveMaxTokens` | `coordinator.go:401`（基于 `modelInfo`） | ✅ 模型驱动 |

**结论**：核心改动集中在 `buildAgentModels` 一个函数 + 一个配置字段，其余全部自动生效。

## 3. 配置设计

### 3.1 配置结构（`internal/config/config.go:574`）

在 `Config` 中新增字段，紧邻 `ActiveModel` 与 `AgentVisionModel`：

```go
// SubAgentModel selects the model used by sub-agents (the "agent" task
// sub-agent and the "agentic_fetch" analysis sub-agent). When unset,
// sub-agents use the active model (Config.ActiveModel).
SubAgentModel SelectedModel `json:"subagent_model,omitempty" jsonschema:"description=The model used by sub-agents (agent / agentic_fetch), falls back to the active model when unset,example={\"model\":\"deepseek-v3\",\"provider\":\"deepseek\"}"`
```

设计决策：

- **值类型 `SelectedModel`**（与 `ActiveModel` 一致），空值判据为 `Model == ""`。
- 语义与 `AgentVisionModel`（`*SelectedModel`）不同：vision model 有内建默认值，所以用指针区分
  "未配置"与"显式空"；`subagent_model` 不需要默认值，"未配置 → 用 ActiveModel"即可，值类型足够。
- **不参与 `resolveActiveModel`**：该函数只负责主模型的选择/回退（`load.go:642`）。
  `subagent_model` 为可选覆盖，应在使用时惰性校验（见 §4.1），避免启动时因配置错误整体失败。

### 3.2 schema 同步

`tigerAgent.json` 的 JSON Schema 由 `internal/cmd/schema.go` 从 `Config` 反射生成
（`tigerAgent schema` 命令输出，根目录 `schema.json` 是发布产物）。字段带 `jsonschema` tag 即自动
进入 schema，无需手改 `schema.json`，但需在发布前重新生成：

```sh
go run . schema > schema.json
```

## 4. 核心改动：`buildAgentModels` 模型选择分支

### 4.1 目标重构（`internal/agent/coordinator.go:700`）

将函数改造为"先选 SelectedModel，再走既有解析逻辑"：

```go
// buildAgentModels resolves and builds the model used for agent work.
// Sub-agents (isSubAgent) use Config.SubAgentModel when configured,
// falling back to the active model. All other work uses the active model.
func (c *coordinator) buildAgentModels(ctx context.Context, isSubAgent bool) (Model, error) {
	activeCfg := c.cfg.Config().ActiveModel
	// NEW: sub-agent model override
	selected := activeCfg
	if isSubAgent {
		if sub := c.cfg.Config().SubAgentModel; sub.Model != "" {
			selected = sub
		}
	}
	if selected.Model == "" {
		return Model{}, errActiveModelNotSelected
	}

	providerCfg, ok := c.cfg.Config().Providers.Get(selected.Provider)
	if !ok {
		// NEW: tolerate a misconfigured subagent_model by falling back to
		// the active model instead of failing the sub-agent run.
		if selected != activeCfg {
			slog.Warn("subagent_model provider not configured; falling back to active model",
				"provider", selected.Provider, "model", selected.Model)
			return c.buildAgentModels(ctx, false)
		}
		return Model{}, errActiveModelProviderNotConfigured
	}

	var modelInfo *config.ModelInfo
	for i := range providerCfg.Models {
		m := &providerCfg.Models[i]
		if m.ID == selected.Model {
			modelInfo = m
		}
	}
	if modelInfo == nil || modelInfo.Disabled {
		if selected != activeCfg {
			slog.Warn("subagent_model not found or disabled; falling back to active model",
				"provider", selected.Provider, "model", selected.Model)
			return c.buildAgentModels(ctx, false)
		}
		if modelInfo == nil {
			return Model{}, errActiveModelNotFound
		}
		return Model{}, errActiveModelUnavailable
	}

	modelID := selected.Model
	if selected.Provider == "openrouter" && isExactoSupported(modelID) {
		modelID += ":exacto"
	}

	if modelInfo.BackendPool != nil {
		model := Model{
			Client:    config.NewRoundRobinRunner(*modelInfo, c.llmClientOpts(providerCfg)...),
			ModelInfo: *modelInfo,
			ModelCfg:  selected,
			FlatRate:  providerCfg.FlatRate,
		}
		return model, nil
	}
	client, err := c.newLLMClient(providerCfg, selected)
	if err != nil {
		return Model{}, err
	}
	model := Model{
		Client:    client,
		ModelInfo: *modelInfo,
		ModelCfg:  selected,
		FlatRate:  providerCfg.FlatRate,
	}
	return model, nil
}
```

要点：

- **回退语义**：`subagent_model` 配置了但 provider 缺失 / model 不存在 / disabled 时，
  **回退 ActiveModel 并打 warn**，不让子代理运行整体失败（主模型路径保持原有严格报错）。
- `selected != activeCfg` 用结构体比较判断是否走了覆盖分支；`SelectedModel` 全部字段可比较，
  也可显式用布尔标志更清晰（实现时二选一，推荐布尔标志 `isOverride`）。
- `newLLMClient` 第二参 `modelCfg` 当前被 `_ = modelCfg` 忽略（`coordinator.go:769`，模型 ID
  每次请求经 `llm.Request.Model` 传入），因此传 `selected` 与传 `activeCfg` 无差异，无需改该函数。

### 4.2 其他文件改动

| 文件 | 改动 |
|---|---|
| `internal/config/config.go:574` | `Config` 增加 `SubAgentModel` 字段（§3.1） |
| `internal/agent/coordinator.go:700` | `buildAgentModels` 模型选择分支（§4.1） |
| 无 | `agent_tool.go`、`agentic_fetch_tool.go`、`runSubAgent`、`buildAgent` 均无需改动（§2.3 已核查） |

### 4.3 热更新行为

#### 配置刷新链路（server API）

```
POST /v1/workspaces/{id}/config/set            (server/config.go:32)
  └─ backend.SetConfigField                     (backend/config.go:41)
      └─ store.SetConfigField → 写盘 + autoReload
          └─ 内存 Config 原子替换（c.cfg.Config() 每次读最新，无缓存）
      └─ publishConfigChanged(ws)               (backend/config.go:49，仅发 SSE 事件)
```

#### 子代理模型何时拾取新配置

| 子代理 | 刷新时机 | 机制 |
|---|---|---|
| task 子代理（agent 工具） | **下一次主代理 run 前**（兜底） | `coordinator.run` 每次运行前强制调 `UpdateModels`（`coordinator.go:243`）→ `buildTools`（`:881`）→ `c.agentTool(ctx)`（`:579`）→ `buildAgent`（`agent_tool.go:36`）→ `buildAgentModels(ctx, true)`（`coordinator.go:478`）重新解析 |
| task 子代理（agent 工具） | `POST /v1/workspaces/{id}/agent/update` 后立即 | UI/客户端收到 `ConfigChanged` 事件后调用（`backend/agent.go:154` → `ws.UpdateAgentModel` → `UpdateModels`） |
| agentic_fetch | **每次工具调用** | handler 每次现调 `buildAgentModels(ctx, true)`（`agentic_fetch_tool.go:145`），天然读最新配置 |

#### ⚠️ 注意事项

1. `SetConfigField` 只发布 `ConfigChanged` 事件，**不会自动调 `agent/update`**。TUI/桌面端
   会订阅该事件后自动触发重建；**纯 API 调用方**若只调 `config/set` 不调 `agent/update`，
   task 子代理要等下一次 prompt 运行前才重建（`coordinator.go:243` 的兜底仍保证最终生效，
   agentic_fetch 不受影响）。
2. 同一 run 内：本次 run 的 task 子代理是 run 前刚构建的旧实例，中途改配置不影响本次；
   下个 run 自动生效。
3. 与 `ActiveModel` 相同，`subagent_model` 引用的 provider 必须存在于同一份配置的
   `providers` 段中（一并 autoReload），不存在时按 §4.1 回退主模型并 warn。

## 5. 边界情况与决策

### 5.1 Expander（LLM 查询扩展）模型选择 ⚠️

`buildAgent`（`coordinator.go:500`）给 task 子代理挂载：

```go
Expander: railctx.NewLLMExpander(newExpanderCompletion(model.Client, model.ModelInfo.ID)),
```

expander 使用**该代理自己的模型**。当前注释明确假设"本地模型无 per-call 成本"
（`coordinator.go:494-499`）。`subagent_model` 若为远程付费模型，每次历史 recall 的
查询扩展都会产生额外费用。

决策：**expander 固定使用主代理模型**，与"扩展是内部 side-task"的定位一致。在 `buildAgent` 中
为子代理单独解析主模型做 expansion：

```go
// coordinator.go:500 附近，buildAgent 内
expanderModel, err := c.buildAgentModels(ctx, false) // 主模型
if err != nil {
    return nil, err
}
expander := railctx.NewLLMExpander(newExpanderCompletion(expanderModel.Client, expanderModel.ModelInfo.ID))
if isSubAgent && c.cfg.Config().SubAgentModel.Model != "" {
    // 子代理用独立付费模型时，扩展仍走主模型，避免额外费用
    expander = railctx.NewLLMExpander(newExpanderCompletion(expanderModel.Client, expanderModel.ModelInfo.ID))
}
result := NewSessionAgent(SessionAgentOptions{ ..., Expander: expander, ... })
```

> 注：`agentic_fetch` 不走 `buildAgent`（直接 `NewSessionAgent`，`agentic_fetch_tool.go:176`），
> 且未挂 `Expander`，不受影响。

### 5.2 `cloneForWrite`（config.go:657）

`cloneForWrite` 只为可变字段（RecentModels/MCP/Options）做深拷贝。`SubAgentModel` 与
`ActiveModel` 一样在 load 后不可变，**无需加入 clone**。

### 5.3 配置校验

- `subagent_model` 未配置（`Model == ""`）：直接走 ActiveModel，零行为变化。
- 配置无效：运行时回退 + warn（§4.1），不阻断启动、不阻断子代理运行。
- 与 UI：`internal/ui/model/` 的模型选择器只管理 `ActiveModel`（`store.go:340`），
  `subagent_model` 暂不接入 UI，属后续可选项（文档中标注）。

## 6. 测试计划

| 测试 | 位置（建议） | 覆盖点 |
|---|---|---|
| `buildAgentModels` 子代理分支单测 | `internal/agent/`（复用现有 coordinator 测试基建，如 `agenttest.NewCoordinator`） | ① 未配置 → 用 ActiveModel；② 配置 → 用 SubAgentModel（断言 `ModelCfg`/`ModelInfo.ID`）；③ provider 缺失回退；④ model 不存在回退；⑤ disabled 回退；⑥ round-robin 池模型分支 |
| 配置加载单测 | `internal/config/load_test.go` 风格 | `subagent_model` 字段解析、默认零值、json schema tag |
| 回归 | 现有 `internal/agent` 与 `internal/backend` 测试 | 确认默认路径行为不变 |
| 手工验证 | 配置示例（§7） | 主代理与子代理分别打日志确认模型 ID；`updateParentSessionCost` 费用仍正确累计到父会话 |

## 7. 配置示例

```jsonc
// tigerAgent.json
{
  "model": {
    "provider": "openai",
    "model": "gpt-4o"
  },
  "subagent_model": {
    "provider": "deepseek",
    "model": "deepseek-v3"
  },
  "providers": {
    "openai": { "base_url": "https://api.openai.com/v1", "api_key": "$OPENAI_API_KEY" },
    "deepseek": { "base_url": "https://api.deepseek.com/v1", "api_key": "$DEEPSEEK_API_KEY" }
  }
}
```

效果：

- 主对话、总结、主代理侧 recall 扩展 → `gpt-4o`
- `agent` 工具子代理 → `deepseek-v3`（含其系统提示词构建、采样参数、maxTokens）
- `agentic_fetch` 子代理 → `deepseek-v3`
- 子会话 token 费用照常累计进父会话（`updateParentSessionCost`）

## 8. 验收标准

1. 未配置 `subagent_model` 时，全链路行为与改动前一致（回归测试全绿）。
2. 配置后，task 子代理与 agentic_fetch 子代理的每次 LLM 请求使用独立模型（日志可证）。
3. 子代理模型配置无效时，子代理自动回退主模型并输出 warn，不中断运行。
4. 子代理为付费模型时，recall 查询扩展仍走主模型，无隐藏费用。
5. `tigerAgent schema` 生成的 schema 包含 `subagent_model` 字段。

## 9. 实施顺序（建议）

1. `internal/config/config.go`：新增 `SubAgentModel` 字段。
2. `internal/agent/coordinator.go`：重构 `buildAgentModels` 选择分支 + 回退逻辑。
3. `internal/agent/coordinator.go`：`buildAgent` 中 expander 固定主模型（§5.1）。
4. 补测试（§6），跑 `go build ./...` 与相关测试包。
5. `go run . schema > schema.json` 同步 schema。
