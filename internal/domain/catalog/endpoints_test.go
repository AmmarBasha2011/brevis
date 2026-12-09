package catalog

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const goodEndpoints = `{
  "version": 1, "kind": "endpoints", "name": "metrics-api",
  "connection": "warehouse", "dialect": "postgres",
  "cache": {"type": "redis", "addr_from": "CACHE_ADDR", "ttl": "6h0m0s", "max_entry": 4194304},
  "endpoints": [{
    "name": "clicks", "path": "/v1/clicks", "tenant": "key",
    "params": [{"name": "period", "type": "period", "default": "last_7_days"},
               {"name": "order", "type": "enum", "values": ["asc", "desc"]}],
    "limits": {"timeout": "10s", "max_rows": 500, "max_bytes_billed": 1073741824},
    "reads": ["postgres://analytics/marts/clicks_daily"],
    "notes": {"": "Clicks per day."}
  }],
  "notes": {"cache": "Kept until the model is rebuilt."}
}`

func TestAGoodEndpointsManifestIsRead(t *testing.T) {
	m, err := ParseEndpoints([]byte(goodEndpoints))
	if err != nil {
		t.Fatal(err)
	}
	if m.Name != "metrics-api" || len(m.Endpoints) != 1 || m.Endpoints[0].Reads[0] != "postgres://analytics/marts/clicks_daily" {
		t.Errorf("read %+v", m)
	}
}

// REFUSED WHOLE, naming where, and never repeating a credential: a console
// showing half an API, or a log line holding a password, are both worse
// than a publish that failed.
func TestABadEndpointsManifestIsRefusedWhole(t *testing.T) {
	for name, c := range map[string]struct{ from, to, says string }{
		"another kind":                        {`"kind": "endpoints"`, `"kind": "gateway-manifest"`, "kind"},
		"a version it does not read":          {`"version": 1`, `"version": 2`, "version 2"},
		"no name":                             {`"name": "metrics-api"`, `"name": ""`, "names no API"},
		"an unversioned path":                 {`"path": "/v1/clicks"`, `"path": "clicks"`, "path"},
		"a target with a credential":          {`"postgres://analytics/marts/clicks_daily"`, `"postgres://u:pw@h/analytics/marts/x"`, "target"},
		"a note with a token":                 {`"Clicks per day."`, `"the key is ghp_0123456789abcdefghijklmnopqrstuv"`, "credential"},
		"a default with a token":              {`"default": "last_7_days"`, `"default": "ghp_0123456789abcdefghijklmnopqrstuv"`, "credential"},
		"a tenant it does not know":           {`"tenant": "key"`, `"tenant": "maybe"`, "tenant"},
		"a cache variable holding an address": {`"addr_from": "CACHE_ADDR"`, `"addr_from": "redis://:pw@h:6379"`, "addr_from"},
		"an endpoint twice":                   {`"endpoints": [{`, `"endpoints": [{"name": "clicks", "path": "/v1/other", "tenant": "none", "params": [], "limits": {}, "reads": []}, {`, "twice"},
	} {
		raw := strings.Replace(goodEndpoints, c.from, c.to, 1)
		_, err := ParseEndpoints([]byte(raw))
		if err == nil || !strings.Contains(err.Error(), c.says) {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if strings.Contains(err.Error(), "ghp_") || strings.Contains(err.Error(), ":pw@") {
			t.Errorf("%s: the error repeats the credential: %v", name, err)
		}
	}
}

// THE REAL MANIFEST PARSES. The engine reads `brevis-sql-api describe`'s
// output without importing the sql module, so the two can drift apart in
// silence -- a field renamed on one side is a publish refused in
// production. This reads the golden file the sql module's own test writes.
func TestTheManifestDescribeWritesIsOneTheEngineAccepts(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "sql", "internal", "api", "testdata", "describe", "manifest.golden.json"))
	if err != nil {
		t.Fatal(err)
	}
	m, err := ParseEndpoints(raw)
	if err != nil {
		t.Fatalf("the engine refuses describe's own manifest: %v", err)
	}
	if len(m.Endpoints) == 0 || len(m.Endpoints[0].Reads) == 0 || len(m.Endpoints[0].Params) == 0 {
		t.Errorf("parsed, but read nothing: %+v", m)
	}
}

// AN ENDPOINT MAY SAY IT IS A TOOL, and a parameter what it is. Both are free
// text an agent will read, so both are held to the rules of a note; a
// manifest without them is the one every API printed before, and still read.
func TestAnEndpointsManifestCarriesItsMCPBlock(t *testing.T) {
	with := strings.Replace(goodEndpoints, `"notes": {"": "Clicks per day."}`,
		`"notes": {"": "Clicks per day."}, "mcp": {"description": "Clicks per day for one campaign."}`, 1)
	with = strings.Replace(with, `"values": ["asc", "desc"]`, `"values": ["asc", "desc"], "description": "Newest or oldest first."`, 1)
	m, err := ParseEndpoints([]byte(with))
	if err != nil {
		t.Fatal(err)
	}
	e := m.Endpoints[0]
	if e.MCP == nil || e.MCP.Description != "Clicks per day for one campaign." || e.Params[1].Description != "Newest or oldest first." {
		t.Errorf("read %+v", e)
	}
	if old, err := ParseEndpoints([]byte(goodEndpoints)); err != nil || old.Endpoints[0].MCP != nil {
		t.Errorf("a manifest with no block: %v, mcp %+v", err, old.Endpoints[0].MCP)
	}
	for name, c := range map[string]struct{ from, to, says string }{
		"a block with no description":  {`"Clicks per day for one campaign."`, `"  "`, "no description"},
		"a description with a token":   {`"Clicks per day for one campaign."`, `"use ghp_0123456789abcdefghijklmnopqrstuv"`, "credential"},
		"a description too long":       {`"Clicks per day for one campaign."`, `"` + strings.Repeat("a", 1025) + `"`, "over 1024"},
		"a parameter's with a token":   {`"Newest or oldest first."`, `"ghp_0123456789abcdefghijklmnopqrstuv"`, "credential"},
		"a parameter's too long":       {`"Newest or oldest first."`, `"` + strings.Repeat("a", 257) + `"`, "over 256"},
		"a parameter's with a control": {`"Newest or oldest first."`, `"a\u0007b"`, "control character"},
	} {
		_, err := ParseEndpoints([]byte(strings.Replace(with, c.from, c.to, 1)))
		if err == nil || !strings.Contains(err.Error(), c.says) || strings.Contains(err.Error(), "ghp_") {
			t.Errorf("%s: %v", name, err)
		}
	}
}
