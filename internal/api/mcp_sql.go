package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"brevis.sh/brevis/internal/mcp"
	"brevis.sh/brevis/web/pages"
)

// mcpSQLTools are the workbench's doors as tools: what the console's SQL
// screen asks of `brevis-sql serve`, an agent asks the same way. The engine
// neither runs nor reads the SQL; the service's guard (read-only unless the
// operator named the connection in BREVIS_SQL_SERVE_WRITES) is the guard.
//
// ONE RULE IS THE ENGINE'S, and it is about the token, not the text: a
// statement reaches a connection that accepts writes only for a token with
// the sql_write scope, with sql_write on in mcp.yml. See mcpSQLWriteGuard.
func (u *UI) mcpSQLTools() []mcp.Tool {
	target := func(what string) *mcp.Schema {
		return &mcp.Schema{Type: "string", Description: what, MaxLength: 500}
	}
	statement := &mcp.Schema{Type: "string", Description: "One SQL statement, in the connection's own dialect.", MaxLength: statementCeiling}
	return []mcp.Tool{
		{
			Name:  "sql_tree",
			Group: mcp.GroupSQL,
			Description: "List what can be queried: `connections` (each with the `target` to pass to the other sql tools " +
				"and whether it is `queryable`) and the `tree` of one of them, its schemas and their tables. " +
				"With no `target` the tree is the first queryable connection's; the answer's `target` says which. " +
				"`tree.writable` says statements on that connection may change data; `tree.cut` says the list is partial.",
			Input: &mcp.Schema{Type: "object", Properties: map[string]*mcp.Schema{
				"target": target("A connection's target, from `connections`. Omit it to start."),
			}},
			Route: mcp.Route{Method: "GET", Path: "/api/sql/state", Query: []string{"target"}},
		},
		{
			Name:        "sql_describe",
			Group:       mcp.GroupSQL,
			Description: "List the columns of one table, with their types. Call it before writing a query against a table you have not seen.",
			Input: &mcp.Schema{Type: "object", Required: []string{"target", "schema", "name"}, Properties: map[string]*mcp.Schema{
				"target": target("The connection's target, from sql_tree."),
				"schema": {Type: "string", Description: "The table's schema (a dataset, on BigQuery).", MaxLength: 300},
				"name":   {Type: "string", Description: "The table's name.", MaxLength: 300},
			}},
			Route: mcp.Route{Method: "GET", Path: "/api/sql/describe", Query: []string{"target", "schema", "name"}},
		},
		{
			Name:  "sql_query",
			Group: mcp.GroupSQL,
			Description: "Run one SQL statement on a connection and get its `columns` and `rows`. The service returns at most " +
				"`limit` rows and says `truncated` when there were more, so select only the columns you need, aggregate in " +
				"SQL and use LIMIT. A connection is read-only unless its operator opened it to writes; a refusal comes back " +
				"with its reason in `detail`.",
			Input: &mcp.Schema{Type: "object", Required: []string{"target", "q"}, Properties: map[string]*mcp.Schema{
				"target": target("The connection's target, from sql_tree."),
				"q":      statement,
			}},
			Route:    mcp.Route{Method: "POST", Path: "/api/sql/run", Body: []string{"target", "q"}},
			Audit:    []string{"q"},
			Rows:     "rows",
			Before:   u.mcpSQLWriteGuard,
			HintsFor: u.mcpSQLQueryHints,
		},
		{
			Name:  "sql_cost",
			Group: mcp.GroupSQL,
			Description: "Estimate what a statement would cost, without running it: `state` is priced, refused or unpriced, " +
				"`bytes` what it would read. A warehouse that does not price answers `{\"status\":204}`: there is nothing to estimate.",
			Input: &mcp.Schema{Type: "object", Required: []string{"target", "q"}, Properties: map[string]*mcp.Schema{
				"target": target("The connection's target, from sql_tree."),
				"q":      statement,
			}},
			Route: mcp.Route{Method: "POST", Path: "/api/sql/cost", Body: []string{"target", "q"}},
			Audit: []string{"q"},
		},
	}
}

// mcpSQLMayWrite is whether p's statements may reach a connection that
// accepts writes: the group on in the file AND the scope on the token.
func (u *UI) mcpSQLMayWrite(p mcp.Principal) bool {
	return u.mcpConfig != nil && u.mcpConfig.On(mcp.GroupSQLWrite) && p.Has(mcp.GroupSQLWrite)
}

// mcpSQLQueryHints: sql_query only reads for a token that cannot write, and
// may destroy for one that can.
func (u *UI) mcpSQLQueryHints(p mcp.Principal) mcp.Hints {
	if u.mcpSQLMayWrite(p) {
		return mcp.Hints{Destructive: true}
	}
	return mcp.Hints{ReadOnly: true, Idempotent: true}
}

// mcpSQLWriteGuard keeps a token without sql_write off a connection that
// accepts writes.
//
// BY THE TARGET, NEVER BY THE TEXT. The engine does not parse SQL, so it
// cannot tell a SELECT from a DELETE and does not try: on a writable
// connection every statement of such a token is refused, the reads too. The
// service says which connections those are, with the tree.
//
// A CONNECTION THAT CANNOT BE ASKED IS REFUSED, not assumed read-only: the
// one answer that would let a write through is the one nobody gave.
func (u *UI) mcpSQLWriteGuard(ctx context.Context, p mcp.Principal, args json.RawMessage) (*mcp.Result, error) {
	if u.mcpSQLMayWrite(p) {
		return nil, nil
	}
	var in struct {
		Target string `json:"target"`
	}
	_ = json.Unmarshal(args, &in)
	target := strings.TrimSpace(in.Target)
	if u.preview == nil || !u.preview.Configured() || target == "" {
		return nil, nil // the route answers these itself
	}
	// A target the catalog does not know is the route's 404, as for the
	// console: asking the service about it would let a guess probe what
	// connections it holds.
	if u.catalog != nil {
		if entries, err := u.catalog.Catalog(ctx); err == nil && !pages.BuildSQL(entries).Knows(target) {
			return nil, nil
		}
	}
	refuse := func(code string) (*mcp.Result, error) {
		text, _ := json.Marshal(map[string]string{"error": code, "target": target})
		return &mcp.Result{Text: string(text), IsError: true, Status: http.StatusForbidden}, nil
	}
	objs, err := u.preview.Objects(ctx, target)
	switch {
	case err != nil:
		return refuse("sql_target_unverified")
	case objs.Writable:
		return refuse("sql_write_not_allowed")
	}
	return nil, nil
}
