package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	fantasy "github.com/tigerAgent/tigerAgent/internal/llm/agent"
)

func TestToolSchemaWireFormat(t *testing.T) {
	tool := fantasy.NewAgentTool(
		"view",
		"reads a file from disk",
		func(ctx context.Context, params struct {
			FilePath string `json:"file_path" description:"path to the file"`
			Limit    int    `json:"limit" description:"max lines to read"`
		}, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
			return fantasy.NewTextResponse(""), nil
		},
	)

	tools := buildLLMTools([]fantasy.AgentTool{tool})
	if len(tools) != 1 {
		t.Fatalf("expected 1 tool, got %d", len(tools))
	}

	var parsed map[string]any
	if err := json.Unmarshal(tools[0].InputSchema, &parsed); err != nil {
		t.Fatalf("invalid wire schema JSON: %v", err)
	}

	if parsed["type"] != "object" {
		t.Errorf("wire schema missing type:object, got %v", parsed["type"])
	}

	props, ok := parsed["properties"].(map[string]any)
	if !ok {
		t.Fatalf("wire schema missing properties map: %v", parsed["properties"])
	}
	if _, ok := props["file_path"]; !ok {
		t.Errorf("wire schema missing file_path property: %v", props)
	}
	if _, ok := props["limit"]; !ok {
		t.Errorf("wire schema missing limit property: %v", props)
	}

	req, ok := parsed["required"].([]any)
	if !ok || len(req) == 0 {
		t.Fatalf("wire schema missing required array: %v", parsed["required"])
	}
	hasFilePath := false
	for _, r := range req {
		if r == "file_path" {
			hasFilePath = true
		}
	}
	if !hasFilePath {
		t.Errorf("file_path not listed in required: %v", req)
	}

	t.Logf("wire parameters: %s", string(tools[0].InputSchema))
}

type stubTool struct {
	info fantasy.ToolInfo
	opts fantasy.ProviderOptions
}

func (s *stubTool) Info() fantasy.ToolInfo { return s.info }

func (s *stubTool) Run(context.Context, fantasy.ToolCall) (fantasy.ToolResponse, error) {
	return fantasy.NewTextResponse(""), nil
}

func (s *stubTool) ProviderOptions() fantasy.ProviderOptions { return s.opts }

func (s *stubTool) SetProviderOptions(opts fantasy.ProviderOptions) { s.opts = opts }

func TestToolSchemaWireKeepsProvidedSchema(t *testing.T) {
	schema := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"root": map[string]any{"$ref": "#/$defs/__schema2"},
		},
		"required": []any{"root"},
		"$defs": map[string]any{
			"__schema2": map[string]any{"type": "object"},
		},
	}
	tool := &stubTool{info: fantasy.ToolInfo{
		Name:        "mcp_rea_address_name",
		Description: "describes an address",
		Parameters: map[string]any{
			"root": map[string]any{"$ref": "#/$defs/__schema2"},
		},
		Required: []string{"root"},
		Schema:   schema,
	}}

	tools := buildLLMTools([]fantasy.AgentTool{tool})

	var parsed map[string]any
	if err := json.Unmarshal(tools[0].InputSchema, &parsed); err != nil {
		t.Fatalf("invalid wire schema JSON: %v", err)
	}

	defs, ok := parsed["$defs"].(map[string]any)
	if !ok {
		t.Fatalf("wire schema lost $defs: %s", string(tools[0].InputSchema))
	}
	if _, ok := defs["__schema2"]; !ok {
		t.Errorf("wire schema lost definition __schema2: %v", defs)
	}

	props, ok := parsed["properties"].(map[string]any)
	if !ok {
		t.Fatalf("wire schema lost properties: %v", parsed["properties"])
	}
	if _, ok := props["root"]; !ok {
		t.Errorf("wire schema lost the referencing property: %v", props)
	}
	if parsed["type"] != "object" {
		t.Errorf("wire schema missing type:object, got %v", parsed["type"])
	}
	if value, ok := parsed["additionalProperties"]; !ok || value != false {
		t.Errorf("wire schema lost additionalProperties: %v", parsed["additionalProperties"])
	}
}

func TestToolSchemaWireOmitsDefinitionsWhenUnset(t *testing.T) {
	tool := &stubTool{info: fantasy.ToolInfo{
		Name:        "view",
		Description: "reads a file from disk",
		Parameters: map[string]any{
			"file_path": map[string]any{"type": "string"},
		},
		Required: []string{"file_path"},
	}}

	tools := buildLLMTools([]fantasy.AgentTool{tool})

	if strings.Contains(string(tools[0].InputSchema), "$defs") {
		t.Errorf("unexpected definitions on the wire: %s", string(tools[0].InputSchema))
	}
}
