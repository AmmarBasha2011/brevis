package api

import "brevis.sh/brevis/internal/mcp"

// mcpOperateTools are the tools that change something, and all they change is
// what is already published: start a run, stop one, pause a schedule and
// resume it. Each is the route behind a button of the console, called as
// `mcp:<token name>`, so what the button refuses the tool refuses with the
// same body, and what it records (who paused, who canceled, who triggered)
// names the token.
//
// Nothing here creates or edits a workflow: that is a repository and
// `brevis publish`, and no route of the console does it either.
func mcpOperateTools() []mcp.Tool {
	slug := &mcp.Schema{Type: "string", Description: "The workflow's slug, as list_workflows names it.", MaxLength: 200}
	only := func(props map[string]*mcp.Schema, required ...string) *mcp.Schema {
		return &mcp.Schema{Type: "object", Required: required, Properties: props}
	}
	toggle := func(name, description string, active bool) mcp.Tool {
		return mcp.Tool{
			Name: name, Group: mcp.GroupSchedule, Description: description,
			Input: only(map[string]*mcp.Schema{"slug": slug}, "slug"),
			Route: mcp.Route{Method: "POST", Path: "/api/workflows/{slug}/toggle", Set: map[string]any{"active": active}},
		}
	}
	return []mcp.Tool{
		{
			Name:  "trigger_workflow",
			Group: mcp.GroupTrigger,
			Description: "Start a run of a workflow now. Answers `runId` and `href`; follow it with get_run. `params` are the " +
				"workflow's own (get_workflow lists them, with type and default): leave one out to use its default. A " +
				"refused value answers `invalid_params` with the reason per field. `slot` runs a past slot of the " +
				"schedule instead of now. To run a failed run again, send the `params` get_run shows for it and its id " +
				"in `from_run`. The same request twice within a second is one run (`run_just_started`). Every call " +
				"starts real work: do not repeat it to check on a run.",
			Input: only(map[string]*mcp.Schema{
				"slug": slug,
				"params": {Type: "object", Open: true,
					Description: "The run's parameters by name: a string, a number, a boolean, or a flat list of them."},
				"slot": {Type: "string", MaxLength: 40,
					Description: "A past slot of the workflow's schedule to run as, RFC 3339 (2026-10-27T04:00:00Z). It must be one the cron fires on."},
				"from_run": {Type: "string", MaxLength: 36,
					Description: "The id of the run this one repeats, for the record. Its params are not copied: send them in `params`."},
			}, "slug"),
			Route: mcp.Route{Method: "POST", Path: "/api/workflows/{slug}/trigger", Body: []string{"params", "slot", "from_run"}},
		},
		{
			Name:  "cancel_run",
			Group: mcp.GroupTrigger,
			Description: "Stop a run. `outcome` is `canceled` when it was still waiting, or `requested` when it is running " +
				"and its steps are being stopped: read get_run to see it end. What its steps already wrote stays written. " +
				"A run that already finished is left as it is.",
			Input: only(map[string]*mcp.Schema{
				"id": {Type: "string", Description: "The run's id (a UUID), as list_runs names it.", MaxLength: 36},
			}, "id"),
			Route: mcp.Route{Method: "POST", Path: "/api/runs/{id}/cancel"},
			// Canceling throws away the work in flight; asking twice is asking once.
			Hints: &mcp.Hints{Destructive: true, Idempotent: true},
		},
		toggle("pause_workflow",
			"Pause a workflow's schedule: no new runs are created until it is resumed. Runs already queued or running "+
				"go on; cancel_run stops one. Answers `active: false`, also when it was already paused. A workflow with "+
				"no schedule answers `no_schedule`.", false),
		toggle("resume_workflow",
			"Resume a workflow's paused schedule. Answers `active: true`, also when it was already running. Slots missed "+
				"while paused run or not as the workflow's `catchup` says (list_workflows shows it).", true),
	}
}
