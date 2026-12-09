package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"sync"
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
		out = append(out, Listed{Name: t.Name, Description: t.Description, InputSchema: schema,
			Annotations: Annotations{ReadOnly: h.ReadOnly, Destructive: h.Destructive, Idempotent: h.Idempotent}})
	}
	return out
}

// Call runs the tool name for p. A tool p cannot reach is ErrUnknownTool,
// the answer of one that does not exist.
func (r *Registry) Call(ctx context.Context, p Principal, name string, args json.RawMessage) (Result, error) {
	for _, t := range r.tools(ctx, p) {
		if t.Name != name {
			continue
		}
		if err := t.Input.Validate(args); err != nil {
			return Result{}, err
		}
		if r.run == nil {
			return Result{}, errors.New("mcp: no dispatcher")
		}
		res, err := r.run(ctx, p, t, args)
		if err != nil {
			return Result{}, err
		}
		return Fit(res, r.cfg.MaxResponseBytes, t.Rows), nil
	}
	return Result{}, ErrUnknownTool
}
