package mcp_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"brevis.sh/brevis/internal/mcp"
)

const fullConfig = `
name: brevis
instructions: |
  Prefer a declared endpoint over ad-hoc SQL.
tools:
  workflows: true
  runs: true
  catalog: true
  streams: true
  endpoints: true
  sql: true
  sql_write: false
  trigger: false
  schedule: false
  ingest: false
limits:
  max_response_bytes: 64KiB
`

// THE FILE IS THE OPERATOR'S SWITCHBOARD: the server's name, what it tells
// the agent, which groups of tools exist at all and how much one answer may
// weigh.
func TestConfigReadsTheWholeFile(t *testing.T) {
	c, err := mcp.ParseConfig([]byte(fullConfig))
	if err != nil {
		t.Fatal(err)
	}
	if c.Name != "brevis" || c.Instructions != "Prefer a declared endpoint over ad-hoc SQL." {
		t.Errorf("name %q, instructions %q", c.Name, c.Instructions)
	}
	var on []string
	for _, g := range mcp.Groups {
		if c.On(g) {
			on = append(on, string(g))
		}
	}
	if got := strings.Join(on, ","); got != "workflows,runs,catalog,streams,endpoints,sql" {
		t.Errorf("groups on = %s; want the six set to true", got)
	}
	if c.MaxResponseBytes != 64<<10 {
		t.Errorf("max_response_bytes = %d; want 64 KiB", c.MaxResponseBytes)
	}
}

// A group the file does not name is off, and the ceiling has a default: the
// smallest file that works is a name.
func TestConfigDefaultsToNoGroupAnd256KiB(t *testing.T) {
	c, err := mcp.ParseConfig([]byte("name: brevis\n"))
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range mcp.Groups {
		if c.On(g) {
			t.Errorf("%s is on in a file that names no group", g)
		}
	}
	if c.MaxResponseBytes != 256<<10 || c.Instructions != "" {
		t.Errorf("max_response_bytes = %d, instructions = %q; want 256 KiB and none", c.MaxResponseBytes, c.Instructions)
	}
}

// `tools:` and `limits:` left with nothing under them (every line commented
// out) are a file with no group on and the default ceiling, not a mistake.
func TestConfigTakesASectionWithNothingUnderIt(t *testing.T) {
	c, err := mcp.ParseConfig([]byte("name: brevis\ntools:\n  # runs: true\nlimits:\n"))
	if err != nil {
		t.Fatal(err)
	}
	if c.On(mcp.GroupRuns) || c.MaxResponseBytes != 256<<10 {
		t.Errorf("runs on = %v, max_response_bytes = %d", c.On(mcp.GroupRuns), c.MaxResponseBytes)
	}
}

func TestConfigReadsASizeInBytesKiBOrMiB(t *testing.T) {
	for in, want := range map[string]int{
		"16384":  16 << 10,
		"16KiB":  16 << 10,
		"512KiB": 512 << 10,
		"1MiB":   1 << 20,
		"1 MiB":  1 << 20,
	} {
		c, err := mcp.ParseConfig([]byte("name: brevis\nlimits:\n  max_response_bytes: " + in + "\n"))
		if err != nil {
			t.Errorf("%s: %v", in, err)
			continue
		}
		if c.MaxResponseBytes != want {
			t.Errorf("%s = %d bytes; want %d", in, c.MaxResponseBytes, want)
		}
	}
}

// A FILE THAT IS WRONG STOPS THE ENGINE, NAMING THE KEY: a typo in a switch
// must never read as "off", nor as "on".
func TestConfigRefusesNamingTheKey(t *testing.T) {
	for name, c := range map[string]struct{ file, want string }{
		"an unknown key":            {"name: brevis\nnmae: x\n", `unknown key "nmae"`},
		"an unknown group":          {"name: brevis\ntools:\n  workflow: true\n", `tools.workflow: unknown group`},
		"an unknown limit":          {"name: brevis\nlimits:\n  max_rows: 5\n", `limits.max_rows: unknown key`},
		"no name":                   {"tools:\n  runs: true\n", `name: required`},
		"an empty name":             {"name: \"  \"\n", `name: required`},
		"a name that is not text":   {"name: [a]\n", `name: must be text`},
		"a switch that is not bool": {"name: brevis\ntools:\n  runs: \"yes\"\n", `tools.runs: must be true or false`},
		"tools that is a list":      {"name: brevis\ntools: [runs]\n", `tools: must be a mapping`},
		"sql_write without sql":     {"name: brevis\ntools:\n  sql_write: true\n", `tools.sql_write: needs tools.sql`},
		"sql_write with sql off":    {"name: brevis\ntools:\n  sql: false\n  sql_write: true\n", `tools.sql_write: needs tools.sql`},
		"a limit too small":         {"name: brevis\nlimits:\n  max_response_bytes: 1KiB\n", `limits.max_response_bytes: must be from 16KiB to 1MiB`},
		"a limit too large":         {"name: brevis\nlimits:\n  max_response_bytes: 2MiB\n", `limits.max_response_bytes: must be from 16KiB to 1MiB`},
		"a limit that is no size":   {"name: brevis\nlimits:\n  max_response_bytes: lots\n", `limits.max_response_bytes: must be a size`},
		"a key said twice":          {"name: brevis\nname: other\n", `name`},
		"not YAML":                  {"name: [brevis\n", `mcp.yml`},
		"an empty file":             {"", `name: required`},
		"two documents":             {"name: brevis\n---\nname: other\n", `one document`},
	} {
		_, err := mcp.ParseConfig([]byte(c.file))
		if err == nil {
			t.Errorf("%s: accepted", name)
			continue
		}
		if !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %q; want it to say %q", name, err, c.want)
		}
	}
}

// A GROUP THAT CANNOT WORK IS REFUSED AT START, naming the variable that is
// missing: better than a tool that lists and then always fails.
func TestConfigRefusesAGroupTheEngineCannotServe(t *testing.T) {
	c, err := mcp.ParseConfig([]byte("name: brevis\ntools:\n  sql: true\n  endpoints: true\n  runs: true\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Check(mcp.Deps{SQLServeURL: "http://sql:8080", EndpointsURLs: "api=http://api:8080"}); err != nil {
		t.Errorf("with both set: %v", err)
	}
	err = c.Check(mcp.Deps{EndpointsURLs: "api=http://api:8080"})
	if err == nil || !strings.Contains(err.Error(), "tools.sql") || !strings.Contains(err.Error(), "BREVIS_SQL_SERVE_URL") {
		t.Errorf("sql without its service: %v; want tools.sql and BREVIS_SQL_SERVE_URL named", err)
	}
	err = c.Check(mcp.Deps{SQLServeURL: "http://sql:8080"})
	if err == nil || !strings.Contains(err.Error(), "tools.endpoints") || !strings.Contains(err.Error(), "BREVIS_ENDPOINTS_URLS") {
		t.Errorf("endpoints without their addresses: %v; want tools.endpoints and BREVIS_ENDPOINTS_URLS named", err)
	}
	off, _ := mcp.ParseConfig([]byte("name: brevis\ntools:\n  sql: false\n  runs: true\n"))
	if err := off.Check(mcp.Deps{}); err != nil {
		t.Errorf("a group that is off asks for nothing: %v", err)
	}
}

func TestConfigLoadsFromAPathAndNamesIt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mcp.yml")
	if err := os.WriteFile(path, []byte(fullConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := mcp.LoadConfig(path)
	if err != nil || c.Name != "brevis" {
		t.Fatalf("config = %+v, %v", c, err)
	}
	missing := filepath.Join(t.TempDir(), "absent.yml")
	if _, err := mcp.LoadConfig(missing); err == nil || !strings.Contains(err.Error(), missing) {
		t.Errorf("a missing file: %v; want the path named", err)
	}
}

// The example the docs point at is a file the engine takes.
func TestConfigTheExampleFileIsValid(t *testing.T) {
	if _, err := mcp.LoadConfig("testdata/mcp.yml"); err != nil {
		t.Fatal(err)
	}
}
