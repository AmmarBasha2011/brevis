// Package mcp is the engine's Model Context Protocol endpoint, without the
// engine: the protocol (one POST, JSON-RPC 2.0, no session and no stream), the
// tokens, the tools' registry and the file that turns groups of them on. It
// imports nothing of the API, so what an agent may ask is decided here and
// tested alone; internal/api hands it the tools and dispatches their calls.
package mcp

import (
	"errors"
	"fmt"
	"slices"
)

// Group is a set of tools that is turned on, and given to a token, as one.
type Group string

// The groups. A token's scopes are these names, and so are the keys under
// `tools:` in the MCP file: one vocabulary for what an installation offers and
// what an agent may do.
const (
	GroupWorkflows Group = "workflows"
	GroupRuns      Group = "runs"
	GroupCatalog   Group = "catalog"
	GroupStreams   Group = "streams"
	GroupEndpoints Group = "endpoints"
	GroupSQL       Group = "sql"
	GroupSQLWrite  Group = "sql_write"
	GroupTrigger   Group = "trigger"
	GroupSchedule  Group = "schedule"
	GroupIngest    Group = "ingest"
)

// Groups is every group, in the order they are shown: what reads first, what
// acts last.
var Groups = []Group{
	GroupWorkflows, GroupRuns, GroupCatalog, GroupStreams, GroupEndpoints,
	GroupSQL, GroupSQLWrite, GroupTrigger, GroupSchedule, GroupIngest,
}

// errNoScope and the like say why a scope list is refused. The caller answers
// one code for all of them; the difference is for a log and a test.
var (
	errNoScope       = errors.New("no scope")
	errWriteNeedsSQL = errors.New("sql_write needs sql")
)

// CheckScopes answers a token's scopes in the groups' order, or why they are
// not a token's: none, one that is not a group, one twice, or writing through
// SQL without reading through it -- a write nobody could look at first.
func CheckScopes(scopes []string) ([]string, error) {
	if len(scopes) == 0 {
		return nil, errNoScope
	}
	seen := map[Group]bool{}
	for _, s := range scopes {
		g := Group(s)
		if !slices.Contains(Groups, g) {
			return nil, fmt.Errorf("unknown scope %q", s)
		}
		if seen[g] {
			return nil, fmt.Errorf("scope %q twice", s)
		}
		seen[g] = true
	}
	if seen[GroupSQLWrite] && !seen[GroupSQL] {
		return nil, errWriteNeedsSQL
	}
	out := make([]string, 0, len(scopes))
	for _, g := range Groups {
		if seen[g] {
			out = append(out, string(g))
		}
	}
	return out, nil
}
