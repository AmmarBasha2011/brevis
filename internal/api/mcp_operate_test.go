package api_test

import (
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"brevis.sh/brevis/internal/api"
	"brevis.sh/brevis/internal/branding"
	dom "brevis.sh/brevis/internal/domain/run"
	"brevis.sh/brevis/internal/infrastructure/postgres"
)

// operateSpy is the engine's three effects as the operate tools reach them.
type operateSpy struct {
	triggerSpy
	run       uuid.UUID
	folded    bool
	active    *bool
	toggled   int
	canceled  uuid.UUID
	who       []string
	cancelErr error
}

func (s *operateSpy) Trigger(ctx context.Context, slug string, now time.Time, params map[string]string, slot *time.Time, actor string) (uuid.UUID, error) {
	s.who = append(s.who, actor)
	if s.folded {
		return uuid.Nil, nil
	}
	if _, err := s.triggerSpy.Trigger(ctx, slug, now, params, slot, actor); err != nil {
		return uuid.Nil, err
	}
	return s.run, nil
}

func (s *operateSpy) Toggle(context.Context, string, string) (bool, error) {
	s.toggled++
	return false, nil
}

func (s *operateSpy) SetActive(_ context.Context, _ string, active bool, actor string) (bool, error) {
	s.active, s.who = &active, append(s.who, actor)
	return active, nil
}

func (s *operateSpy) Cancel(_ context.Context, id uuid.UUID, actor string) (postgres.CancelResult, error) {
	s.canceled, s.who = id, append(s.who, actor)
	return postgres.CancelResult{Outcome: postgres.CancelRequested, Status: dom.StatusRunning}, s.cancelErr
}

func mcpOperate(t *testing.T, spy *operateSpy, scopes ...string) *api.Server {
	t.Helper()
	ui := api.NewUI(readsFake{}, triggerDefs(), execsFake{}, spy, nil, catalogFake{}, branding.Default(), slog.New(slog.DiscardHandler))
	return mcpEngineOf(t, ui, mcpConfig(t, "name: brevis\ntools:\n  trigger: true\n  schedule: true\n"), mcpTokens{scopes: scopes})
}

// THE AGENT RUNS A WORKFLOW AGAIN: the route of the console's Run drawer,
// with the params as the agent has them, and the run is the token's.
func TestMCPTriggerWorkflowStartsARunAsTheToken(t *testing.T) {
	spy := &operateSpy{run: uuid.New()}
	s := mcpOperate(t, spy, "trigger")
	out, isError := mcpTool(t, s, "trigger_workflow",
		`{"slug":"tuned","params":{"region":"us","limit":25,"full":true,"layers":["raw","mart"],"token":"t"},"from_run":"`+uuid.NewString()+`"}`)
	if isError || out["runId"] != spy.run.String() || out["href"] != "/runs/"+spy.run.String() {
		t.Fatalf("answer = %v, error %v", out, isError)
	}
	if spy.got["region"] != "us" || spy.got["limit"] != "25" || spy.got["full"] != "true" || spy.got["layers"] != "raw,mart" {
		t.Errorf("the scheduler got %v", spy.got)
	}
	if len(spy.who) != 1 || spy.who[0] != "mcp:analyst" {
		t.Errorf("triggered by %v; want the token", spy.who)
	}
}

// What the drawer refuses, the tool refuses, with the route's own body: the
// agent reads which field and why, and can fix it.
func TestMCPTriggerWorkflowRelaysTheRoutesRefusals(t *testing.T) {
	spy := &operateSpy{run: uuid.New()}
	s := mcpOperate(t, spy, "trigger")
	for name, c := range map[string]struct{ args, says string }{
		"a workflow that does not exist": {`{"slug":"ghost"}`, `"not_found"`},
		"a value the param refuses":      {`{"slug":"tuned","params":{"region":"mars","token":"t"}}`, `"invalid_params"`},
		"a param nobody declared":        {`{"slug":"tuned","params":{"zone":"a","token":"t"}}`, `"zone"`},
		"a slot that is not a time":      {`{"slug":"tuned","params":{"token":"t"},"slot":"yesterday"}`, `"slot_not_a_time"`},
		"a from_run that is not an id":   {`{"slug":"tuned","params":{"token":"t"},"from_run":"last"}`, `"invalid_request"`},
	} {
		text, isError := toolText(t, rpc(t, s,
			`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"trigger_workflow","arguments":`+c.args+`}}`))
		if !isError || !strings.Contains(text, c.says) {
			t.Errorf("%s: error %v, %s", name, isError, text)
		}
	}
	if len(spy.who) != 0 {
		t.Errorf("a refused request reached the scheduler: %v", spy.who)
	}

	spy.folded = true
	out, isError := mcpTool(t, s, "trigger_workflow", `{"slug":"plain"}`)
	if !isError || out["error"] != "run_just_started" {
		t.Errorf("the same request within a second = %v, error %v", out, isError)
	}
}

// Canceling is the page's Cancel: asked as the token, answered with what
// became of the run.
func TestMCPCancelRunAsksAsTheToken(t *testing.T) {
	spy := &operateSpy{}
	s := mcpOperate(t, spy, "trigger")
	id := uuid.New()
	out, isError := mcpTool(t, s, "cancel_run", `{"id":"`+id.String()+`"}`)
	if isError || out["outcome"] != "requested" || out["status"] != "running" || spy.canceled != id || spy.who[0] != "mcp:analyst" {
		t.Errorf("answer = %v, error %v; canceled %s by %v", out, isError, spy.canceled, spy.who)
	}
	spy.cancelErr = postgres.ErrRunNotFound
	if out, isError := mcpTool(t, s, "cancel_run", `{"id":"`+uuid.NewString()+`"}`); !isError || out["error"] != "not_found" {
		t.Errorf("a run that does not exist = %v, error %v", out, isError)
	}
}

// PAUSE PAUSES AND RESUME RESUMES, whatever the schedule was: neither ever
// inverts, and the caller has no argument to make one do the other's work.
func TestMCPPauseAndResumeSayTheStateTheyWant(t *testing.T) {
	spy := &operateSpy{}
	s := mcpOperate(t, spy, "schedule")
	for tool, want := range map[string]bool{"pause_workflow": false, "resume_workflow": true} {
		for range 2 {
			out, isError := mcpTool(t, s, tool, `{"slug":"tuned"}`)
			if isError || out["active"] != want || spy.active == nil || *spy.active != want {
				t.Fatalf("%s: answer %v, error %v, asked %v", tool, out, isError, spy.active)
			}
		}
		refused := rpc(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+tool+`","arguments":{"slug":"tuned","active":`+
			map[bool]string{false: "true", true: "false"}[want]+`}}}`)
		if e, _ := refused["error"].(map[string]any); e == nil || e["code"] != float64(-32602) {
			t.Errorf("%s took an `active` of its own: %v", tool, refused)
		}
	}
	if spy.toggled != 0 || spy.who[0] != "mcp:analyst" {
		t.Errorf("inverted %d times, by %v; want never, and the token", spy.toggled, spy.who)
	}
}

// Each group is its own switch: a token that triggers does not pause, one
// that pauses does not trigger, and one that reads does neither. And the
// client is told which of them destroys work, so it asks a person first.
func TestMCPOperateToolsFollowTheirScopes(t *testing.T) {
	trigger, schedule := []string{"trigger_workflow", "cancel_run"}, []string{"pause_workflow", "resume_workflow"}
	for name, c := range map[string]struct{ scopes, has, lacks []string }{
		"trigger":  {[]string{"trigger"}, trigger, schedule},
		"schedule": {[]string{"schedule"}, schedule, trigger},
		"reading":  {[]string{"workflows", "runs"}, nil, append(trigger, schedule...)},
	} {
		hints := mcpHints(t, mcpOperate(t, &operateSpy{}, c.scopes...))
		for _, tool := range c.has {
			if hints[tool] == nil {
				t.Errorf("%s: %s is not listed", name, tool)
			}
		}
		for _, tool := range c.lacks {
			if hints[tool] != nil {
				t.Errorf("%s: %s is listed", name, tool)
			}
		}
	}
	hints := mcpHints(t, mcpOperate(t, &operateSpy{}, "trigger", "schedule"))
	for tool, want := range map[string][3]bool{ // readOnly, destructive, idempotent
		"trigger_workflow": {false, false, false},
		"cancel_run":       {false, true, true},
		"pause_workflow":   {false, false, true},
		"resume_workflow":  {false, false, true},
	} {
		h := hints[tool]
		if h["readOnlyHint"] != want[0] || h["destructiveHint"] != want[1] || h["idempotentHint"] != want[2] {
			t.Errorf("%s: hints %v; want readOnly, destructive, idempotent = %v", tool, h, want)
		}
	}
}
