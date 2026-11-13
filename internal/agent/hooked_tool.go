package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"

	"github.com/tidwall/sjson"
	"github.com/tigerAgent/tigerAgent/internal/agent/tools"
	"github.com/tigerAgent/tigerAgent/internal/hooks"
	fantasy "github.com/tigerAgent/tigerAgent/internal/llm/agent"
	"github.com/tigerAgent/tigerAgent/internal/permission"
	"github.com/tigerAgent/tigerAgent/internal/undo"
)

// hookedTool wraps a fantasy.AgentTool to run PreToolUse hooks before
// delegating to the inner tool.
type hookedTool struct {
	inner  fantasy.AgentTool
	runner *hooks.Runner
}

func newHookedTool(inner fantasy.AgentTool, runner *hooks.Runner) *hookedTool {
	return &hookedTool{inner: inner, runner: runner}
}

// wrapToolsWithHooks returns a tool slice with each entry wrapped in a
// hookedTool and, for the top-level agent, a snapshotTool that captures a
// pre-turn git snapshot before the first mutating tool runs.
//
// Sub-agents are intentionally never wrapped: their mutations happen within
// the parent turn and are already covered by the parent's full-tree snapshot
// (taken before the parent's first mutating tool, which includes the
// sub-agent invocation itself).
func wrapToolsWithHooks(tools []fantasy.AgentTool, runner *hooks.Runner, isSubAgent bool, snap *undo.Snapshotter) []fantasy.AgentTool {
	if isSubAgent {
		return tools
	}
	if runner == nil && snap == nil {
		return tools
	}
	out := make([]fantasy.AgentTool, len(tools))
	for i, tool := range tools {
		wrapped := tool
		if runner != nil {
			wrapped = newHookedTool(wrapped, runner)
		}
		if snap != nil && isMutatingTool(wrapped.Info().Name) {
			wrapped = &snapshotTool{inner: wrapped, snap: snap}
		}
		out[i] = wrapped
	}
	return out
}

// mutatingTools is the set of tool names whose execution can change the
// working tree (or the on-disk repo state). The first one to run in a turn
// triggers the lazy pre-turn snapshot.
var mutatingTools = map[string]bool{
	tools.WriteToolName:     true,
	tools.EditToolName:      true,
	tools.MultiEditToolName: true,
	tools.BashToolName:      true,
	tools.DownloadToolName:  true,
	AgentToolName:           true,
}

func isMutatingTool(name string) bool {
	return mutatingTools[name]
}

// snapshotTool wraps a mutating tool so a lazy git snapshot is taken before
// the first mutating tool of a turn runs. The snapshot is best-effort: a
// failure must never block the agent's work.
type snapshotTool struct {
	inner fantasy.AgentTool
	snap  *undo.Snapshotter
}

func (t *snapshotTool) Info() fantasy.ToolInfo { return t.inner.Info() }

func (t *snapshotTool) ProviderOptions() fantasy.ProviderOptions { return t.inner.ProviderOptions() }

func (t *snapshotTool) SetProviderOptions(opts fantasy.ProviderOptions) {
	t.inner.SetProviderOptions(opts)
}

func (t *snapshotTool) Run(ctx context.Context, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
	if t.snap != nil {
		t.snap.MaybeSnapshot(ctx)
	}
	return t.inner.Run(ctx, call)
}

func (h *hookedTool) Info() fantasy.ToolInfo {
	return h.inner.Info()
}

func (h *hookedTool) ProviderOptions() fantasy.ProviderOptions {
	return h.inner.ProviderOptions()
}

func (h *hookedTool) SetProviderOptions(opts fantasy.ProviderOptions) {
	h.inner.SetProviderOptions(opts)
}

func (h *hookedTool) Run(ctx context.Context, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
	sessionID := tools.GetSessionFromContext(ctx)
	result, err := h.runner.Run(ctx, hooks.EventPreToolUse, sessionID, call.Name, call.Input)
	if err != nil {
		slog.Warn("Hook execution error, proceeding with tool call",
			"tool", call.Name, "error", err)
	}

	if result.Decision == hooks.DecisionDeny || result.Halt {
		reason := fmt.Sprintf("Tool call blocked by hook. Reason: %s", result.Reason)
		if result.Halt {
			reason = fmt.Sprintf("Turn halted by hook. Reason: %s", result.Reason)
		}
		resp := fantasy.NewTextErrorResponse(reason)
		// Halt ends the whole turn; a plain deny only blocks this tool
		// call so the model can see the error and try something else.
		resp.StopTurn = result.Halt
		resp.Metadata = hookMetadataJSON(result)
		return resp, nil
	}

	if result.UpdatedInput != "" {
		call.Input = result.UpdatedInput
	}

	// An explicit allow from a hook pre-approves the permission prompt for
	// this tool call. Deny is already handled above; silence falls through
	// to the normal permission flow.
	if result.Decision == hooks.DecisionAllow {
		ctx = permission.WithHookApproval(ctx, call.ID)
	}

	resp, err := h.inner.Run(ctx, call)
	if err != nil {
		return resp, err
	}

	if result.Context != "" {
		if resp.Content != "" {
			resp.Content += "\n"
		}
		resp.Content += result.Context
	}

	resp.Metadata = mergeHookMetadata(resp.Metadata, result)
	return resp, nil
}

// buildHookMetadata creates a HookMetadata from an AggregateResult.
func buildHookMetadata(result hooks.AggregateResult) hooks.HookMetadata {
	return hooks.HookMetadata{
		HookCount:    result.HookCount,
		Decision:     result.Decision.String(),
		Halt:         result.Halt,
		Reason:       result.Reason,
		InputRewrite: result.UpdatedInput != "",
		Hooks:        result.Hooks,
	}
}

// hookMetadataJSON builds a JSON string containing only the hook metadata.
func hookMetadataJSON(result hooks.AggregateResult) string {
	meta := buildHookMetadata(result)
	data, err := json.Marshal(meta)
	if err != nil {
		return ""
	}
	return `{"hook":` + string(data) + `}`
}

// mergeHookMetadata injects hook metadata into existing tool metadata.
func mergeHookMetadata(existing string, result hooks.AggregateResult) string {
	if result.HookCount == 0 {
		return existing
	}
	meta := buildHookMetadata(result)
	data, err := json.Marshal(meta)
	if err != nil {
		return existing
	}
	if existing == "" {
		existing = "{}"
	}
	merged, err := sjson.SetRaw(existing, "hook", string(data))
	if err != nil {
		return existing
	}
	return merged
}
