package agent

import (
	"context"
	"strings"

	railctx "github.com/admAgent/admAgent/internal/context"
	fantasy "github.com/admAgent/admAgent/internal/llm/agent"

	"github.com/admAgent/admAgent/internal/agent/tools"
)

const (
	// RecallToolName is the model-facing name of the active Rail 3 retrieval
	// tool. It is injected by the sessionAgent itself (not the coordinator's
	// tool catalogue) because it needs the agent's own context manager.
	RecallToolName = "recall"

	// recallToolTokenBudget bounds a single tool invocation's result so a
	// broad query cannot flood the conversation; it sits below the tool
	// result ingress-compression threshold, so results are never re-fed to
	// the compressor.
	recallToolTokenBudget = 2000

	// recallToolDefaultResults / recallToolMaxResults bound how many archived
	// entries one call may return.
	recallToolDefaultResults = 5
	recallToolMaxResults     = 8
)

const recallToolDescription = `Search this session's ARCHIVED history: content that was compressed out of the working context by summarization (earlier discussion, decisions, tool outputs, code snippets).

Use it whenever you are unsure about something discussed EARLIER in this session that is no longer visible: a decision and its reasons, an exact file path, an error message, a value, or a step already performed. Prefer querying this tool over guessing or re-deriving.

Results are historical snapshots and may be outdated; if they conflict with the current conversation or code state, trust the current state. Returns nothing when no archived content matches.`

// RecallToolParams are the model-facing parameters of the recall tool.
type RecallToolParams struct {
	Query      string `json:"query" description:"What to look for in the archived session history (topic, symbol, file path, error text, decision...)"`
	MaxResults int    `json:"max_results,omitempty" description:"Maximum number of archived entries to return (1-8, default 5)"`
}

// newRecallTool builds the active-retrieval counterpart of the passive Rail 3
// auto-injection. The passive path is strict and may inject nothing; this
// tool is the LENIENT path (best-effort match guaranteed when anything
// matches) because the model asked explicitly and can judge relevance itself.
func newRecallTool(mgr *railctx.Manager) fantasy.AgentTool {
	return fantasy.NewParallelAgentTool(
		RecallToolName,
		recallToolDescription,
		func(ctx context.Context, params RecallToolParams, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
			query := strings.TrimSpace(params.Query)
			if query == "" {
				return fantasy.NewTextErrorResponse("query is required"), nil
			}
			sessionID := tools.GetSessionFromContext(ctx)
			if sessionID == "" {
				return fantasy.NewTextErrorResponse("session id missing from context"), nil
			}
			n := params.MaxResults
			if n <= 0 {
				n = recallToolDefaultResults
			}
			if n > recallToolMaxResults {
				n = recallToolMaxResults
			}
			entries := mgr.RecallRankedWithin(ctx, sessionID, query, n, recallToolTokenBudget)
			if len(entries) > n {
				entries = entries[:n]
			}
			if len(entries) == 0 {
				return fantasy.NewTextResponse("no archived history matched: " + query), nil
			}
			var sb strings.Builder
			sb.WriteString("Archived session history matching the query (historical snapshots; may be outdated):\n\n")
			for _, e := range entries {
				sb.WriteString(formatRecallHeader(e.Turn, e.CreatedAt))
				sb.WriteString("\n")
				sb.WriteString(e.Text)
				sb.WriteString("\n\n")
			}
			return fantasy.NewTextResponse(sb.String()), nil
		},
	)
}

// withRecallTool appends the recall tool to a tool list unless one with the
// same name is already present. The sessionAgent injects it on construction
// and on every SetTools so the tool survives coordinator catalogue rebuilds.
func withRecallTool(list []fantasy.AgentTool, mgr *railctx.Manager) []fantasy.AgentTool {
	if mgr == nil {
		return list
	}
	for _, t := range list {
		if t.Info().Name == RecallToolName {
			return list
		}
	}
	return append(list, newRecallTool(mgr))
}
