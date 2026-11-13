package agent

import (
	"context"
	"fmt"
	"strings"

	fantasy "github.com/tigerAgent/tigerAgent/internal/llm/agent"

	"github.com/tigerAgent/tigerAgent/internal/agent/tools"
	railctx "github.com/tigerAgent/tigerAgent/internal/context"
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

	// #N recall bounds: a range answer is paged like a search answer, and one
	// expand call may not pull the whole archive into the context at once.
	// recallRefEntryTokens is per entry, and large enough that expanding a big
	// archived entry returns something readable rather than a 600-token stub —
	// reading the wrong-but-complete text beats reading a truncated fragment.
	// The total (recallToolTokenBudget) stays above the query path's needs and
	// below the ingress-compression threshold, so results are never re-fed.
	recallRangePageSize    = 20
	recallExpandMaxIndices = 5
	recallRefEntryTokens   = 1200
)

// recallToolDescription advertises both retrieval channels: keyword search over
// the archive (unchanged) and the exact #N references the summary carries.
const recallToolDescription = `Search this session's ARCHIVED history: content that was compressed out of the working context by summarization (earlier discussion, decisions, tool outputs, code snippets).

Pick ONE action per call:
- query: keyword search (e.g. "redis cache"), ranked; 5 results per page.
- range: [from, to] — archived entries #from..#to in order, 20 per page (add page:2 for more).
- expand: [N, ...] — those entries' full text, capped at ~1200 tokens each (max 5). When an entry is longer, the result says so.

#N is the session-global entry number shown in the summary's [Session Facts] block, in
references like (#1253), and as "#N" in recall results. Use range/expand to read exactly
what a summary reference points at instead of guessing search terms.

Use it whenever you are unsure about something discussed EARLIER in this session that is no longer visible: a decision and its reasons, an exact file path, an error message, a value, or a step already performed. Prefer querying this tool over guessing or re-deriving.

Results are historical snapshots and may be outdated; if they conflict with the current conversation or code state, trust the current state. Returns nothing when no archived content matches.`

// RecallToolParams are the model-facing parameters of the recall tool.
type RecallToolParams struct {
	Query      string `json:"query,omitempty" description:"What to look for in the archived session history (topic, symbol, file path, error text, decision...)"`
	Range      []int  `json:"range,omitempty" description:"[from, to]: read archived entries #from..#to in order, 20 per page. Use #N values from summary references."`
	Expand     []int  `json:"expand,omitempty" description:"#N values whose full text to return (max 5, ~1200 tokens each). Use the numbers from summary references like (#1253)."`
	Page       int    `json:"page,omitempty" description:"Page number (1-based) for range results. Default 1."`
	MaxResults int    `json:"max_results,omitempty" description:"Maximum number of archived entries a query returns (1-8, default 5)"`
}

// recallAction is which of the three retrieval actions a call asked for.
type recallAction int

const (
	recallActionQuery recallAction = iota
	recallActionRange
	recallActionExpand
)

// classifyRecallAction picks the action and names the parameters the chosen
// action cannot use, so a call that mixes them is answered instead of having
// part of it silently dropped.
func classifyRecallAction(p RecallToolParams) (recallAction, []string) {
	var ignored []string
	switch {
	case len(p.Expand) > 0:
		if p.Query != "" {
			ignored = append(ignored, "query")
		}
		if len(p.Range) > 0 {
			ignored = append(ignored, "range")
		}
		if p.Page > 1 {
			ignored = append(ignored, "page")
		}
		if p.MaxResults > 0 {
			ignored = append(ignored, "max_results")
		}
		return recallActionExpand, ignored
	case len(p.Range) > 0:
		if p.Query != "" {
			ignored = append(ignored, "query")
		}
		if p.MaxResults > 0 {
			ignored = append(ignored, "max_results")
		}
		return recallActionRange, ignored
	default:
		if p.Page > 1 {
			ignored = append(ignored, "page")
		}
		return recallActionQuery, ignored
	}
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
			sessionID := tools.GetSessionFromContext(ctx)
			if sessionID == "" {
				return fantasy.NewTextErrorResponse("session id missing from context"), nil
			}
			action, ignored := classifyRecallAction(params)
			note := ignoredNote(ignored)

			switch action {
			case recallActionExpand:
				return fantasy.NewTextResponse(note + runRecallExpand(mgr, sessionID, params.Expand)), nil
			case recallActionRange:
				return fantasy.NewTextResponse(note + runRecallRange(mgr, sessionID, params.Range, params.Page)), nil
			}

			query := strings.TrimSpace(params.Query)
			if query == "" {
				return fantasy.NewTextErrorResponse(
					"one of query, range:[from, to] or expand:[N] is required"), nil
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
				return fantasy.NewTextResponse(note + "no archived history matched: " + query), nil
			}
			var sb strings.Builder
			sb.WriteString(note)
			sb.WriteString("Archived session history matching the query (historical snapshots; may be outdated):\n\n")
			for _, e := range entries {
				sb.WriteString(formatRecallHeader(e.Turn, e.CreatedAt))
				sb.WriteString("\n")
				sb.WriteString(e.Text)
				sb.WriteString("\n\n")
			}
			if hint := refHint(entries); hint != "" {
				sb.WriteString(hint)
			}
			return fantasy.NewTextResponse(sb.String()), nil
		},
	)
}

// runRecallRange answers range:[from, to] with one page of entries in order.
func runRecallRange(mgr *railctx.Manager, sessionID string, rng []int, page int) string {
	if len(rng) != 2 {
		return fmt.Sprintf("range needs exactly two #N values, got %v (example: range:[1201, 1240]).", rng)
	}
	res := mgr.RecallByRange(sessionID, rng[0], rng[1], page, recallRangePageSize,
		recallToolTokenBudget, recallRefEntryTokens)
	if res.Total == 0 {
		return fmt.Sprintf("No archived entries in #%d..#%d. Use the #N values from the summary's "+
			"[Session Facts] block or from earlier recall results.", rng[0], rng[1])
	}
	totalPages := (res.Total + recallRangePageSize - 1) / recallRangePageSize
	cur := page
	if cur < 1 {
		cur = 1
	}
	if cur > totalPages || res.Shown == 0 {
		return fmt.Sprintf("Page %d is outside #%d..#%d (pages 1-%d, %d entries).",
			cur, res.First, res.Last, totalPages, res.Total)
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "Archived entries #%d..#%d, page %d/%d (%d entries; historical snapshots, may be outdated):\n\n",
		res.First, res.Last, cur, totalPages, res.Total)
	for _, e := range res.Entries {
		fmt.Fprintf(&sb, "#%d %s\n%s\n\n", e.Turn, formatRecallHeader(e.Turn, e.CreatedAt), e.Text)
	}
	if note := rangeBudgetNote(res); note != "" {
		sb.WriteString(note)
	}
	if cur*recallRangePageSize < res.Total {
		fmt.Fprintf(&sb, "--- page:%d for the next entries; expand:[N] for one entry's full text ---\n", cur+1)
	}
	return sb.String()
}

// rangeBudgetNote says it when the token budget — not the page size — cut the
// answer short: it names the entries that were left out and the cap that
// shortened the ones that did come back. Those entries are still archived, so
// naming them keeps them reachable; a silently short page reads as "the archive
// does not have them".
func rangeBudgetNote(res railctx.RecallResult) string {
	if len(res.Dropped) == 0 && !res.ClippedText {
		return ""
	}
	var sb strings.Builder
	if len(res.Dropped) > 0 {
		named := res.Dropped
		more := ""
		if extra := len(named) - recallExpandMaxIndices; extra > 0 {
			more = fmt.Sprintf(" (and %d more)", extra)
			named = named[:recallExpandMaxIndices]
		}
		fmt.Fprintf(&sb, "--- token budget: %d returned, %d cut off%s — still archived, expand:[%s] reads them in full ---\n",
			res.Shown, len(res.Dropped), more, formatIndices(named))
	}
	if res.ClippedText {
		fmt.Fprintf(&sb, "--- entries above are capped at %d tokens each; expand:[#N] returns one entry's full text ---\n",
			recallRefEntryTokens)
	}
	return sb.String()
}

// runRecallExpand answers expand:[N, ...] with the full text of each entry,
// naming the indices that have no archived entry instead of returning a
// silently shorter list.
func runRecallExpand(mgr *railctx.Manager, sessionID string, indices []int) string {
	if len(indices) > recallExpandMaxIndices {
		return fmt.Sprintf("expand takes at most %d #N values per call, got %d. "+
			"Send the rest in a separate call.", recallExpandMaxIndices, len(indices))
	}
	res := mgr.RecallByIndex(sessionID, indices, recallToolTokenBudget, recallRefEntryTokens)
	var sb strings.Builder
	if len(res.Entries) == 0 {
		sb.WriteString(fmt.Sprintf("No archived entry for %s.\n", formatIndices(res.Missing)))
		return sb.String()
	}
	fmt.Fprintf(&sb, "Expanded %s (historical snapshots, may be outdated):\n\n", formatIndices(indicesOf(res.Entries)))
	for _, e := range res.Entries {
		fmt.Fprintf(&sb, "#%d %s\n%s\n\n", e.Turn, formatRecallHeader(e.Turn, e.CreatedAt), e.Text)
	}
	if len(res.Missing) > 0 {
		fmt.Fprintf(&sb, "No archived entry for %s — those turns were never compressed away (still in the working context) or were deleted.\n",
			formatIndices(res.Missing))
	}
	if len(res.Dropped) > 0 {
		fmt.Fprintf(&sb, "--- %s did not fit this call's token budget; expand them in another call (up to %d at a time) ---\n",
			formatIndices(res.Dropped), recallExpandMaxIndices)
	}
	if res.ClippedText {
		fmt.Fprintf(&sb, "--- entries above are capped at %d tokens each, so their text may be partial ---\n",
			recallRefEntryTokens)
	}
	return sb.String()
}

// refHint points the model at the exact-#N channel when a query result already
// carries a usable reference, so a follow-up reads the entry instead of
// searching for it again.
func refHint(entries []railctx.Entry) string {
	for _, e := range entries {
		if e.Turn >= 0 {
			return fmt.Sprintf("--- Read this entry in full: expand:[%d]; read around it: range:[%d, %d] ---\n",
				e.Turn, max(0, e.Turn-3), e.Turn+3)
		}
	}
	return ""
}

func indicesOf(entries []railctx.Entry) []int {
	out := make([]int, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.Turn)
	}
	return out
}

func formatIndices(indices []int) string {
	if len(indices) == 0 {
		return "none"
	}
	parts := make([]string, 0, len(indices))
	for _, i := range indices {
		parts = append(parts, fmt.Sprintf("#%d", i))
	}
	return strings.Join(parts, ", ")
}

// ignoredNote names the parameters the chosen action cannot use, so nothing is
// dropped silently.
func ignoredNote(ignored []string) string {
	if len(ignored) == 0 {
		return ""
	}
	return "Ignored: " + strings.Join(ignored, ", ") + " (one action per call).\n\n"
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
