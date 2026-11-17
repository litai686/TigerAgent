package tools

import (
	"cmp"
	"context"
	_ "embed"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/tigerAgent/tigerAgent/internal/agent/tools/mcp"
	"github.com/tigerAgent/tigerAgent/internal/config"
	"github.com/tigerAgent/tigerAgent/internal/filepathext"
	fantasy "github.com/tigerAgent/tigerAgent/internal/llm/agent"
	"github.com/tigerAgent/tigerAgent/internal/permission"
)

type ListMCPResourcesParams struct {
	MCPName string `json:"mcp_name,omitempty" description:"The MCP server name; omit it to list resources from every enabled server"`
}

type ListMCPResourcesPermissionsParams struct {
	MCPName string `json:"mcp_name"`
}

const ListMCPResourcesToolName = "list_mcp_resources"

//go:embed list_mcp_resources.md
var listMCPResourcesDescription string

// placeholderMCPNames are the values models pass for mcp_name when they never
// learned a real server name. They must be rejected before the MCP layer, which
// would otherwise answer with a generic "not found" the model cannot act on.
var placeholderMCPNames = []string{"none", "null", "nil", "n/a", "na", "unknown"}

const placeholderMCPNameError = "mcp_name must be a real MCP server name; omit mcp_name to list resources from every enabled server"

func mcpPlaceholderName(name string) bool {
	return slices.Contains(placeholderMCPNames, strings.ToLower(strings.TrimSpace(name)))
}

func NewListMCPResourcesTool(cfg *config.ConfigStore, permissions permission.Service) fantasy.AgentTool {
	return fantasy.NewParallelAgentTool(
		ListMCPResourcesToolName,
		listMCPResourcesDescription,
		func(ctx context.Context, params ListMCPResourcesParams, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
			params.MCPName = strings.TrimSpace(params.MCPName)

			// An omitted name means "every enabled server": the tool is the only
			// way for the caller to learn URIs, and it cannot require a name it is
			// also the source of.
			names := []string{params.MCPName}
			allServers := params.MCPName == ""
			switch {
			case allServers:
				names = cfg.Config().EnabledMCPNames()
				if len(names) == 0 {
					return fantasy.NewTextResponse("No MCP servers are enabled"), nil
				}
			case mcpPlaceholderName(params.MCPName):
				return fantasy.NewTextErrorResponse(placeholderMCPNameError), nil
			}

			sessionID := GetSessionFromContext(ctx)
			if sessionID == "" {
				return fantasy.ToolResponse{}, fmt.Errorf("session ID is required for listing MCP resources")
			}

			relPath := filepathext.SmartJoin(cfg.WorkingDir(), cmp.Or(params.MCPName, "mcp-resources"))
			p, err := permissions.Request(
				ctx,
				permission.CreatePermissionRequest{
					SessionID:  sessionID,
					Path:       relPath,
					ToolCallID: call.ID,
					ToolName:   ListMCPResourcesToolName,
					Action:     "list",
					// Every server name is listed so one approval covers them all.
					Description: fmt.Sprintf("List MCP resources from %s", strings.Join(names, ", ")),
					Params:      ListMCPResourcesPermissionsParams(params),
				},
			)
			if err != nil {
				return fantasy.ToolResponse{}, err
			}
			if !p {
				return NewPermissionDeniedResponse(), nil
			}

			var lines []string
			for _, name := range names {
				resources, err := mcp.ListResources(ctx, cfg, name)
				if err != nil {
					// One broken server must not hide the others' resources.
					lines = append(lines, fmt.Sprintf("- [%s] error: %v", name, err))
					continue
				}
				for _, resource := range resources {
					if resource == nil {
						continue
					}
					title := cmp.Or(resource.Title, resource.Name, resource.URI)
					line := fmt.Sprintf("- %s", title)
					if allServers {
						line = fmt.Sprintf("- [%s] %s", name, title)
					}
					if resource.URI != "" {
						line = fmt.Sprintf("%s (%s)", line, resource.URI)
					}
					if resource.Description != "" {
						line = fmt.Sprintf("%s: %s", line, resource.Description)
					}
					if resource.MIMEType != "" {
						line = fmt.Sprintf("%s [mime: %s]", line, resource.MIMEType)
					}
					if resource.Size > 0 {
						line = fmt.Sprintf("%s [size: %d]", line, resource.Size)
					}
					lines = append(lines, line)
				}
			}

			if len(lines) == 0 {
				return fantasy.NewTextResponse("No resources found"), nil
			}

			sort.Strings(lines)
			return fantasy.NewTextResponse(strings.Join(lines, "\n")), nil
		},
	)
}
