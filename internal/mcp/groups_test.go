package mcp_test

import (
	"encoding/json"
	"os"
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

// The console's form offers one box per group, in this order, and says what each one allows: a group added
// here without its box and its sentence would be a scope nobody can grant.
func TestTheConsoleOffersEveryGroup(t *testing.T) {
	src, err := os.ReadFile("../../web/spa/src/api/tokens.ts")
	if err != nil {
		t.Fatal(err)
	}
	var quoted []string
	for _, g := range mcp.Groups {
		quoted = append(quoted, `"`+string(g)+`"`)
	}
	if want := "SCOPES = [" + strings.Join(quoted, ", ") + "]"; !strings.Contains(string(src), want) {
		t.Errorf("web/spa/src/api/tokens.ts does not declare %s", want)
	}

	raw, err := os.ReadFile("../../web/i18n/locales/en.json")
	if err != nil {
		t.Fatal(err)
	}
	var catalog map[string]any
	if err := json.Unmarshal(raw, &catalog); err != nil {
		t.Fatal(err)
	}
	for _, g := range mcp.Groups {
		if _, ok := catalog["tokens.scope."+string(g)]; !ok {
			t.Errorf("the catalog has no tokens.scope.%s", g)
		}
	}
}
