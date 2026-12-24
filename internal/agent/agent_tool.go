package agent

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"strings"
	"sync"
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
	rev := c.cfg.Revision()

	if cached, ok := c.cachedTaskTool(rev); ok {
		return cached, nil
	}

	c.taskToolBuildMu.Lock()
	defer c.taskToolBuildMu.Unlock()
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
	state := &taskToolAgent{agent: agent}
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

			current, err := c.acquireTaskAgent(ctx)
			if err != nil {
				return fantasy.NewTextErrorResponse(err.Error()), nil
			}
			defer current.end()

			return c.runSubAgent(ctx, subAgentParams{
				Agent:          current.agent,
				SessionID:      sessionID,
				AgentMessageID: agentMessageID,
				ToolCallID:     call.ID,
				Prompt:         params.Prompt,
				SessionTitle:   "New Agent Session",
			})
		},
	)
	c.releaseAgent(c.storeTaskTool(tool, rev, state))
	return tool, nil
}

func (c *coordinator) acquireTaskAgent(ctx context.Context) (*taskToolAgent, error) {
	for attempt := 0; attempt < 3; attempt++ {
		if c.cfg == nil {
			return nil, errors.New("task agent not configured")
		}
		rev := c.cfg.Revision()
		c.taskToolMu.Lock()
		state := c.taskAgent
		built := c.taskToolBuilt && c.taskToolRev == rev && state != nil
		c.taskToolMu.Unlock()
		if !built {
			if _, err := c.agentTool(ctx); err != nil {
				return nil, err
			}
			continue
		}
		if state.begin() {
			return state, nil
		}
	}
	return nil, errors.New("task agent is unavailable after a configuration change")
}

type taskToolAgent struct {
	agent   SessionAgent
	mu      sync.Mutex
	live    int
	retired bool
}

func (t *taskToolAgent) begin() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.retired {
		return false
	}
	t.live++
	return true
}

func (t *taskToolAgent) end() {
	t.mu.Lock()
	t.live--
	t.mu.Unlock()
}

func (t *taskToolAgent) retire() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.retired = true
	return t.live == 0
}

func (c *coordinator) cachedTaskTool(rev uint64) (fantasy.AgentTool, bool) {
	c.taskToolMu.Lock()
	defer c.taskToolMu.Unlock()
	if c.taskToolBuilt && c.taskToolRev == rev && c.taskTool != nil {
		return c.taskTool, true
	}
	return nil, false
}

func (c *coordinator) storeTaskTool(tool fantasy.AgentTool, rev uint64, agent *taskToolAgent) (previous *taskToolAgent) {
	c.taskToolMu.Lock()
	previous = c.taskAgent
	c.taskTool = tool
	c.taskAgent = agent
	c.taskToolRev = rev
	c.taskToolBuilt = true
	c.taskToolMu.Unlock()
	return previous
}

func (c *coordinator) releaseAgent(state *taskToolAgent) {
	if state == nil || state.agent == nil {
		return
	}
	if !state.retire() {
		return
	}
	c.builtAgentsMu.Lock()
	for i, a := range c.builtAgents {
		if a == state.agent {
			c.builtAgents = append(c.builtAgents[:i], c.builtAgents[i+1:]...)
			break
		}
	}
	c.builtAgentsMu.Unlock()
	state.agent.Close()
}
