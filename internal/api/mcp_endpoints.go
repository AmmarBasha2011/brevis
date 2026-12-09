package api

import (
	"context"
	"encoding/json"
	"regexp"
	"strconv"
	"strings"

	"brevis.sh/brevis/internal/domain/catalog"
	"brevis.sh/brevis/internal/mcp"
	"brevis.sh/brevis/web/pages"
)

// mcpEndpointRoute is the door every endpoint tool goes through: the one the
// console's "Try it" uses. The engine calls the API with its own key
// (BREVIS_ENDPOINTS_KEY), so an agent reads as that key's tenant.
const mcpEndpointRoute = "/api/endpoints/{api}/{name}/call"

// mcpEndpointsTools are the tools about the published endpoints that always
// exist: what is published, one endpoint's contract, and their traffic. They
// show every endpoint, whether or not it is a tool.
func mcpEndpointsTools() []mcp.Tool {
	text := func(what string, max int) *mcp.Schema {
		return &mcp.Schema{Type: "string", Description: what, MaxLength: max}
	}
	api := text("The API's name, as list_endpoints names it.", 200)
	name := text("The endpoint's name within its API.", 200)
	minutes := &mcp.Schema{Type: "integer", Description: "How many of the last minutes to read. Default 60.", Minimum: mcp.Bound(1), Maximum: mcp.Bound(1440)}
	return []mcp.Tool{
		{
			Name:  "list_endpoints",
			Group: mcp.GroupEndpoints,
			Description: "List the published endpoints of the SQL APIs: each one's API, name and path, whether it reads as " +
				"the key's tenant, and whether the data it reads is fresh or stale. An endpoint is declared SQL behind " +
				"typed parameters; the ones made tools are listed beside this one, as endpoint_<api>_<name>.",
			Input: &mcp.Schema{Type: "object", Properties: map[string]*mcp.Schema{
				"q":     text("Text to find in an endpoint's name or path.", 200),
				"api":   text("Only this API's endpoints.", 200),
				"state": {Type: "string", Description: "Only endpoints whose data is in this state.", Enum: []string{"fresh", "stale"}},
			}},
			Route: mcp.Route{Method: "GET", Path: "/api/endpoints", Query: []string{"q", "api", "state"}},
			Rows:  "rows",
		},
		{
			Name:  "get_endpoint",
			Group: mcp.GroupEndpoints,
			Description: "Read one endpoint's contract: its parameters (type, bounds, default), its limits, the models its " +
				"SQL reads and whether they are up to date, how its answers are cached, and where it is served.",
			Input: &mcp.Schema{Type: "object", Required: []string{"api", "name"}, Properties: map[string]*mcp.Schema{"api": api, "name": name}},
			Route: mcp.Route{Method: "GET", Path: "/api/endpoints/{api}/{name}"},
		},
		{
			Name:        "list_endpoint_metrics",
			Group:       mcp.GroupEndpoints,
			Description: "Read the live traffic of every endpoint, per minute: requests by outcome and cache hits. `configured` false means no API announced itself to the collector.",
			Input:       &mcp.Schema{Type: "object", Properties: map[string]*mcp.Schema{"minutes": minutes}},
			Route:       mcp.Route{Method: "GET", Path: "/api/endpoints/metrics", Query: []string{"minutes"}},
		},
		{
			Name:        "get_endpoint_metrics",
			Group:       mcp.GroupEndpoints,
			Description: "Read one endpoint's live traffic, per minute, with its latency.",
			Input: &mcp.Schema{Type: "object", Required: []string{"api", "name"}, Properties: map[string]*mcp.Schema{
				"api": api, "name": name, "minutes": minutes,
			}},
			Route: mcp.Route{Method: "GET", Path: "/api/endpoints/{api}/{name}/metrics", Query: []string{"minutes"}},
		},
	}
}

// mcpEndpointTools is one tool per published endpoint that asked to be one
// (an `mcp:` block in its API's file) and that this engine can call
// (BREVIS_ENDPOINTS_URLS names its API). Read at every tools/list and
// tools/call, so a publish is a tool with no restart, and an unpublish takes
// it away.
//
// THE SQL IS THE ENDPOINT'S, written and reviewed by a person; the agent
// sends parameter values and nothing else. That is what this offers over
// sql_query, and why it is another group.
func (u *UI) mcpEndpointTools(ctx context.Context) []mcp.Tool {
	if u.endpoints == nil {
		return nil
	}
	all, err := u.endpoints.List(ctx)
	if err != nil {
		u.log.Error("mcp: listing the endpoints for their tools", "error", err)
		return nil
	}
	var out []mcp.Tool
	for _, e := range all {
		if e.Endpoint.MCP == nil || !u.canRun(e.API) {
			continue
		}
		out = append(out, mcpEndpointTool(e.API, e.Name, e.Endpoint))
	}
	return out
}

var notToolName = regexp.MustCompile(`[^a-z0-9_]+`)

// MCPEndpointToolName is the tool an endpoint is: endpoint_<api>_<name>, in
// the letters a tool's name may have. Two endpoints that come to the same
// name are one tool and a warning (the registry keeps the first), and a name
// over 64 characters is no tool: both say so in the log.
func MCPEndpointToolName(api, name string) string {
	norm := func(s string) string { return strings.Trim(notToolName.ReplaceAllString(strings.ToLower(s), "_"), "_") }
	return "endpoint_" + norm(api) + "_" + norm(name)
}

func mcpEndpointTool(api, name string, e catalog.Endpoint) mcp.Tool {
	in := &mcp.Schema{Type: "object", Properties: map[string]*mcp.Schema{}}
	var body []string
	for _, p := range e.Params {
		in.Properties[p.Name] = MCPParamSchema(p)
		body = append(body, p.Name)
		if p.Required {
			in.Required = append(in.Required, p.Name)
		}
	}
	return mcp.Tool{
		Name:        MCPEndpointToolName(api, name),
		Group:       mcp.GroupEndpoints,
		Description: e.MCP.Description,
		Input:       in,
		Route: mcp.Route{Method: "POST", Path: mcpEndpointRoute, Body: body, BodyUnder: "params",
			Fixed: map[string]string{"api": api, "name": name}},
		Rows:  "rows",
		After: mcpEndpointAnswer,
	}
}

// MCPParamSchema is a published parameter as the schema of a tool's
// argument: what brevis-sql-api tells an OpenAPI client about the same
// parameter (sql/internal/api: paramSchema). The engine imports nothing of
// that module, so a file both test suites read keeps the two the same
// (sql/internal/api/testdata/mcp/param-schemas.golden.json).
func MCPParamSchema(p catalog.EndpointParam) *mcp.Schema {
	s := &mcp.Schema{Description: p.Description}
	switch p.Type {
	case "int":
		s.Type = "integer"
		if p.Min != nil {
			s.Minimum = mcp.Bound(float64(*p.Min))
		}
		if p.Max != nil {
			s.Maximum = mcp.Bound(float64(*p.Max))
		}
	case "date":
		s.Type, s.Format = "string", "date"
	case "bool":
		s.Type = "boolean"
	case "enum":
		s.Type, s.Enum = "string", p.Values
	case "period":
		s.Type, s.Enum = "string", pages.Periods
	default:
		s.Type, s.MaxLength = "string", p.MaxLen
	}
	if p.Default != nil {
		s.Default = *p.Default
		if n, err := strconv.ParseInt(*p.Default, 10, 64); err == nil && p.Type == "int" {
			s.Default = n
		} else if b, err := strconv.ParseBool(*p.Default); err == nil && p.Type == "bool" {
			s.Default = b
		}
	}
	return s
}

// mcpEndpointAnswer marks the API's own refusal as one. The call route
// answers 200 with the API's status inside (the console draws it), and an
// agent must not read a 400 as rows.
func mcpEndpointAnswer(res mcp.Result, _ json.RawMessage, _ int) mcp.Result {
	var a struct {
		Status int `json:"status"`
	}
	if json.Unmarshal([]byte(res.Text), &a) == nil && a.Status >= 400 {
		res.IsError, res.Status = true, a.Status
	}
	return res
}
