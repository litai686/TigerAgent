package tools

import (
	"context"
	_ "embed"
	"fmt"
	"strings"
	"time"

	browserpkg "github.com/tigerAgent/tigerAgent/internal/browser"
	"github.com/tigerAgent/tigerAgent/internal/config"
	fantasy "github.com/tigerAgent/tigerAgent/internal/llm/agent"
	"github.com/tigerAgent/tigerAgent/internal/permission"
)

// BrowserToolName is the contract string shared with config.SetupAgents.
const BrowserToolName = config.BrowserToolName

//go:embed browser.md.tpl
var browserDescription string

// BrowserParams is the single action-based browser tool input.
type BrowserParams struct {
	Action     string `json:"action" description:"Action to perform"`
	URL        string `json:"url,omitempty" description:"URL for start or navigate"`
	Ref        int    `json:"ref,omitempty" description:"Element ref from the latest snapshot (starts at 1)"`
	Selector   string `json:"selector,omitempty" description:"CSS selector, used when ref is not set"`
	Text       string `json:"text,omitempty" description:"Text for type, or text to wait for"`
	Key        string `json:"key,omitempty" description:"Key or combination for press, e.g. Enter or Control+A"`
	Expression string `json:"expression,omitempty" description:"JavaScript expression for evaluate"`
	Direction  string `json:"direction,omitempty" description:"Scroll direction: up, down, top, bottom"`
	FullPage   bool   `json:"full_page,omitempty" description:"Capture the full page for screenshot"`
	WaitUntil  string `json:"wait_until,omitempty" description:"Navigation wait: load, domcontentloaded, networkidle"`
	TimeoutMS  int    `json:"timeout_ms,omitempty" description:"Action timeout in milliseconds"`
	Limit      int    `json:"limit,omitempty" description:"Maximum entries for console or network"`
	RequestID  string `json:"request_id,omitempty" description:"Network request ID to read the response body"`
}

// NewBrowserTool builds the browser tool with the process-wide manager.
func NewBrowserTool(
	cfg *config.ConfigStore,
	permissions permission.Service,
	workingDir string,
	supportsImages bool,
	describeImage ImageDescriber,
) fantasy.AgentTool {
	return newBrowserTool(browserpkg.Default(), cfg, permissions, workingDir, supportsImages, describeImage)
}

// browserManager is the subset of browser.Manager the tool depends on. Tests
// replace it to exercise lifecycle decisions without spawning a real browser.
type browserManager interface {
	Get(ctx context.Context, store *config.ConfigStore, sessionID string) (*browserpkg.Browser, error)
	Existing(store *config.ConfigStore, sessionID string) (*browserpkg.Browser, bool)
	CloseSession(sessionID string)
}

func newBrowserTool(
	manager browserManager,
	cfg *config.ConfigStore,
	permissions permission.Service,
	workingDir string,
	supportsImages bool,
	describeImage ImageDescriber,
) fantasy.AgentTool {
	return fantasy.NewAgentTool(
		BrowserToolName,
		browserDescription,
		func(ctx context.Context, params BrowserParams, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
			sessionID := GetSessionFromContext(ctx)
			if sessionID == "" {
				return browserErrorResponse(fmt.Errorf("session ID is required for browser tools")), nil
			}
			if permissions != nil {
				granted, err := permissions.Request(ctx, permission.CreatePermissionRequest{
					SessionID:   sessionID,
					ToolCallID:  call.ID,
					ToolName:    BrowserToolName,
					Action:      "execute",
					Description: fmt.Sprintf("Use the browser: %s", params.Action),
					Params:      params,
					Path:        workingDir,
				})
				if err != nil {
					return fantasy.ToolResponse{}, err
				}
				if !granted {
					return NewPermissionDeniedResponse(), nil
				}
			}

			action := strings.ToLower(strings.TrimSpace(params.Action))
			if action == "" {
				return browserErrorResponse(browserpkg.ValidateURL(cfg.Config().Browser, "")), nil
			}
			actionCtx := browserpkg.WithActionTimeout(ctx, durationMS(params.TimeoutMS))

			switch action {
			case "start":
				if params.URL != "" {
					if err := browserpkg.ValidateURL(cfg.Config().Browser, params.URL); err != nil {
						return browserErrorResponse(err), nil
					}
				}
				b, err := manager.Get(ctx, cfg, sessionID)
				if err != nil {
					return browserErrorResponse(err), nil
				}
				if params.URL != "" {
					if err := b.Page().Navigate(actionCtx, params.URL, params.WaitUntil, durationMS(params.TimeoutMS)); err != nil {
						return browserErrorResponse(err), nil
					}
				}
				return fantasy.NewTextResponse(browserStatus(actionCtx, b)), nil

			case "status":
				b, ok := manager.Existing(cfg, sessionID)
				if !ok {
					return browserErrorResponse(browserpkg.NewNotStarted()), nil
				}
				return fantasy.NewTextResponse(browserStatus(actionCtx, b)), nil

			case "close":
				manager.CloseSession(sessionID)
				return fantasy.NewTextResponse("browser closed"), nil
			}

			// Validate before lazily starting a browser: a rejected action or URL
			// must not spawn a process (or evict another session's browser via
			// the LRU cap) just to fail afterwards.
			switch action {
			case "navigate":
				if err := browserpkg.ValidateURL(cfg.Config().Browser, params.URL); err != nil {
					return browserErrorResponse(err), nil
				}
			case "snapshot", "click", "type", "press", "scroll", "wait", "evaluate", "console", "network", "screenshot":
			default:
				return browserErrorResponse(browserpkg.NewInvalidAction(action)), nil
			}

			// Lazy start: browser state is process-local, so it may be gone after
			// an idle reap, an LRU eviction or a server restart. Conversation
			// history still shows the browser running, so relaunch instead of
			// returning not_started and costing the model a recovery round trip.
			b, err := manager.Get(ctx, cfg, sessionID)
			if err != nil {
				return browserErrorResponse(err), nil
			}
			page := b.Page()

			switch action {
			case "navigate":
				if err := page.Navigate(actionCtx, params.URL, params.WaitUntil, durationMS(params.TimeoutMS)); err != nil {
					return browserErrorResponse(err), nil
				}
			case "snapshot":
				entries, err := page.Snapshot(actionCtx, params.Selector, params.Limit)
				if err != nil {
					return browserErrorResponse(err), nil
				}
				return fantasy.NewTextResponse(browserHeader(actionCtx, b) + "\n" + formatSnapshot(entries)), nil
			case "click":
				if err := page.Click(actionCtx, params.Ref, params.Selector); err != nil {
					return browserErrorResponse(err), nil
				}
			case "type":
				if err := page.Type(actionCtx, params.Ref, params.Selector, params.Text); err != nil {
					return browserErrorResponse(err), nil
				}
			case "press":
				if err := page.Press(actionCtx, params.Ref, params.Selector, params.Key); err != nil {
					return browserErrorResponse(err), nil
				}
			case "scroll":
				if err := page.Scroll(actionCtx, params.Ref, params.Selector, params.Direction); err != nil {
					return browserErrorResponse(err), nil
				}
			case "wait":
				if err := page.Wait(actionCtx, params.Selector, params.Text, durationMS(params.TimeoutMS)); err != nil {
					return browserErrorResponse(err), nil
				}
			case "evaluate":
				value, err := page.Evaluate(actionCtx, params.Expression)
				if err != nil {
					return browserErrorResponse(err), nil
				}
				return fantasy.NewTextResponse(truncateText(value, 16000)), nil
			case "console":
				entries := page.Console(params.Limit)
				return fantasy.NewTextResponse(browserHeader(actionCtx, b) + "\n" + formatConsole(entries)), nil
			case "network":
				entries, body, err := page.Network(actionCtx, params.Limit, params.RequestID)
				if err != nil {
					return browserErrorResponse(err), nil
				}
				if params.RequestID != "" {
					return fantasy.NewTextResponse(truncateText(body, 16000)), nil
				}
				return fantasy.NewTextResponse(browserHeader(actionCtx, b) + "\n" + formatNetwork(entries)), nil
			case "screenshot":
				path, size, err := page.Screenshot(actionCtx, params.FullPage, params.Ref, params.Selector)
				if err != nil {
					return browserErrorResponse(err), nil
				}
				response, err := imageViewResponse(actionCtx, supportsImages, describeImage, path, "image/png", size)
				if err != nil {
					return fantasy.ToolResponse{}, err
				}
				if !supportsImages && response.Type == "text" {
					response.Content = fmt.Sprintf("Screenshot saved to %s\n%s", path, response.Content)
				}
				return response, nil
			default:
				return browserErrorResponse(browserpkg.NewInvalidAction(action)), nil
			}

			return fantasy.NewTextResponse(browserHeader(actionCtx, b) + "\nok"), nil
		},
	)
}

func browserStatus(ctx context.Context, b *browserpkg.Browser) string {
	status := b.Status(ctx)
	var builder strings.Builder
	fmt.Fprintf(&builder, "browser=%s headless=true", status.Executable)
	if status.Version != "" {
		fmt.Fprintf(&builder, " version=%s", status.Version)
	}
	builder.WriteString("\n")
	builder.WriteString(browserHeader(ctx, b))
	return builder.String()
}

func browserHeader(ctx context.Context, b *browserpkg.Browser) string {
	url, title := b.Page().Info(ctx)
	return fmt.Sprintf("page=%s url=%s title=%s", b.Page().TargetID(), url, sanitizeLine(title))
}

func formatSnapshot(entries []browserpkg.SnapshotEntry) string {
	if len(entries) == 0 {
		return "no interactive elements"
	}
	var builder strings.Builder
	for _, entry := range entries {
		fmt.Fprintf(&builder, "[ref=%d] %s %q", entry.Ref, entry.Role, sanitizeLine(entry.Name))
		if entry.Value != "" {
			fmt.Fprintf(&builder, " value=%q", sanitizeLine(entry.Value))
		}
		if entry.Href != "" {
			fmt.Fprintf(&builder, " href=%q", entry.Href)
		}
		builder.WriteByte('\n')
	}
	return truncateText(builder.String(), 12000)
}

func formatConsole(entries []browserpkg.ConsoleEntry) string {
	if len(entries) == 0 {
		return "console: no entries"
	}
	var builder strings.Builder
	for _, entry := range entries {
		fmt.Fprintf(&builder, "%s %s", entry.Level, sanitizeLine(entry.Text))
		if entry.URL != "" {
			fmt.Fprintf(&builder, " (%s:%d)", entry.URL, entry.Line)
		}
		builder.WriteByte('\n')
	}
	return truncateText(builder.String(), 16000)
}

func formatNetwork(entries []browserpkg.NetworkEntry) string {
	if len(entries) == 0 {
		return "network: no entries"
	}
	var builder strings.Builder
	for _, entry := range entries {
		fmt.Fprintf(&builder, "%s %s", entry.Method, entry.URL)
		if entry.Status != 0 {
			fmt.Fprintf(&builder, " -> %d", entry.Status)
		}
		if entry.MimeType != "" {
			fmt.Fprintf(&builder, " %s", entry.MimeType)
		}
		if entry.DurationMS > 0 {
			fmt.Fprintf(&builder, " %dms", entry.DurationMS)
		}
		if entry.Error != "" {
			fmt.Fprintf(&builder, " error=%s", sanitizeLine(entry.Error))
		}
		fmt.Fprintf(&builder, " id=%s\n", entry.ID)
	}
	return truncateText(builder.String(), 16000)
}

func browserErrorResponse(err error) fantasy.ToolResponse {
	if err == nil {
		return fantasy.NewTextErrorResponse("browser_error: internal_error")
	}
	if e, ok := browserpkg.AsError(err); ok {
		next := e.Next
		if next == "" {
			next = "retry or inspect the page"
		}
		return fantasy.NewTextErrorResponse(fmt.Sprintf("browser_error: %s: %s. Next: %s", e.Kind, e.Message, next))
	}
	return fantasy.NewTextErrorResponse(err.Error())
}

// maxActionTimeoutMS caps timeout_ms so a model typo cannot pin a tool call
// for minutes; the agent loop only cancels tools at its own 10 minute limit.
const maxActionTimeoutMS = 180000

func durationMS(ms int) time.Duration {
	if ms <= 0 {
		return 0
	}
	if ms > maxActionTimeoutMS {
		ms = maxActionTimeoutMS
	}
	return time.Duration(ms) * time.Millisecond
}

func sanitizeLine(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "\n", " "), "\r", " ")
}

func truncateText(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "\n... (truncated)"
}
