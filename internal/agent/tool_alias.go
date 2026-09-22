package agent

import (
	"encoding/json"
	"strconv"
	"strings"

	"github.com/admAgent/admAgent/internal/agent/tools"
	fantasy "github.com/admAgent/admAgent/internal/llm/agent"
)

// toolAliases maps tool names models habitually emit onto the admAgent tool that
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
// therefore stays restricted — plan mode drops edit/write, and no alias can
// reach them because their canonical names are absent too.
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

// aliasNumericArgs lists the argument keys models routinely stringify when they
// write "read"-style calls ("offset": "117", "limit": "80"). The canonical tools
// decode those fields into strict ints, so an aliased call would otherwise fail
// on a purely cosmetic difference in spelling.
var aliasNumericArgs = map[string]bool{
	"offset": true,
	"limit":  true,
}

// normalizeToolAliasKey folds the spelling differences models introduce in a
// tool name so the lookup is insensitive to case, separators and whitespace.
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

// findToolByName returns the catalogue entry with this exact name, or nil.
func findToolByName(agentTools []fantasy.AgentTool, name string) fantasy.AgentTool {
	for _, t := range agentTools {
		if t.Info().Name == name {
			return t
		}
	}
	return nil
}

// resolveToolAlias maps a name the model emitted onto the canonical tool it
// clearly meant. It returns nil when the name is already a real catalogue entry
// (aliases never shadow a tool), when it is not a known alias, or when the
// canonical target is missing from this session's catalogue.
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

// normalizeAliasedInput rewrites stringified numbers in aliasNumericArgs back
// into JSON numbers so the canonical tool's strict decoder accepts the payload.
// Input that needs no rewriting is returned untouched.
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
