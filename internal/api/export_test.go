package api

import (
	"log/slog"
	"net/http"

	"brevis.sh/brevis/internal/mcp"
)

// MCPDispatcherOver is the MCP dispatcher over routes of a test's own, so the
// dispatch is tested apart from what any real route does.
func MCPDispatcherOver(mux *http.ServeMux, log *slog.Logger) mcp.Dispatcher {
	u := &UI{mux: mux, log: log}
	return u.mcpDispatch
}

// MCPRoutesRegistered is the check Registrar makes of the tool tables.
var MCPRoutesRegistered = mcpRoutesRegistered

// MCPStaticTools is every tool the engine registers, whatever mcp.yml says.
func MCPStaticTools() []mcp.Tool { return (&UI{}).mcpStaticTools() }

// MCPEndpointTool is the tool one published endpoint is.
var MCPEndpointTool = mcpEndpointTool

// MCPIngestRoute is the route every ingest tool calls.
const MCPIngestRoute = mcpIngestRoute

// WithLogger swaps the UI's logger, for a test that reads what was logged.
func (u *UI) WithLogger(log *slog.Logger) *UI {
	u.log = log
	return u
}

// MCPNoTool is every GET the engine decided an agent has no tool for.
var MCPNoTool = mcpNoTool
