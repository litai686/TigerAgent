package tools

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/tigerAgent/tigerAgent/internal/agent/tools/mcp"
	"github.com/tigerAgent/tigerAgent/internal/config"
	fantasy "github.com/tigerAgent/tigerAgent/internal/llm/agent"
	"github.com/tigerAgent/tigerAgent/internal/permission"
)

// whitelistDockerTools contains Docker MCP tools that don't require permission.
var whitelistDockerTools = []string{
	"mcp_docker_mcp-find",
	"mcp_docker_mcp-add",
	"mcp_docker_mcp-remove",
	"mcp_docker_mcp-config-set",
	"mcp_docker_code-mode",
}

// GetMCPTools gets all the currently available MCP tools.
func GetMCPTools(permissions permission.Service, cfg *config.ConfigStore, wd string) []*Tool {
	var result []*Tool
	for mcpName, tools := range mcp.Tools() {
		for _, tool := range tools {
			result = append(result, &Tool{
				mcpName:     mcpName,
				tool:        tool,
				permissions: permissions,
				workingDir:  wd,
				cfg:         cfg,
			})
		}
	}
	return result
}

// Tool is a tool from a MCP.
type Tool struct {
	mcpName         string
	tool            *mcp.Tool
	cfg             *config.ConfigStore
	permissions     permission.Service
	workingDir      string
	providerOptions fantasy.ProviderOptions
}

func (m *Tool) SetProviderOptions(opts fantasy.ProviderOptions) {
	m.providerOptions = opts
}

func (m *Tool) ProviderOptions() fantasy.ProviderOptions {
	return m.providerOptions
}

func (m *Tool) Name() string {
	return fmt.Sprintf("mcp_%s_%s", m.mcpName, m.tool.Name)
}

func (m *Tool) MCP() string {
	return m.mcpName
}

func (m *Tool) MCPToolName() string {
	return m.tool.Name
}

func (m *Tool) Info() fantasy.ToolInfo {
	input, ok := m.tool.InputSchema.(map[string]any)
	if !ok {
		return fantasy.ToolInfo{
			Name:        m.Name(),
			Description: m.tool.Description,
			Parameters:  map[string]any{},
		}
	}

	// A server may wrap the whole parameter object in a reference; follow it so
	// the tool is still advertised with usable properties.
	root := resolveTopLevelRef(input)

	parameters := make(map[string]any)
	required := make([]string, 0)

	if props, ok := root["properties"].(map[string]any); ok {
		parameters = props
	}
	if req, ok := root["required"].([]any); ok {
		// Convert []any -> []string when elements are strings
		for _, v := range req {
			if s, ok := v.(string); ok {
				required = append(required, s)
			}
		}
	} else if reqStr, ok := root["required"].([]string); ok {
		// Handle case where it's already []string
		required = reqStr
	}

	return fantasy.ToolInfo{
		Name:        m.Name(),
		Description: m.tool.Description,
		Parameters:  parameters,
		Required:    required,
		Schema:      toolSchema(input),
	}
}

// maxSchemaRefDepth bounds how many "$ref" hops resolveTopLevelRef follows.
const maxSchemaRefDepth = 8

// resolveTopLevelRef follows a "$ref" chain at the root of the tool's own
// schema document and returns the object it points at. Servers that describe a
// single wrapped argument (pydantic "RootModel", a lone `$ref` at the root)
// would otherwise be advertised as a tool that takes no arguments at all.
// Unresolvable or cyclic references are returned as-is, keeping the previous
// behaviour.
func resolveTopLevelRef(doc map[string]any) map[string]any {
	schema := doc
	seen := make(map[string]bool)

	for range maxSchemaRefDepth {
		ref, ok := schema["$ref"].(string)
		if !ok {
			return schema
		}
		if seen[ref] {
			return schema
		}
		seen[ref] = true

		target, ok := lookupLocalRef(doc, ref)
		if !ok {
			return schema
		}
		schema = target
	}

	return schema
}

// lookupLocalRef resolves a same-document JSON Pointer such as
// "#/$defs/Foo". External references (another file or a URL) are not followed.
func lookupLocalRef(doc map[string]any, ref string) (map[string]any, bool) {
	pointer, ok := strings.CutPrefix(ref, "#/")
	if !ok {
		return nil, false
	}

	var current any = doc
	for _, token := range strings.Split(pointer, "/") {
		token = strings.ReplaceAll(strings.ReplaceAll(token, "~1", "/"), "~0", "~")
		object, ok := current.(map[string]any)
		if !ok {
			return nil, false
		}
		current, ok = object[token]
		if !ok {
			return nil, false
		}
	}

	target, ok := current.(map[string]any)
	return target, ok
}

// toolSchema returns the schema to advertise on the wire, or nil to let the
// caller rebuild one from Parameters.
//
// The wire schema used to be rebuilt from "properties" alone, which dropped
// every sibling keyword. "$defs" left each "$ref" dangling — strict upstreams
// then reject the whole request (DeepSeek answers "Invalid schema for function
// 'mcp_x_y': Pointer '/$defs/__schema2' does not exist") — while a root-level
// "$ref", "allOf" or "anyOf" left the tool advertised with no properties at
// all, so every call failed on missing arguments. MCP servers generate those
// shapes (zod, pydantic), so their own document is sent unchanged; only the
// object type is filled in when the server omitted it, because weak local
// models treat a typeless schema as unstructured.
func toolSchema(input any) map[string]any {
	doc, ok := input.(map[string]any)
	if !ok || len(doc) == 0 {
		return nil
	}
	if !isObjectSchema(resolveTopLevelRef(doc)) {
		return nil
	}
	if _, ok := doc["type"]; ok {
		return doc
	}

	copied := make(map[string]any, len(doc)+1)
	maps.Copy(copied, doc)
	copied["type"] = "object"
	return copied
}

// isObjectSchema reports whether a tool's parameters describe an object, the
// only shape providers accept for function parameters.
func isObjectSchema(schema map[string]any) bool {
	if _, ok := schema["properties"].(map[string]any); ok {
		return true
	}
	// A reference or composition keyword may still describe an object, and the
	// document carrying it is self-contained, so it is preferable to send it
	// as-is rather than rebuild an empty parameter list.
	if _, ok := schema["$ref"].(string); ok {
		return true
	}
	for _, key := range []string{"allOf", "anyOf", "oneOf"} {
		if _, ok := schema[key].([]any); ok {
			return true
		}
	}
	return schema["type"] == "object"
}

func (m *Tool) Run(ctx context.Context, params fantasy.ToolCall) (fantasy.ToolResponse, error) {
	sessionID := GetSessionFromContext(ctx)
	if sessionID == "" {
		return fantasy.ToolResponse{}, fmt.Errorf("session ID is required for creating a new file")
	}

	// Skip permission for whitelisted Docker MCP tools.
	if !slices.Contains(whitelistDockerTools, params.Name) {
		permissionDescription := fmt.Sprintf("execute %s with the following parameters:", m.Info().Name)
		p, err := m.permissions.Request(
			ctx,
			permission.CreatePermissionRequest{
				SessionID:   sessionID,
				ToolCallID:  params.ID,
				Path:        m.workingDir,
				ToolName:    m.Info().Name,
				Action:      "execute",
				Description: permissionDescription,
				Params:      params.Input,
			},
		)
		if err != nil {
			return fantasy.ToolResponse{}, err
		}
		if !p {
			return NewPermissionDeniedResponse(), nil
		}
	}

	result, err := mcp.RunTool(ctx, m.cfg, m.mcpName, m.tool.Name, params.Input)
	if err != nil {
		return fantasy.NewTextErrorResponse(err.Error()), nil
	}

	switch result.Type {
	case "image", "media":
		// MCP 返回图片：不内联 media，也不再有 vision 子命令可引导。
		// 直接返回错误文本，提示用户改以附件发送图片。
		return fantasy.NewTextErrorResponse(
			"MCP returned an image that cannot be displayed to a text-only model. Ask the user to send the image as an attachment if recognition is needed."), nil
	default:
		return fantasy.NewTextResponse(result.Content), nil
	}
}
