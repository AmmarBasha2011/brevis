package api

import (
	"encoding/json"

	"brevis.sh/brevis/internal/mcp"
)

// mcpReadTools are the tools that read what the console shows. Each one is a
// GET the console already makes: the agent receives the JSON the screen
// receives, message keys included, because the server has no language.
//
// EVERY `GET /api/*` IS HERE OR IN mcpNoTool, and a test holds that: a new
// route breaks it until somebody decides whether an agent may read it.
func mcpReadTools() []mcp.Tool {
	text := func(what string, max int) *mcp.Schema {
		return &mcp.Schema{Type: "string", Description: what, MaxLength: max}
	}
	object := func(required []string, props map[string]*mcp.Schema) *mcp.Schema {
		return &mcp.Schema{Type: "object", Required: required, Properties: props}
	}
	slug := text("The workflow's slug, as list_workflows names it.", 200)
	runID := text("The run's id (a UUID), as list_runs names it.", 36)
	gateway := text("The gateway's name, as list_streams names it.", 200)
	path := text("The stream's path, as list_streams names it, e.g. /v1/orders.", 500)
	minutes := &mcp.Schema{Type: "integer", Description: "How many of the last minutes to read. Default 60.", Minimum: mcp.Bound(1), Maximum: mcp.Bound(1440)}
	kind := &mcp.Schema{Type: "string", Description: "Only destinations of this kind.",
		Enum: []string{"bigquery", "postgres", "redshift", "mysql", "s3", "gs", "file", "pubsub", "iceberg"}}
	status := &mcp.Schema{Type: "string", Description: "Only destinations in this state. `attention` is every one that is late or stale.",
		Enum: []string{"attention", "on_time", "late", "stale", "paused", "unscheduled", "continuous", "unidentified"}}
	source := &mcp.Schema{Type: "string", Description: "Only what is fed from this kind of source.",
		Enum: []string{"http", "file", "database", "other", "none"}}

	return []mcp.Tool{
		// workflows
		{
			Name:  "list_workflows",
			Group: mcp.GroupWorkflows,
			Description: "List the workflows with their schedule and state: whether each is active or paused, " +
				"failing or running, when it last ran and runs next, and its tags. Answers 25 rows per page; " +
				"`filtered` is how many match, so ask for the next `page` while rows are missing, or narrow " +
				"the list with `q`, `state`, `tag` or `project`.",
			Input: object(nil, map[string]*mcp.Schema{
				"q":       text("Text to find in a workflow's name.", 200),
				"state":   {Type: "string", Description: "Only workflows in this state.", Enum: []string{"failing", "running", "paused", "manual"}},
				"tag":     {Type: "array", Description: "Only workflows that carry every one of these tags.", Items: &mcp.Schema{Type: "string", MaxLength: 100}, MaxItems: 20},
				"project": text("Only workflows of this project.", 200),
				"page":    {Type: "integer", Description: "The page to read, from 1.", Minimum: mcp.Bound(1)},
			}),
			Route: mcp.Route{Method: "GET", Path: "/api/workflows", Query: []string{"q", "state", "tag", "project", "page"}},
			Rows:  "rows",
		},
		{
			Name:  "get_workflow",
			Group: mcp.GroupWorkflows,
			Description: "Read one workflow as it is published: its `yaml` (the definition itself: steps, commands, `when:`, " +
				"`for_each:`, retries, schedule), its `steps`, the `params` it accepts, its schedule and next run, its " +
				"`stats`, and its latest `runs`. `day` (YYYY-MM-DD) shows that day's runs instead of the latest.",
			Input: object([]string{"slug"}, map[string]*mcp.Schema{
				"slug": slug,
				"day":  text("A day, YYYY-MM-DD, whose runs to list.", 10),
			}),
			Route: mcp.Route{Method: "GET", Path: "/api/workflows/{slug}", Query: []string{"day"}},
		},
		{
			Name:        "get_workflow_graph",
			Group:       mcp.GroupWorkflows,
			Description: "Read a workflow's graph: its steps as nodes and what each depends on as edges, with the labels of conditional edges.",
			Input:       object([]string{"slug"}, map[string]*mcp.Schema{"slug": slug}),
			Route:       mcp.Route{Method: "GET", Path: "/api/workflows/{slug}/graph"},
		},

		// runs
		{
			Name:  "list_runs",
			Group: mcp.GroupRuns,
			Description: "List runs, newest first, 25 per page: each run's id, workflow, status, trigger, when it started and " +
				"how long it took. Narrow with `state`, `workflow` and a time range; `counts` says how many runs are in " +
				"each state. Take a run's `id` to get_run for its steps, and to get_run_log for its output.",
			Input: object(nil, map[string]*mcp.Schema{
				"state":    {Type: "string", Description: "Only runs in this state.", Enum: []string{"queued", "running", "success", "failed", "retrying", "canceled"}},
				"workflow": text("Only runs of this workflow (its slug).", 200),
				"from":     text("Only runs created at or after this instant, RFC 3339, e.g. 2026-12-08T00:00:00Z.", 40),
				"to":       text("Only runs created before this instant, RFC 3339.", 40),
				"page":     {Type: "integer", Description: "The page to read, from 1.", Minimum: mcp.Bound(1)},
			}),
			Route: mcp.Route{Method: "GET", Path: "/api/runs", Query: []string{"state", "workflow", "from", "to", "page"}},
			Rows:  "runs",
		},
		{
			Name:  "get_run",
			Group: mcp.GroupRuns,
			Description: "Read one run: its status, what triggered it, the `params` it ran with, every step in `steps` (status, " +
				"attempts, duration, exit code, the phases it reported and what it wrote), `why` it is in its state, its " +
				"`alerts`, and the `context` its steps passed along. For a step's output, use get_run_log.",
			Input: object([]string{"id"}, map[string]*mcp.Schema{"id": runID}),
			Route: mcp.Route{Method: "GET", Path: "/api/runs/{id}"},
		},
		{
			Name:        "get_run_graph",
			Group:       mcp.GroupRuns,
			Description: "Read a run's graph: the workflow's steps as nodes, each with the state it reached in this run, including the skipped ones and what stopped them.",
			Input:       object([]string{"id"}, map[string]*mcp.Schema{"id": runID}),
			Route:       mcp.Route{Method: "GET", Path: "/api/runs/{id}/graph"},
		},
		{
			Name:  "get_run_log",
			Group: mcp.GroupRuns,
			Description: "Read what a run's steps printed: every attempt of every step, each under a `== step · attempt n · " +
				"status` line, in `text`. The END is what is kept: the last `tail_lines` lines (default 200), fewer when " +
				"they would not fit; `omittedLines` says how many earlier lines were left out of `totalLines`.",
			Input: object([]string{"id"}, map[string]*mcp.Schema{
				"id":         runID,
				"tail_lines": {Type: "integer", Description: "How many lines to keep, from the end. Default 200.", Minimum: mcp.Bound(1), Maximum: mcp.Bound(5000)},
			}),
			Route: mcp.Route{Method: "GET", Path: "/runs/{id}/log.txt", Local: []string{"tail_lines"}},
			After: mcpLogTail,
		},
		{
			Name:  "get_overview",
			Group: mcp.GroupRuns,
			Description: "Read the engine's overview for a window: `indicators` (runs, failures, success rate, durations), how " +
				"many runs are `queued`, runs per bucket of time, the `next` scheduled runs, the `recent` ones, and the " +
				"latest `events`.",
			Input: object(nil, map[string]*mcp.Schema{
				"window": {Type: "string", Description: "The window to summarize. Default 24h.", Enum: []string{"24h", "7d", "30d"}},
			}),
			Route: mcp.Route{Method: "GET", Path: "/api/overview", Query: []string{"window"}},
		},
		{
			Name:  "get_attention",
			Group: mcp.GroupRuns,
			Description: "Read what needs somebody now: workflows failing or stuck (`items`), destinations that are late or stale " +
				"(`targets`) and streams in trouble (`streams`). Start here for \"is anything wrong?\".",
			Input: object(nil, map[string]*mcp.Schema{}),
			Route: mcp.Route{Method: "GET", Path: "/api/overview/attention"},
		},

		// catalog
		{
			Name:  "list_destinations",
			Group: mcp.GroupCatalog,
			Description: "List the catalog: every destination a workflow step or a gateway stream writes (a table, a bucket " +
				"path, a topic), with who writes it, when it was last loaded and whether it is on time, late or stale by " +
				"its writer's schedule. Take a row's target to get_destination, or to the sql tools to read the data.",
			Input: object(nil, map[string]*mcp.Schema{
				"q":      text("Text to find in a destination's target.", 200),
				"status": status,
				"kind":   kind,
				"source": source,
			}),
			Route: mcp.Route{Method: "GET", Path: "/api/catalog", Query: []string{"q", "status", "kind", "source"}},
			Rows:  "rows",
		},
		{
			Name:        "get_destination",
			Group:       mcp.GroupCatalog,
			Description: "Read one destination: its writers (workflow and step, or gateway stream), each one's schedule and last load, the loads it received and the rows each wrote.",
			Input: object([]string{"target"}, map[string]*mcp.Schema{
				"target": text("The destination's target, a URI as list_destinations names it, e.g. postgres://warehouse/sales/daily.", 2000),
			}),
			Route: mcp.Route{Method: "GET", Path: "/api/catalog/target", Query: []string{"target"}, Rename: map[string]string{"target": "u"}},
		},

		// streams
		{
			Name:  "list_streams",
			Group: mcp.GroupStreams,
			Description: "List the gateways' streams: each stream's gateway and path, where it delivers, whether it has a dead " +
				"letter, and its health. A stream is how events enter; this shows its shape, never the events.",
			Input: object(nil, map[string]*mcp.Schema{
				"q":    text("Text to find in a stream's gateway, path or destination.", 200),
				"kind": kind,
			}),
			Route: mcp.Route{Method: "GET", Path: "/api/ingest/streams", Query: []string{"q", "kind"}},
			Rows:  "rows",
		},
		{
			Name:        "get_stream",
			Group:       mcp.GroupStreams,
			Description: "Read one stream as its gateway declares it: its schema and validation, batching, destinations, dead letter and retry policy, and its health.",
			Input:       object([]string{"gateway", "path"}, map[string]*mcp.Schema{"gateway": gateway, "path": path}),
			Route:       mcp.Route{Method: "GET", Path: "/api/ingest/streams/{gateway}/{path...}"},
		},
		{
			Name:  "list_stream_metrics",
			Group: mcp.GroupStreams,
			Description: "Read the live volume of every stream, per minute: received, rejected, dropped, delivered and retried " +
				"counts. `configured` false means no gateway announced itself to the collector (it finds them in Kubernetes).",
			Input: object(nil, map[string]*mcp.Schema{"minutes": minutes}),
			Route: mcp.Route{Method: "GET", Path: "/api/ingest/metrics/streams", Query: []string{"minutes"}},
		},
		{
			Name:        "get_stream_metrics",
			Group:       mcp.GroupStreams,
			Description: "Read one stream's live volume, per minute, with its delivery latency and what is buffered and queued.",
			Input:       object([]string{"gateway", "path"}, map[string]*mcp.Schema{"gateway": gateway, "path": path, "minutes": minutes}),
			Route:       mcp.Route{Method: "GET", Path: "/api/ingest/metrics/streams/{gateway}/{path...}", Query: []string{"minutes"}},
		},
		{
			Name:  "list_loads",
			Group: mcp.GroupStreams,
			Description: "List the loads: the workflow steps that write a destination, each with its workflow, step, target, " +
				"last load and state by its schedule.",
			Input: object(nil, map[string]*mcp.Schema{
				"q":      text("Text to find in a load's workflow, step or target.", 200),
				"status": status,
				"kind":   kind,
				"source": source,
			}),
			Route: mcp.Route{Method: "GET", Path: "/api/ingest/loads", Query: []string{"q", "status", "kind", "source"}},
			Rows:  "rows",
		},
		{
			Name:  "get_load",
			Group: mcp.GroupStreams,
			Description: "Read one load: the step's configuration as its SDK reported it (source, strategy, destination), its " +
				"recent loads and the rows each wrote. A step that writes several destinations needs `target`.",
			Input: object([]string{"workflow", "step"}, map[string]*mcp.Schema{
				"workflow": text("The workflow's slug.", 200),
				"step":     text("The step's id within the workflow.", 200),
				"target":   text("Which of the step's destinations, when it writes more than one.", 2000),
			}),
			Route: mcp.Route{Method: "GET", Path: "/api/ingest/loads/{workflow}/{step}", Query: []string{"target"}},
		},
	}
}

// mcpLogTail keeps the end of a run's log: tail_lines of it, 200 unless said.
func mcpLogTail(res mcp.Result, args json.RawMessage, max int) mcp.Result {
	var in struct {
		Lines int `json:"tail_lines"`
	}
	_ = json.Unmarshal(args, &in)
	if in.Lines <= 0 {
		in.Lines = 200
	}
	return mcp.Tail(res, in.Lines, max)
}

// mcpNoTool is every `GET /api/*` an agent has no tool for, and why. The
// reason is the decision: a route is left out on purpose or not at all.
var mcpNoTool = map[string]string{
	"GET /api/session":      "the console's own session; an agent has a token, not one",
	"GET /api/config":       "how the console draws itself",
	"GET /api/messages":     "the console's translation catalog",
	"GET /api/palette":      "the console's command palette",
	"GET /api/nav/runs":     "the console's navigation badge; list_runs says more",
	"GET /api/release":      "the console's new-version notice",
	"GET /api/projects":     "a filter of the console's; list_workflows names each workflow's project",
	"GET /api/events":       "a server-sent stream; /mcp has none",
	"GET /api/openapi.json": "the API's description, for a client that is not an agent",

	"GET /api/tokens":              "credentials are managed by people, in the console",
	"GET /api/tokens/{id}/metrics": "credentials are managed by people, in the console",
	"GET /api/metrics/tokens":      "credentials are managed by people, in the console",

	"GET /api/sql/tree": "sql_tree reads /api/sql/state, which holds this and the connections",

	"GET /api/endpoints":                      "the endpoints module: a tool per published endpoint",
	"GET /api/endpoints/metrics":              "the endpoints module",
	"GET /api/endpoints/{api}/{name}":         "the endpoints module",
	"GET /api/endpoints/{api}/{name}/metrics": "the endpoints module",
}
