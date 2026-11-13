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
	agentCfg, ok := c.cfg.Config().Agents[config.AgentTask]
	if !ok {
		return nil, errors.New("task agent not configured")
	}
	prompt, err := taskPrompt(prompt.WithWorkingDir(c.cfg.WorkingDir()))
	if err != nil {
		return nil, err
	}

	agent, err := c.buildAgent(ctx, prompt, agentCfg, true)
	if err != nil {
		return nil, err
	}
	return fantasy.NewParallelAgentTool(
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
	), nil
}
