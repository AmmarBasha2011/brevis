#!/usr/bin/env bash
# /mcp end to end against the local stack, by hand: mint an mcp token and
# speak the protocol with it. Run it with `make mcp-demo`. To put a model in
# front of the same tools, `make mcp-ask`.
set -euo pipefail
cd "$(dirname "$0")/../.."
. examples/mcp/lib.sh

echo "1. a token"
mcp_token

echo; echo "2. initialize"
mcp_rpc initialize '{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"mcp-demo","version":"0"}}'

echo; echo "3. tools/list: only what this token's scopes and the served mcp.yml both allow"
tools=$(mcp_rpc tools/list)
printf '%s\n' "$tools" | tr ',' '\n' | sed -n 's/.*"name":"\([a-z_]*\)".*/   \1/p'

echo; echo "4. tools/call list_workflows"
mcp_rpc tools/call '{"name":"list_workflows","arguments":{}}'

if printf '%s' "$tools" | grep -q '"name":"sql_tree"'; then
  echo; echo "5. tools/call sql_tree: the connections, and the first one's tables"
  mcp_rpc tools/call '{"name":"sql_tree","arguments":{}}'
  mcp_warn_writable
else
  echo; echo "5. no sql tools: this stack serves mcp.yml, with no SQL service behind it (make up-data)"
fi

echo; echo "6. a tool that does not exist for this token"
mcp_rpc tools/call '{"name":"trigger_run","arguments":{}}'

echo; echo "7. no token"
curl -s -o /dev/null -w '  -> HTTP %{http_code}\n' "$URL/mcp" -H 'Content-Type: application/json' \
  -d '{"jsonrpc":"2.0","id":1,"method":"tools/list"}'

cat <<TXT

Ask a model, with these tools and nothing else:

  make mcp-ask Q="how many orders are in the warehouse, and which workflow wrote them?"

Or connect your own client with the same token:

  export BREVIS_MCP_TOKEN=\$(cat $TOKEN_FILE)
  claude mcp add --transport http brevis-local $URL/mcp \\
    --header "Authorization: Bearer \$BREVIS_MCP_TOKEN"

Every call is one \`mcp call\` line in the API's log, a query with its statement:

  docker compose logs api | grep 'mcp call'
TXT
