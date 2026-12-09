package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"brevis.sh/brevis/internal/config"
)

func mcpFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "mcp.yml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// NO VARIABLE, NO /mcp: nothing is read and nothing is an error.
func TestWithoutBrevisMCPFileThereIsNoMCP(t *testing.T) {
	c, err := loadMCP(config.Config{})
	if c != nil || err != nil {
		t.Errorf("loadMCP = %v, %v; want nothing and no error", c, err)
	}
}

func TestAValidMCPFileIsLoaded(t *testing.T) {
	c, err := loadMCP(config.Config{MCPFile: mcpFile(t, "name: acme\ntools:\n  runs: true\n  workflows: true\n")})
	if err != nil {
		t.Fatal(err)
	}
	if c.Name != "acme" || strings.Join(mcpGroupsOn(c), ",") != "workflows,runs" {
		t.Errorf("name %q, groups %v", c.Name, mcpGroupsOn(c))
	}
}

// THE ENGINE DOES NOT START ON A FILE IT CANNOT HONOR: a path that is not
// there, a key it does not know, and a group whose service is not configured.
func TestAnMCPFileTheEngineCannotHonorStopsTheStart(t *testing.T) {
	for name, c := range map[string]struct {
		cfg  config.Config
		want string
	}{
		"a missing file": {config.Config{MCPFile: filepath.Join(t.TempDir(), "absent.yml")}, "absent.yml"},
		"an unknown key": {config.Config{MCPFile: mcpFile(t, "name: acme\ntool:\n  runs: true\n")}, `unknown key "tool"`},
		"sql with no SQL service": {config.Config{MCPFile: mcpFile(t, "name: acme\ntools:\n  sql: true\n")},
			"BREVIS_SQL_SERVE_URL"},
		"endpoints with no address": {config.Config{MCPFile: mcpFile(t, "name: acme\ntools:\n  endpoints: true\n"), SQLServeURL: "http://sql:8080"},
			"BREVIS_ENDPOINTS_URLS"},
	} {
		got, err := loadMCP(c.cfg)
		if err == nil || got != nil {
			t.Errorf("%s: loaded %v; want the start refused", name, got)
			continue
		}
		if !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %q; want it to say %q", name, err, c.want)
		}
	}
	ok, err := loadMCP(config.Config{MCPFile: mcpFile(t, "name: acme\ntools:\n  sql: true\n  endpoints: true\n"),
		SQLServeURL: "http://sql:8080", EndpointsURLs: "api=http://api:8080"})
	if err != nil || ok == nil {
		t.Errorf("with both services configured: %v", err)
	}
}

func TestTheMCPInstanceIsTheHostname(t *testing.T) {
	if got := mcpInstance(func() (string, error) { return "brevis-api-7f9", nil }); got != "brevis-api-7f9" {
		t.Errorf("instance = %q", got)
	}
	if got := mcpInstance(func() (string, error) { return "", errors.New("no hostname") }); got != "engine" {
		t.Errorf("instance = %q; want a name even when the host cannot be read", got)
	}
}
