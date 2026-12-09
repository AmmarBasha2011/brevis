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
func MCPStaticTools() []mcp.Tool { return mcpReadTools() }
