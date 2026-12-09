package api_test

import (
	"testing"

	"brevis.sh/brevis/internal/infrastructure/postgres"
	"brevis.sh/brevis/internal/metrics"
)

// The collector files the engine's token traffic under metrics.EngineOwner and
// the Tokens page looks it up under the token's own owner: the two are one
// name or an mcp token's row never shows its use.
func TestTheEnginesTokenTrafficIsFiledUnderItsTokensOwner(t *testing.T) {
	if metrics.EngineOwner != postgres.MCPOwner {
		t.Fatalf("collector owner %q, token owner %q", metrics.EngineOwner, postgres.MCPOwner)
	}
}
