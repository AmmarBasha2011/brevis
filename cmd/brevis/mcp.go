package main

import (
	"brevis.sh/brevis/internal/config"
	"brevis.sh/brevis/internal/mcp"
)

// loadMCP reads mcp.yml when BREVIS_MCP_FILE names one. No variable is no
// /mcp at all: nil, and the route answers 404.
//
// A FILE THAT IS WRONG STOPS THE ENGINE, as a half-configured credential
// does: an operator who wrote `sql: true` believes agents can query, and one
// who wrote `trigger: false` believes they cannot fire a workflow. Serving
// with a default instead would make one of those beliefs false in silence.
func loadMCP(cfg config.Config) (*mcp.Config, error) {
	if cfg.MCPFile == "" {
		return nil, nil
	}
	c, err := mcp.LoadConfig(cfg.MCPFile)
	if err != nil {
		return nil, err
	}
	if err := c.Check(mcp.Deps{SQLServeURL: cfg.SQLServeURL, EndpointsURLs: cfg.EndpointsURLs, GatewayURLs: cfg.GatewayURLs}); err != nil {
		return nil, err
	}
	return c, nil
}

// mcpGroupsOn is the groups mcp.yml turns on, for the line the engine logs at
// start.
func mcpGroupsOn(c *mcp.Config) []string {
	on := []string{}
	for _, g := range mcp.Groups {
		if c.On(g) {
			on = append(on, string(g))
		}
	}
	return on
}

// mcpInstance names this process among the engine's replicas on the Tokens
// page: the pod's name in Kubernetes.
func mcpInstance(hostname func() (string, error)) string {
	host, err := hostname()
	if err != nil || host == "" {
		return "engine"
	}
	return host
}
