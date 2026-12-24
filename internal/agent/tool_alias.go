package agent

import (
	"encoding/json"
	"strconv"
	"strings"

	"github.com/tigerAgent/tigerAgent/internal/agent/tools"
	fantasy "github.com/tigerAgent/tigerAgent/internal/llm/agent"
)

// toolAliases maps tool names models habitually emit onto the tigerAgent tool that
// does the same job. The catalogue is sent as native function schemas with every
// request, but models trained on other harnesses keep guessing their names
// anyway — Claude Code's "Read", Cline/Continue's "read_file", plain
// "shell"/"exec" wrappers — and each guess used to burn a whole step on a
// "Tool not found" round trip before the model could self-correct.
//
// Keys are normalized (see normalizeToolAliasKey), so "read_file", "ReadFile"
// and "read-file" all hit the same entry. Values are canonical tool names.
//
// Resolution stays conservative: an alias only applies when the emitted name is
// NOT in the catalogue and its canonical target IS. A restricted catalogue
// therefore stays restricted — no alias can reach a tool whose canonical
// name is absent from it.
var toolAliases = map[string]string{
	"read":        tools.ViewToolName,
	"readfile":    tools.ViewToolName,
	"readfiles":   tools.ViewToolName,
	"openfile":    tools.ViewToolName,
	"viewfile":    tools.ViewToolName,
	"showfile":    tools.ViewToolName,
	"shell":       tools.BashToolName,
	"sh":          tools.BashToolName,
	"exec":        tools.BashToolName,
	"runcommand":  tools.BashToolName,
	"executecmd":  tools.BashToolName,
	"executebash": tools.BashToolName,
}

var aliasNumericArgs = map[string]bool{
	"offset": true,
	"limit":  true,
}

func normalizeToolAliasKey(name string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(name)) {
		switch r {
		case '_', '-', ' ', '.', '/', ':':
			continue
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func findToolByName(agentTools []fantasy.AgentTool, name string) fantasy.AgentTool {
	for _, t := range agentTools {
		if t.Info().Name == name {
			return t
		}
	}
	return nil
}

func resolveToolAlias(agentTools []fantasy.AgentTool, name string) (fantasy.AgentTool, string) {
	if findToolByName(agentTools, name) != nil {
		return nil, ""
	}
	canonical, ok := toolAliases[normalizeToolAliasKey(name)]
	if !ok {
		return nil, ""
	}
	tool := findToolByName(agentTools, canonical)
	if tool == nil {
		return nil, ""
	}
	return tool, canonical
}

func normalizeAliasedInput(input string) string {
	var args map[string]json.RawMessage
	if err := json.Unmarshal([]byte(input), &args); err != nil || len(args) == 0 {
		return input
	}
	changed := false
	for key, raw := range args {
		if !aliasNumericArgs[strings.ToLower(key)] {
			continue
		}
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			continue
		}
		n, err := strconv.Atoi(strings.TrimSpace(s))
		if err != nil {
			continue
		}
		args[key] = json.RawMessage(strconv.Itoa(n))
		changed = true
	}
	if !changed {
		return input
	}
	out, err := json.Marshal(args)
	if err != nil {
		return input
	}
	return string(out)
}
