package tools

import (
	"fmt"
	"testing"

	"github.com/tigerAgent/tigerAgent/internal/agent/tools/mcp"
)

// recursiveToolSchema mirrors the shape emitted for a recursive input type by
// schema generators such as zod or pydantic: the properties reference a shared
// definition that lives outside them.
func recursiveToolSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"root": map[string]any{"$ref": "#/$defs/__schema2"},
		},
		"required": []any{"root"},
		"$defs": map[string]any{
			"__schema2": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"child": map[string]any{"$ref": "#/$defs/__schema2"},
					"label": map[string]any{"type": "string"},
				},
			},
		},
	}
}

func newMCPTool(name string, schema any) *Tool {
	return &Tool{
		mcpName: "rea",
		tool: &mcp.Tool{
			Name:        name,
			Description: "describes " + name,
			InputSchema: schema,
		},
	}
}

// TestMCPToolInfoKeepsSchemaDefinitions locks the fix for MCP tools whose
// parameters reference shared definitions: the server's own document must reach
// the wire, otherwise the reference dangles and strict upstreams reject the
// whole request ("Invalid schema for function ...: Pointer
// '/$defs/__schema2' does not exist").
func TestMCPToolInfoKeepsSchemaDefinitions(t *testing.T) {
	info := newMCPTool("address_name", recursiveToolSchema()).Info()

	if info.Name != "mcp_rea_address_name" {
		t.Errorf("unexpected tool name %q", info.Name)
	}
	if len(info.Required) != 1 || info.Required[0] != "root" {
		t.Errorf("unexpected required list %v", info.Required)
	}
	if _, ok := info.Parameters["root"]; !ok {
		t.Errorf("properties lost root: %v", info.Parameters)
	}

	defs, ok := info.Schema["$defs"].(map[string]any)
	if !ok {
		t.Fatalf("schema advertised without its shared definitions: %v", info.Schema)
	}
	if _, ok := defs["__schema2"]; !ok {
		t.Errorf("definition __schema2 missing: %v", defs)
	}

	assertRefsResolvable(t, info.Schema)
}

// TestMCPToolInfoKeepsDraft07Definitions covers servers that still emit the
// draft-07 keyword.
func TestMCPToolInfoKeepsDraft07Definitions(t *testing.T) {
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"root": map[string]any{"$ref": "#/definitions/Node"},
		},
		"definitions": map[string]any{
			"Node": map[string]any{"type": "object"},
		},
	}

	info := newMCPTool("address_name", schema).Info()

	if _, ok := info.Schema["definitions"].(map[string]any); !ok {
		t.Fatalf("draft-07 definitions dropped: %v", info.Schema)
	}
	assertRefsResolvable(t, info.Schema)
}

// TestMCPToolInfoResolvesRootRef covers schemas that wrap the whole parameter
// object in a single reference: the reference itself travels and the properties
// are read through it.
func TestMCPToolInfoResolvesRootRef(t *testing.T) {
	schema := map[string]any{
		"$ref": "#/$defs/Wrapper",
		"$defs": map[string]any{
			"Wrapper": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"name": map[string]any{"$ref": "#/$defs/Wrapper"},
				},
				"required": []any{"name"},
			},
		},
	}

	info := newMCPTool("address_name", schema).Info()

	if ref, _ := info.Schema["$ref"].(string); ref != "#/$defs/Wrapper" {
		t.Fatalf("advertised schema lost its root reference: %v", info.Schema)
	}
	if _, ok := info.Parameters["name"]; !ok {
		t.Fatalf("root $ref not followed: %v", info.Parameters)
	}
	if len(info.Required) != 1 || info.Required[0] != "name" {
		t.Errorf("unexpected required list %v", info.Required)
	}
	assertRefsResolvable(t, info.Schema)
}

// TestMCPToolInfoKeepsRootComposition covers servers whose parameter object is
// expressed through a composition keyword instead of "properties" (pydantic
// "RootModel[Union[...]]", zod ".and()" / "union"). Rebuilding such a schema
// used to advertise a tool that takes no arguments at all.
func TestMCPToolInfoKeepsRootComposition(t *testing.T) {
	schemas := map[string]map[string]any{
		"allOf": {
			"allOf": []any{
				map[string]any{
					"type":       "object",
					"properties": map[string]any{"street": map[string]any{"type": "string"}},
				},
				map[string]any{
					"type":       "object",
					"properties": map[string]any{"city": map[string]any{"type": "string"}},
				},
			},
		},
		"anyOf": {
			"anyOf": []any{
				map[string]any{"$ref": "#/$defs/Street"},
				map[string]any{"$ref": "#/$defs/City"},
			},
			"$defs": map[string]any{
				"Street": map[string]any{"type": "object", "properties": map[string]any{"street": map[string]any{"type": "string"}}},
				"City":   map[string]any{"type": "object", "properties": map[string]any{"city": map[string]any{"type": "string"}}},
			},
		},
	}

	for name, schema := range schemas {
		info := newMCPTool("address_name", schema).Info()

		if len(info.Schema) == 0 {
			t.Fatalf("%s: advertised schema is empty", name)
		}
		if _, ok := info.Schema[name]; !ok {
			t.Errorf("%s: composition keyword lost: %v", name, info.Schema)
		}
		assertRefsResolvable(t, info.Schema)
	}
}

// TestMCPToolInfoAddsObjectType covers servers that leave the type out: weak
// local models treat a typeless schema as unstructured, so the object type is
// filled in — without touching the schema the server owns.
func TestMCPToolInfoAddsObjectType(t *testing.T) {
	schema := map[string]any{
		"properties": map[string]any{"street": map[string]any{"type": "string"}},
	}

	info := newMCPTool("address_name", schema).Info()

	if info.Schema["type"] != "object" {
		t.Errorf("object type not filled in: %v", info.Schema)
	}
	if _, ok := schema["type"]; ok {
		t.Errorf("the server's own schema was mutated: %v", schema)
	}
}

// TestMCPToolInfoIgnoresUnusableSchemas keeps the fallback path for servers
// that do not send a JSON object schema.
func TestMCPToolInfoIgnoresUnusableSchemas(t *testing.T) {
	for name, schema := range map[string]any{
		"nil":     nil,
		"string":  "not a schema",
		"array":   map[string]any{"type": "array"},
		"scalar":  map[string]any{"type": "string"},
		"no type": map[string]any{},
	} {
		info := newMCPTool("address_name", schema).Info()

		if len(info.Schema) != 0 {
			t.Errorf("%s: expected no advertised schema, got %v", name, info.Schema)
		}
		if len(info.Parameters) != 0 {
			t.Errorf("%s: expected no parameters, got %v", name, info.Parameters)
		}
	}
}

// TestMCPToolInfoSurvivesCyclicRootRef guards against a runaway loop when a
// schema references itself at the root.
func TestMCPToolInfoSurvivesCyclicRootRef(t *testing.T) {
	schema := map[string]any{
		"$ref": "#/$defs/Loop",
		"$defs": map[string]any{
			"Loop": map[string]any{"$ref": "#/$defs/Loop"},
		},
	}

	info := newMCPTool("address_name", schema).Info()

	if len(info.Parameters) != 0 {
		t.Errorf("expected no parameters, got %v", info.Parameters)
	}
	assertRefsResolvable(t, info.Schema)
}

// assertRefsResolvable fails when any local reference inside the advertised
// schema cannot be resolved there — which is what strict upstreams require.
func assertRefsResolvable(t *testing.T, schema map[string]any) {
	t.Helper()

	var walk func(node any, path string)
	walk = func(node any, path string) {
		switch value := node.(type) {
		case map[string]any:
			if ref, ok := value["$ref"].(string); ok {
				if _, ok := lookupLocalRef(schema, ref); !ok {
					t.Errorf("dangling $ref %q at %s", ref, path)
				}
			}
			for key, child := range value {
				walk(child, path+"/"+key)
			}
		case []any:
			for i, child := range value {
				walk(child, fmt.Sprintf("%s/%d", path, i))
			}
		}
	}
	walk(schema, "#")
}
