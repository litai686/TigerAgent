package agent

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"strings"
	"text/template"

	fantasy "github.com/tigerAgent/tigerAgent/internal/llm/agent"

	"github.com/tigerAgent/tigerAgent/internal/agent/prompt"
	"github.com/tigerAgent/tigerAgent/internal/agent/tools"
	"github.com/tigerAgent/tigerAgent/internal/config"
)

//go:embed templates/agent_tool.md
var agentToolDescriptionTmpl []byte

var agentToolDescriptionTpl = template.Must(
	template.New("agentToolDescription").
		Parse(string(agentToolDescriptionTmpl)),
)

type agentToolDescriptionData struct {
	Tools string
}

// renderAgentToolDescription renders the sub-agent tool description with the
// tool set the Task agent actually has configured. Rendering the list keeps
// the description from drifting when allowed tools change.
func renderAgentToolDescription(allowed []string) string {
	var out bytes.Buffer
	if err := agentToolDescriptionTpl.Execute(&out, agentToolDescriptionData{
		Tools: strings.Join(allowed, ", "),
	}); err != nil {
		panic("failed to execute agent tool description template: " + err.Error())
	}
	return out.String()
}

type AgentParams struct {
	Prompt string `json:"prompt" description:"The task for the agent to perform"`
}

const (
	AgentToolName = "agent"
)

func (c *coordinator) agentTool(ctx context.Context) (fantasy.AgentTool, error) {
	// Sample the config revision once, before building anything: the stamp
	// recorded below must describe the config this tool was actually built
	// from. Reading it after the build would let a config change landing
	// mid-build be stamped onto a tool built from the previous config, and the
	// cache would then serve that stale sub-agent until the next change.
	rev := c.cfg.Revision()

	// Reuse the task sub-agent across buildTools calls until the config
	// changes. buildTools runs at construction (readyWg) and again on every
	// UpdateModels (每轮开始), and building the task agent opens a rail3.db
	// handle plus its context manager each time — measured at ~50ms warm and
	// >1s on a cold cache, which used to be paid before every turn.
	if cached, ok := c.cachedTaskTool(rev); ok {
		return cached, nil
	}

	agentCfg, ok := c.cfg.Config().Agents[config.AgentTask]
	if !ok {
		return nil, errors.New("task agent not configured")
	}
	prompt, err := taskPrompt(prompt.WithWorkingDir(c.cfg.WorkingDir()), prompt.WithSkillSnapshot(c.activeSkills))
	if err != nil {
		return nil, err
	}

	agent, err := c.buildAgent(ctx, prompt, agentCfg, true)
	if err != nil {
		return nil, err
	}
	tool := fantasy.NewParallelAgentTool(
		AgentToolName,
		renderAgentToolDescription(agentCfg.AllowedTools),
		func(ctx context.Context, params AgentParams, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
			if params.Prompt == "" {
				return fantasy.NewTextErrorResponse("prompt is required"), nil
			}

			sessionID := tools.GetSessionFromContext(ctx)
			if sessionID == "" {
				return fantasy.ToolResponse{}, errors.New("session id missing from context")
			}

			agentMessageID := tools.GetMessageFromContext(ctx)
			if agentMessageID == "" {
				return fantasy.ToolResponse{}, errors.New("agent message id missing from context")
			}

			return c.runSubAgent(ctx, subAgentParams{
				Agent:          agent,
				SessionID:      sessionID,
				AgentMessageID: agentMessageID,
				ToolCallID:     call.ID,
				Prompt:         params.Prompt,
				SessionTitle:   "New Agent Session",
			})
		},
	)
	c.storeTaskTool(tool, rev)
	return tool, nil
}

// cachedTaskTool returns the cached task sub-agent tool when it was built from
// the given config revision.
func (c *coordinator) cachedTaskTool(rev uint64) (fantasy.AgentTool, bool) {
	c.taskToolMu.Lock()
	defer c.taskToolMu.Unlock()
	if c.taskToolBuilt && c.taskToolRev == rev && c.taskTool != nil {
		return c.taskTool, true
	}
	return nil, false
}

// storeTaskTool caches the tool together with the config revision it was built
// from (sampled before the build started).
func (c *coordinator) storeTaskTool(tool fantasy.AgentTool, rev uint64) {
	c.taskToolMu.Lock()
	defer c.taskToolMu.Unlock()
	c.taskTool = tool
	c.taskToolRev = rev
	c.taskToolBuilt = true
}
