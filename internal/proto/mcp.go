package proto

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

type MCPState int

const (
	MCPStateDisabled MCPState = iota
	MCPStateStarting
	MCPStateConnected
	MCPStateError
)

func (s MCPState) MarshalText() ([]byte, error) {
	return []byte(s.String()), nil
}

func (s *MCPState) UnmarshalText(data []byte) error {
	switch string(data) {
	case "disabled":
		*s = MCPStateDisabled
	case "starting":
		*s = MCPStateStarting
	case "connected":
		*s = MCPStateConnected
	case "error":
		*s = MCPStateError
	default:
		return fmt.Errorf("unknown mcp state: %s", data)
	}
	return nil
}

func (s MCPState) String() string {
	switch s {
	case MCPStateDisabled:
		return "disabled"
	case MCPStateStarting:
		return "starting"
	case MCPStateConnected:
		return "connected"
	case MCPStateError:
		return "error"
	default:
		return "unknown"
	}
}

type MCPEventType string

const (
	MCPEventStateChanged         MCPEventType = "state_changed"
	MCPEventToolsListChanged     MCPEventType = "tools_list_changed"
	MCPEventPromptsListChanged   MCPEventType = "prompts_list_changed"
	MCPEventResourcesListChanged MCPEventType = "resources_list_changed"
)

func (t MCPEventType) MarshalText() ([]byte, error) {
	return []byte(t), nil
}

func (t *MCPEventType) UnmarshalText(data []byte) error {
	*t = MCPEventType(data)
	return nil
}

type MCPEvent struct {
	Type          MCPEventType `json:"type"`
	Name          string       `json:"name"`
	State         MCPState     `json:"state"`
	Error         error        `json:"error,omitempty"`
	ToolCount     int          `json:"tool_count,omitempty"`
	PromptCount   int          `json:"prompt_count,omitempty"`
	ResourceCount int          `json:"resource_count,omitempty"`
}

func (e MCPEvent) MarshalJSON() ([]byte, error) {
	type Alias MCPEvent
	return json.Marshal(&struct {
		Error string `json:"error,omitempty"`
		Alias
	}{
		Error: func() string {
			if e.Error != nil {
				return e.Error.Error()
			}
			return ""
		}(),
		Alias: Alias(e),
	})
}

func (e *MCPEvent) UnmarshalJSON(data []byte) error {
	type Alias MCPEvent
	aux := &struct {
		Error string `json:"error,omitempty"`
		Alias
	}{
		Alias: Alias(*e),
	}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	*e = MCPEvent(aux.Alias)
	if aux.Error != "" {
		e.Error = errors.New(aux.Error)
	}
	return nil
}

type MCPClientInfo struct {
	Name          string    `json:"name"`
	State         MCPState  `json:"state"`
	Error         error     `json:"error,omitempty"`
	ToolCount     int       `json:"tool_count,omitempty"`
	PromptCount   int       `json:"prompt_count,omitempty"`
	ResourceCount int       `json:"resource_count,omitempty"`
	ConnectedAt   time.Time `json:"connected_at"`
}

func (i MCPClientInfo) MarshalJSON() ([]byte, error) {
	type Alias MCPClientInfo
	return json.Marshal(&struct {
		Error string `json:"error,omitempty"`
		Alias
	}{
		Error: func() string {
			if i.Error != nil {
				return i.Error.Error()
			}
			return ""
		}(),
		Alias: Alias(i),
	})
}

func (i *MCPClientInfo) UnmarshalJSON(data []byte) error {
	type Alias MCPClientInfo
	aux := &struct {
		Error string `json:"error,omitempty"`
		Alias
	}{
		Alias: Alias(*i),
	}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	*i = MCPClientInfo(aux.Alias)
	if aux.Error != "" {
		i.Error = errors.New(aux.Error)
	}
	return nil
}
