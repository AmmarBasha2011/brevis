package api

import "brevis.sh/brevis/internal/mcp"

// mcpReadTools are the tools that read what the console shows. Each one is a
// GET the console already makes: the agent receives the JSON the screen
// receives, message keys included, because the server has no language.
func mcpReadTools() []mcp.Tool {
	return []mcp.Tool{
		{
			Name:  "list_workflows",
			Group: mcp.GroupWorkflows,
			Description: "List the workflows with their schedule and state: whether each is active or paused, " +
				"failing or running, when it last ran and runs next, and its tags. Answers 25 rows per page; " +
				"`filtered` is how many match, so ask for the next `page` while rows are missing, or narrow " +
				"the list with `q`, `state`, `tag` or `project`.",
			Input: &mcp.Schema{Type: "object", Properties: map[string]*mcp.Schema{
				"q":       {Type: "string", Description: "Text to find in a workflow's name.", MaxLength: 200},
				"state":   {Type: "string", Description: "Only workflows in this state.", Enum: []string{"failing", "running", "paused", "manual"}},
				"tag":     {Type: "array", Description: "Only workflows that carry every one of these tags.", Items: &mcp.Schema{Type: "string", MaxLength: 100}, MaxItems: 20},
				"project": {Type: "string", Description: "Only workflows of this project.", MaxLength: 200},
				"page":    {Type: "integer", Description: "The page to read, from 1.", Minimum: mcp.Bound(1)},
			}},
			Route: mcp.Route{Method: "GET", Path: "/api/workflows", Query: []string{"q", "state", "tag", "project", "page"}},
			Rows:  "rows",
		},
	}
}
