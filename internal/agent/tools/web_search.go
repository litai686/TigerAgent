package tools

import (
	"context"
	_ "embed"
	"html/template"
	"log/slog"
	"net/http"

	fantasy "github.com/tigerAgent/tigerAgent/internal/llm/agent"
)

//go:embed web_search.md.tpl
var webSearchDescriptionTmpl []byte

var webSearchDescriptionTpl = template.Must(
	template.New("webSearchDescription").
		Parse(string(webSearchDescriptionTmpl)),
)

// NewWebSearchTool creates a web search tool. Searches go to a fixed
// external endpoint (Bing), so — unlike fetch/download, which accept
// arbitrary URLs — it does not request user permission. It is available to
// both the main agent and sub-agents.
func NewWebSearchTool(client *http.Client) fantasy.AgentTool {
	// The default searcher is process-wide so session cookies, the bot-check
	// cooldown, and the result cache survive tool rebuilds between runs.
	searcher := defaultBingSearcher()
	if client != nil {
		searcher = newBingSearcher(client)
	}

	return fantasy.NewParallelAgentTool(
		WebSearchToolName,
		renderToolDescription(webSearchDescriptionTpl),
		func(ctx context.Context, params WebSearchParams, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
			if params.Query == "" {
				return fantasy.NewTextErrorResponse("query is required"), nil
			}

			maxResults := params.MaxResults
			if maxResults <= 0 {
				maxResults = 10
			}
			if maxResults > 20 {
				maxResults = 20
			}

			results, err := searcher.search(ctx, params.Query, maxResults)
			slog.Debug("Web search completed", "query", params.Query, "results", len(results), "err", err)
			if err != nil {
				return fantasy.NewTextErrorResponse("Failed to search: " + err.Error()), nil
			}

			return fantasy.NewTextResponse(formatSearchResults(results)), nil
		},
	)
}
