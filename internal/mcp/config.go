package mcp

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// The bounds and the default of limits.max_response_bytes.
const (
	MinResponseBytes     = 16 << 10
	MaxResponseBytes     = 1 << 20
	DefaultResponseBytes = 256 << 10
)

// Config is mcp.yml: what the operator lets /mcp serve.
type Config struct {
	// Name is serverInfo.name; Instructions goes in initialize.
	Name, Instructions string
	// MaxResponseBytes is the most one tool's answer may weigh.
	MaxResponseBytes int
	on               map[Group]bool
}

// On is whether the file turns group g on. A group it does not name is off.
func (c *Config) On(g Group) bool { return c.on[g] }

// Deps is what the engine has that a group needs to work.
type Deps struct {
	// SQLServeURL is BREVIS_SQL_SERVE_URL; EndpointsURLs is BREVIS_ENDPOINTS_URLS.
	SQLServeURL, EndpointsURLs string
	// GatewayURLs is BREVIS_GATEWAY_URLS.
	GatewayURLs string
}

// Check refuses a group that is on and cannot work in this engine, naming the
// variable that is missing.
func (c *Config) Check(d Deps) error {
	if c.On(GroupSQL) && d.SQLServeURL == "" {
		return errors.New("mcp.yml: tools.sql: needs BREVIS_SQL_SERVE_URL, which is not set")
	}
	if c.On(GroupEndpoints) && d.EndpointsURLs == "" {
		return errors.New("mcp.yml: tools.endpoints: needs BREVIS_ENDPOINTS_URLS, which is not set")
	}
	if c.On(GroupIngest) && d.GatewayURLs == "" {
		return errors.New("mcp.yml: tools.ingest: needs BREVIS_GATEWAY_URLS, which is not set")
	}
	return nil
}

// LoadConfig reads the file at path.
func LoadConfig(path string) (*Config, error) {
	data, err := os.ReadFile(path) // #nosec G304 -- BREVIS_MCP_FILE, the operator's own setting
	if err != nil {
		return nil, fmt.Errorf("mcp.yml: reading %s: %w", path, err)
	}
	return ParseConfig(data)
}

// ParseConfig reads mcp.yml STRICTLY: an unknown key, an unknown group or a
// value of the wrong kind is an error that names the key. A typo in a switch
// must never read as "off", nor as "on".
func ParseConfig(data []byte) (*Config, error) {
	bad := func(format string, a ...any) (*Config, error) {
		return nil, fmt.Errorf("mcp.yml: "+format, a...)
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var root map[string]yaml.Node
	if err := dec.Decode(&root); err != nil && !errors.Is(err, io.EOF) {
		return bad("%s", yamlCause(err))
	}
	var more yaml.Node
	if err := dec.Decode(&more); !errors.Is(err, io.EOF) {
		return bad("must be one document")
	}

	c := &Config{MaxResponseBytes: DefaultResponseBytes, on: map[Group]bool{}}
	for key, node := range root {
		switch key {
		case "name":
			if node.Kind != yaml.ScalarNode {
				return bad("name: must be text")
			}
			c.Name = strings.TrimSpace(node.Value)
		case "instructions":
			if node.Kind != yaml.ScalarNode {
				return bad("instructions: must be text")
			}
			c.Instructions = strings.TrimSpace(node.Value)
		case "tools":
			if node.Tag == "!!null" {
				// `tools:` with every group commented out: none is on.
				continue
			}
			var tools map[string]yaml.Node
			if node.Kind != yaml.MappingNode || node.Decode(&tools) != nil {
				return bad("tools: must be a mapping of group to true or false")
			}
			for name, v := range tools {
				if !knownGroup(name) {
					return bad("tools.%s: unknown group; the groups are %s", name, groupNames())
				}
				var on bool
				if v.Kind != yaml.ScalarNode || v.Tag != "!!bool" || v.Decode(&on) != nil {
					return bad("tools.%s: must be true or false", name)
				}
				c.on[Group(name)] = on
			}
		case "limits":
			if node.Tag == "!!null" {
				continue
			}
			var limits map[string]yaml.Node
			if node.Kind != yaml.MappingNode || node.Decode(&limits) != nil {
				return bad("limits: must be a mapping")
			}
			for name, v := range limits {
				if name != "max_response_bytes" {
					return bad("limits.%s: unknown key", name)
				}
				n, ok := parseSize(v)
				if !ok {
					return bad("limits.max_response_bytes: must be a size in bytes, KiB or MiB, as in 256KiB")
				}
				if n < MinResponseBytes || n > MaxResponseBytes {
					return bad("limits.max_response_bytes: must be from 16KiB to 1MiB")
				}
				c.MaxResponseBytes = n
			}
		default:
			return bad("unknown key %q; the keys are name, instructions, tools and limits", key)
		}
	}
	if c.Name == "" {
		return bad("name: required")
	}
	if c.On(GroupSQLWrite) && !c.On(GroupSQL) {
		return bad("tools.sql_write: needs tools.sql to be true")
	}
	return c, nil
}

// yamlCause is a YAML error without the library's own prefix.
func yamlCause(err error) string {
	return strings.TrimPrefix(err.Error(), "yaml: ")
}

func knownGroup(name string) bool {
	for _, g := range Groups {
		if string(g) == name {
			return true
		}
	}
	return false
}

func groupNames() string {
	names := make([]string, len(Groups))
	for i, g := range Groups {
		names[i] = string(g)
	}
	return strings.Join(names, ", ")
}

// parseSize reads a count of bytes: a number, or one followed by KiB or MiB.
func parseSize(n yaml.Node) (int, bool) {
	if n.Kind != yaml.ScalarNode {
		return 0, false
	}
	s := strings.TrimSpace(n.Value)
	unit := 1
	switch {
	case strings.HasSuffix(s, "KiB"):
		unit, s = 1<<10, strings.TrimSuffix(s, "KiB")
	case strings.HasSuffix(s, "MiB"):
		unit, s = 1<<20, strings.TrimSuffix(s, "MiB")
	}
	v, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil || v < 0 || v > MaxResponseBytes {
		return 0, false
	}
	return v * unit, true
}
