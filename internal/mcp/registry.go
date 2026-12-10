package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"sort"
	"sync"
	"time"
	"unicode/utf8"
)

// Route is the engine route a tool is: its method, its path, and where each
// argument goes. A tool adds no behavior to the engine; it names a route.
type Route struct {
	// Method is GET or POST.
	Method string
	// Path is the route's path; {name} takes the argument of that name.
	Path string
	// Query are the arguments sent in the query string, and Body the ones
	// sent as fields of a JSON body, each under its own name.
	Query, Body []string
	// Rename gives an argument another name on the wire, where the route's
	// own (a one-letter query key) would tell an agent nothing.
	Rename map[string]string
	// Fixed fills placeholders of the path with values the TOOL holds, for
	// a tool that is one row of a list (one published endpoint): the caller
	// has no argument for them and cannot aim the tool at another row. An
	// argument may have the same name; it never reaches the path.
	Fixed map[string]string
	// BodyUnder, when set, nests the body's arguments in an object under
	// this key, each as text: the shape of a route that takes a form's
	// values ({"params": {"days": "7"}}).
	BodyUnder string
	// Set are fields of the body the TOOL holds: what tells two tools of one
	// route apart ({"active": false} is pause, true is resume). A name here
	// cannot be an argument, so the caller cannot overrule it.
	Set map[string]any
	// Local are the arguments the tool keeps for itself (Tool.After) and
	// the route never sees.
	Local []string
}

// Hints are what a tool tells the client about itself (Annotations).
type Hints struct {
	ReadOnly, Destructive, Idempotent bool
}

// Tool is one thing an agent can call.
type Tool struct {
	// Name is [a-z0-9_], up to 64 characters, unique.
	Name string
	// Group is what turns the tool on (mcp.yml) and what a token needs in its
	// scopes to reach it.
	Group       Group
	Description string
	// Input is the arguments, an object.
	Input *Schema
	Route Route
	// Hints, when nil, are the group's: a reading group is read-only.
	Hints *Hints
	// Audit names the arguments whose VALUE the audit trail keeps. Of every
	// other argument it keeps the name alone: an argument is data, and a log
	// is read by more people than the data is.
	Audit []string
	// Before, when set, is asked once the arguments passed the schema and
	// before the route is: a result is the answer in the route's place, nil
	// lets the call through. It is for a rule the route cannot hold because
	// it is about the TOKEN, which the route never sees.
	Before func(ctx context.Context, p Principal, args json.RawMessage) (*Result, error)
	// After, when set, reshapes a successful answer before the ceiling is
	// applied: max is that ceiling, in bytes, and what After returns must
	// respect it itself when the route's answer is not a list Fit can cut.
	After func(res Result, args json.RawMessage, max int) Result
	// HintsFor, when set, are the hints as this caller should read them: a
	// tool that only reads for one token and may write for another.
	HintsFor func(p Principal) Hints
	// Rows names the field of the answer that is its list. An answer over
	// the ceiling loses rows from there; a tool with none is refused whole
	// (Fit).
	Rows string
}

var toolName = regexp.MustCompile(`^[a-z0-9_]{1,64}$`)

// check refuses a tool the registry could not serve honestly.
func (t Tool) check() error {
	if !toolName.MatchString(t.Name) {
		return fmt.Errorf("mcp: tool %q: a name is [a-z0-9_], up to 64 characters", t.Name)
	}
	if !knownGroup(string(t.Group)) {
		return fmt.Errorf("mcp: tool %s: unknown group %q", t.Name, t.Group)
	}
	if t.Description == "" {
		return fmt.Errorf("mcp: tool %s: no description", t.Name)
	}
	if t.Input == nil || t.Input.Type != "object" {
		return fmt.Errorf("mcp: tool %s: the input must be an object", t.Name)
	}
	if err := t.Input.check(""); err != nil {
		return fmt.Errorf("mcp: tool %s: input %w", t.Name, err)
	}
	if err := t.Route.check(t.Input); err != nil {
		return fmt.Errorf("mcp: tool %s: %w", t.Name, err)
	}
	for _, name := range t.Audit {
		if p, ok := t.Input.Properties[name]; !ok || p.Type != "string" {
			return fmt.Errorf("mcp: tool %s: audit %q must be a string argument", t.Name, name)
		}
	}
	return nil
}

// hints are the tool's own, or its group's.
func (t Tool) hints() Hints {
	if t.Hints != nil {
		return *t.Hints
	}
	switch t.Group {
	case GroupWorkflows, GroupRuns, GroupCatalog, GroupStreams, GroupEndpoints, GroupSQL:
		return Hints{ReadOnly: true, Idempotent: true}
	case GroupSQLWrite:
		// A statement that writes can drop what it likes.
		return Hints{Destructive: true}
	case GroupSchedule:
		// Pausing what is paused changes nothing.
		return Hints{Idempotent: true}
	}
	// trigger and ingest add something each time, and destroy nothing.
	return Hints{}
}

// Has is whether the principal's token carries scope g.
func (p Principal) Has(g Group) bool {
	for _, s := range p.Scopes {
		if s == string(g) {
			return true
		}
	}
	return false
}

// The outcomes of a call, the three a console token's requests are counted by.
const (
	OutcomeOK = "ok"
	// OutcomeRefused is the caller's doing: a tool it cannot reach, arguments
	// off the schema, a route that answered 4xx, an answer over the ceiling.
	OutcomeRefused = "refused"
	// OutcomeError is the server's: a route that answered 5xx, a dispatch
	// that failed.
	OutcomeError = "error"
)

// Call is one tools/call as the audit trail records it.
type Call struct {
	Principal Principal
	// Tool is the name asked for, cut to what a tool's name can be. Group is
	// empty when no such tool exists for the caller.
	Tool    string
	Group   Group
	Outcome string
	Elapsed time.Duration
	// Args are the NAMES of the arguments sent, sorted. Audited are the
	// values of the ones the tool marks (Tool.Audit), and of no other.
	Args    []string
	Audited map[string]string
	// Err is what failed, when the failure is the server's.
	Err error
}

// The most of a call the audit trail holds: names are the caller's to choose.
const (
	maxAuditArgs  = 32
	maxAuditName  = 64
	maxAuditValue = 16 << 10
)

// Dispatcher runs a tool whose arguments already passed its schema.
type Dispatcher func(ctx context.Context, p Principal, t Tool, args json.RawMessage) (Result, error)

// Registry is the tools /mcp serves. A tool EXISTS FOR A CALLER when its
// group is on in mcp.yml AND is one of the token's scopes; otherwise it is
// not listed and calling it answers as a tool that was never registered.
type Registry struct {
	cfg *Config
	run Dispatcher
	log *slog.Logger

	static  []Tool
	names   map[string]bool
	dynamic []func(context.Context) []Tool
	// warned is the dynamic tools already reported as dropped.
	warned sync.Map

	// Observe, when set, is told every call once it is answered.
	Observe func(context.Context, Call)
}

// NewRegistry is an empty registry over what cfg turns on; run executes a call.
func NewRegistry(cfg *Config, run Dispatcher, log *slog.Logger) *Registry {
	return &Registry{cfg: cfg, run: run, log: log, names: map[string]bool{}}
}

// Add registers tools that always exist. A tool that is malformed or whose
// name is taken is an error: the tables are code, and a test catches it.
func (r *Registry) Add(tools ...Tool) error {
	for _, t := range tools {
		if err := t.check(); err != nil {
			return err
		}
		if r.names[t.Name] {
			return fmt.Errorf("mcp: tool %s is registered twice", t.Name)
		}
		r.names[t.Name] = true
		r.static = append(r.static, t)
	}
	return nil
}

// AddDynamic registers a source of tools that come from data (a published
// endpoint, a stream), asked at every tools/list and tools/call.
func (r *Registry) AddDynamic(source func(context.Context) []Tool) {
	r.dynamic = append(r.dynamic, source)
}

// Static is the tools registered with Add, for the tests that hold the
// tables to the engine's routes.
func (r *Registry) Static() []Tool { return append([]Tool(nil), r.static...) }

// reach is whether t exists for p.
func (r *Registry) reach(p Principal, t Tool) bool {
	return r.cfg.On(t.Group) && p.Has(t.Group)
}

// tools is every tool p can call: the static ones, then the dynamic ones
// that are well formed and whose name is free.
func (r *Registry) tools(ctx context.Context, p Principal) []Tool {
	var out []Tool
	for _, t := range r.static {
		if r.reach(p, t) {
			out = append(out, t)
		}
	}
	taken := map[string]bool{}
	for name := range r.names {
		taken[name] = true
	}
	for _, source := range r.dynamic {
		for _, t := range source(ctx) {
			// Data is not code: one bad row takes itself out, not the list.
			err := t.check()
			if err == nil && taken[t.Name] {
				err = fmt.Errorf("mcp: tool %s: the name is already taken", t.Name)
			}
			if err != nil {
				if _, said := r.warned.LoadOrStore(t.Name, true); !said {
					r.log.Warn("mcp: a tool was left out of the list", "tool", t.Name, "error", err)
				}
				continue
			}
			taken[t.Name] = true
			if r.reach(p, t) {
				out = append(out, t)
			}
		}
	}
	return out
}

// List is the tools p can call, as tools/list describes them.
func (r *Registry) List(ctx context.Context, p Principal) []Listed {
	tools := r.tools(ctx, p)
	out := make([]Listed, 0, len(tools))
	for _, t := range tools {
		schema, err := json.Marshal(t.Input)
		if err != nil {
			continue
		}
		h := t.hints()
		if t.HintsFor != nil {
			h = t.HintsFor(p)
		}
		out = append(out, Listed{Name: t.Name, Description: t.Description, InputSchema: schema,
			Annotations: Annotations{ReadOnly: h.ReadOnly, Destructive: h.Destructive, Idempotent: h.Idempotent}})
	}
	return out
}

// Call runs the tool name for p. A tool p cannot reach is ErrUnknownTool,
// the answer of one that does not exist.
func (r *Registry) Call(ctx context.Context, p Principal, name string, args json.RawMessage) (Result, error) {
	start := time.Now()
	t, found := r.find(ctx, p, name)
	res, err := r.call(ctx, p, t, found, args)
	if r.Observe != nil {
		c := Call{Principal: p, Tool: cut(name, maxAuditName), Group: t.Group, Elapsed: time.Since(start), Outcome: outcome(res, err)}
		c.Args, c.Audited = audit(t, args)
		if c.Outcome == OutcomeError {
			c.Err = err
		}
		r.Observe(ctx, c)
	}
	return res, err
}

func (r *Registry) find(ctx context.Context, p Principal, name string) (Tool, bool) {
	for _, t := range r.tools(ctx, p) {
		if t.Name == name {
			return t, true
		}
	}
	return Tool{}, false
}

func (r *Registry) call(ctx context.Context, p Principal, t Tool, found bool, args json.RawMessage) (Result, error) {
	if !found {
		return Result{}, ErrUnknownTool
	}
	if err := t.Input.Validate(args); err != nil {
		return Result{}, err
	}
	if r.run == nil {
		return Result{}, errors.New("mcp: no dispatcher")
	}
	if t.Before != nil {
		stop, err := t.Before(ctx, p, args)
		if err != nil {
			return Result{}, err
		}
		if stop != nil {
			return Fit(*stop, r.cfg.MaxResponseBytes, ""), nil
		}
	}
	res, err := r.run(ctx, p, t, args)
	if err != nil {
		return Result{}, err
	}
	if t.After != nil && !res.IsError {
		res = t.After(res, args, r.cfg.MaxResponseBytes)
	}
	return Fit(res, r.cfg.MaxResponseBytes, t.Rows), nil
}

// outcome files an answer under ok, refused or error.
func outcome(res Result, err error) string {
	var bad *ArgsError
	switch {
	case errors.Is(err, ErrUnknownTool), errors.As(err, &bad):
		return OutcomeRefused
	case err != nil:
		return OutcomeError
	case !res.IsError:
		return OutcomeOK
	case res.Status >= 500:
		return OutcomeError
	}
	return OutcomeRefused
}

// audit is what the trail keeps of a call's arguments: every name, and the
// value of the ones t marks. Names come from the caller, so they are counted
// and cut.
func audit(t Tool, args json.RawMessage) ([]string, map[string]string) {
	var in map[string]json.RawMessage
	if json.Unmarshal(args, &in) != nil {
		return nil, nil
	}
	names := make([]string, 0, len(in))
	for name := range in {
		names = append(names, cut(name, maxAuditName))
	}
	sort.Strings(names)
	if len(names) > maxAuditArgs {
		names = names[:maxAuditArgs]
	}
	var kept map[string]string
	for _, name := range t.Audit {
		var v string
		if raw, ok := in[name]; ok && json.Unmarshal(raw, &v) == nil {
			if kept == nil {
				kept = map[string]string{}
			}
			kept[name] = cut(v, maxAuditValue)
		}
	}
	return names, kept
}

// cut is s held to max bytes, on a character boundary.
func cut(s string, max int) string {
	if len(s) <= max {
		return s
	}
	for max > 0 && !utf8.RuneStart(s[max]) {
		max--
	}
	return s[:max]
}
