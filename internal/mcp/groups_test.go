package mcp_test

import (
	"strings"
	"testing"

	"brevis.sh/brevis/internal/mcp"
)

// A TOKEN'S SCOPES ARE GROUPS THAT EXIST, each once, and writing through SQL
// is asked on top of reading through it.
func TestScopesAreKnownGroupsEachOnce(t *testing.T) {
	got, err := mcp.CheckScopes([]string{"workflows", "runs", "sql_write", "sql"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, ",") != "workflows,runs,sql,sql_write" {
		t.Errorf("scopes = %v; want them in the order the groups are declared", got)
	}
	for name, in := range map[string][]string{
		"none":                 {},
		"an unknown group":     {"runs", "tokens"},
		"a group twice":        {"runs", "runs"},
		"sql_write alone":      {"sql_write"},
		"an empty name":        {""},
		"a name with a space":  {"runs "},
		"a group in uppercase": {"Runs"},
	} {
		if got, err := mcp.CheckScopes(in); err == nil {
			t.Errorf("%s: accepted as %v", name, got)
		}
	}
}
