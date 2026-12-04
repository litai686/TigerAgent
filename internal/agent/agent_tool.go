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

	// Serialize the build: two turns can miss the revision cache together.
	// Without the lock both would build a sub-agent and the later one would
	// retire the earlier, which a concurrent run may already be using.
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

			if !state.begin() {
				return fantasy.NewTextErrorResponse("the task agent was rebuilt after a configuration change; retry this call"), nil
			}
			defer state.end()

			return c.runSubAgent(ctx, subAgentParams{
				Agent:          state.agent,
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

// taskToolAgent ties the cached task tool to the agent serving it. A rebuild
// retires the pair instead of closing the store underneath a call that is
// already running. The live counter covers the window between entering the
// tool callback and the sub-agent registering itself busy inside Run, where
// IsBusy alone is still false.
type taskToolAgent struct {
	agent   SessionAgent
	mu      sync.Mutex
	live    int
	retired bool
}

// begin reserves the agent for one tool invocation; false means the agent was
// retired and the call must not start.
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

// retire marks the pair unusable for new calls and reports whether it can be
// closed now (no invocation in flight, none can start afterwards).
func (t *taskToolAgent) retire() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.retired = true
	return t.live == 0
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
// from (sampled before the build started) and the agent backing it. The
// previously cached pair is returned so the caller can retire it: keeping
// every revision's sub-agent alive until the workspace closes accumulated one
// Rail 3 store handle and agent state per config change.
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

// releaseAgent retires a replaced sub-agent and closes it when no tool call is
// running on it. A busy agent keeps its rail3.db handle and is closed at
// workspace teardown instead of cutting off archive writes mid-run. Called
// with nil when there was no previous agent.
func (c *coordinator) releaseAgent(state *taskToolAgent) {
	if state == nil || state.agent == nil {
		return
	}
	if !state.retire() {
		// An invocation is still in flight and needs the store; the agent
		// stays registered in builtAgents for teardown.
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
	// Close is idempotent: when the coordinator already drained builtAgents
	// it closed this agent then, and closing again is a no-op for the store.
	state.agent.Close()
}
