package agent

import (
	"context"
	"encoding/json"
	"testing"

	fantasy "github.com/charmbracelet/crush/internal/llm/agent"
)

// TestToolSchemaWireFormat verifies that tool definitions sent to the model
// use the standard OpenAI shape {"type":"object","properties":{...},
// "required":[...]}. Without "required", weak local models emit empty
// arguments, surfacing as "file_path is required" / "missing command" /
// "prompt is required".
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
