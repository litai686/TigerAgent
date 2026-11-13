package config

// allToolNames is the catalogue of built-in tools the coder agent is allowed
// to use by default. options.disabled_tools removes entries from this list;
// nothing can add to it.
func allToolNames() []string {
	return []string{
		"agent",
		"bash",
		"tigerAgent_info",
		"tigerAgent_logs",
		"job_output",
		"job_kill",
		"download",
		"edit",
		"multiedit",
		"lsp_diagnostics",
		"lsp_references",
		"lsp_restart",
		"lsp_symbols",
		"lsp_definition",
		"lsp_call_hierarchy",
		"fetch",
		"web_search",
		"agentic_fetch",
		"glob",
		"grep",
		"ls",
		"sourcegraph",
		"todos",
		"view",
		"write",
		"list_mcp_resources",
		"read_mcp_resource",
	}
}
