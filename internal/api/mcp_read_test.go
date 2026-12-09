package api_test

import (
	"sort"
	"strings"
	"testing"

	"brevis.sh/brevis/internal/api"
	"brevis.sh/brevis/internal/mcp"
)

// EVERY `GET /api/*` IS A DECISION: it has a tool, or it is in the list of
// those that have none, with the reason. A route added to the engine fails
// here until somebody decides whether an agent may read it, so "the agent
// reads what the console reads" stays true without anybody remembering it.
func TestMCPEveryReadRouteHasAToolOrAReason(t *testing.T) {
	tooled := map[string]string{}
	for _, tool := range api.MCPStaticTools() {
		tooled[tool.Route.Pattern()] = tool.Name
	}
	registered := map[string]bool{}
	for _, pattern := range registeredRoutes(t) {
		if !strings.HasPrefix(pattern, "GET /api/") {
			continue
		}
		registered[pattern] = true
		tool, reason := tooled[pattern], api.MCPNoTool[pattern]
		switch {
		case tool == "" && reason == "":
			t.Errorf("%s has no MCP tool and no reason for having none (internal/api/mcp_read.go)", pattern)
		case tool != "" && reason != "":
			t.Errorf("%s is the tool %s AND listed as having none", pattern, tool)
		}
	}
	for pattern := range api.MCPNoTool {
		if !registered[pattern] {
			t.Errorf("%s is listed as having no tool, and is not a route any more", pattern)
		}
	}
}

// The tools of the four reading groups, by name: what docs/MCP.md lists, and
// every one of them read-only.
func TestMCPTheReadingGroupsListTheirTools(t *testing.T) {
	want := map[mcp.Group][]string{
		mcp.GroupWorkflows: {"get_workflow", "get_workflow_graph", "list_workflows"},
		mcp.GroupRuns:      {"get_attention", "get_overview", "get_run", "get_run_graph", "get_run_log", "list_runs"},
		mcp.GroupCatalog:   {"get_destination", "list_destinations"},
		mcp.GroupStreams:   {"get_load", "get_stream", "get_stream_metrics", "list_loads", "list_stream_metrics", "list_streams"},
	}
	file := "name: brevis\ntools:\n  workflows: true\n  runs: true\n  catalog: true\n  streams: true\n"
	for group, names := range want {
		s := mcpEngine(t, mcpConfig(t, file), mcpTokens{scopes: []string{string(group)}})
		var got []string
		for _, raw := range rpc(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)["result"].(map[string]any)["tools"].([]any) {
			tool := raw.(map[string]any)
			got = append(got, tool["name"].(string))
			if h := tool["annotations"].(map[string]any); h["readOnlyHint"] != true || h["destructiveHint"] != false {
				t.Errorf("%s = %v; want read-only", tool["name"], h)
			}
		}
		sort.Strings(got)
		if strings.Join(got, " ") != strings.Join(names, " ") {
			t.Errorf("%s lists %v; want %v", group, got, names)
		}
	}
}

// A token of one group reads through its tools and no other's: runs alone
// lists runs, and a workflow's definition is a tool that does not exist.
func TestMCPATokenReadsOnlyItsOwnGroups(t *testing.T) {
	file := "name: brevis\ntools:\n  workflows: true\n  runs: true\n"
	s := mcpEngine(t, mcpConfig(t, file), mcpTokens{scopes: []string{"runs"}})
	if _, isError := mcpTool(t, s, "list_runs", `{}`); isError {
		t.Error("list_runs was refused to a token with the runs scope")
	}
	out := rpc(t, s, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"get_workflow","arguments":{"slug":"daily_sales"}}}`)
	if e, _ := out["error"].(map[string]any); e == nil || e["code"] != float64(-32602) {
		t.Errorf("get_workflow = %v; want an unknown tool", out)
	}
}
