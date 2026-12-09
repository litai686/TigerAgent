package backend

import (
	"fmt"
	"strings"
)

// configKeyAllowed is the write whitelist for configuration keys reachable
// through the HTTP API (POST /v1/workspaces/{id}/config/set|remove and
// POST /v1/settings).
//
// The endpoint used to accept any JSON path, which let any paired device
// write hooks.* (arbitrary shell execution on the server), data_directory
// (redirect the data dir) or options.context_paths (make the agent read
// arbitrary files). Only the keys the desktop legitimately manages are
// listed here; everything else is rejected, not ignored.
func configKeyAllowed(key string) bool {
	key = strings.TrimSpace(key)
	if key == "" {
		return false
	}
	parts := strings.Split(key, ".")
	switch parts[0] {
	case "agent_proxy":
		if len(parts) == 1 {
			return true
		}
		return len(parts) == 2 && (parts[1] == "enabled" || parts[1] == "url")
	case "agent_vision_model":
		if len(parts) == 1 {
			return true
		}
		return len(parts) == 2 && (parts[1] == "provider" || parts[1] == "model")
	case "work_directories":
		return len(parts) == 1
	case "browser":
		// Whole browser tool config (POST /v1/settings writes it as one object).
		return len(parts) == 1
	case "recent_models":
		// 仅由删除 provider 时的清理逻辑写入，桌面端不直接编辑。
		return len(parts) == 1
	case "providers":
		if len(parts) < 2 {
			return false
		}
		if len(parts) == 2 {
			// Whole provider object (desktop add/update path).
			return true
		}
		if len(parts) != 3 {
			return false
		}
		switch parts[2] {
		case "name", "base_url", "type", "api_key", "models", "disable",
			"discover_models", "extra_headers", "system_prompt_prefix",
			"provider_options", "default_small_model", "default_large_model",
			"flat_rate":
			return true
		}
		return false
	case "mcp":
		if len(parts) == 2 {
			return true
		}
		return len(parts) == 3 && parts[2] == "disabled"
	case "options":
		if len(parts) != 2 {
			return false
		}
		switch parts[1] {
		case "bash_allow_all", "project_memory_sync", "disabled_skills":
			return true
		}
		return false
	}
	return false
}

// ensureConfigKeyAllowed wraps the whitelist check so the message names the
// offending key (clients surface it verbatim).
func ensureConfigKeyAllowed(key string) error {
	if configKeyAllowed(key) {
		return nil
	}
	return fmt.Errorf("%w: %s", ErrConfigKeyNotAllowed, key)
}
