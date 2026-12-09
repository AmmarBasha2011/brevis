#!/usr/bin/env bash
# A model in front of the local /mcp: Claude Code, headless, with the stack's
# MCP tools and NOTHING else -- no shell, no files, no other MCP server -- so
# whatever it answers came through /mcp. Run it with:
#
#     make mcp-ask Q="which workflows are failing?"
#
# It uses your own Claude Code login; no API key is read or written here.
set -euo pipefail
cd "$(dirname "$0")/../.."
. examples/mcp/lib.sh

Q="${1:-}"
[ -n "$Q" ] || { echo 'ask something: make mcp-ask Q="how many rows does each table have?"' >&2; exit 1; }
command -v claude >/dev/null || { echo "Claude Code is not installed (https://claude.com/claude-code); or connect any MCP client: see examples/mcp/README.md" >&2; exit 1; }

mcp_token
mcp_warn_writable

# The client's configuration holds the token, so it is a file of this run:
# mode 600, removed on the way out, and never an argument a `ps` would show.
config=$(mktemp)
trap 'rm -f "$config"' EXIT
(umask 177; cat >| "$config" <<JSON
{"mcpServers":{"brevis-local":{"type":"http","url":"$URL/mcp","headers":{"Authorization":"Bearer $BREVIS_MCP_TOKEN"}}}}
JSON
)

echo >&2
asked=$(date -u +%Y-%m-%dT%H:%M:%SZ)
claude -p "$Q" \
  --mcp-config "$config" --strict-mcp-config \
  --tools "" --allowedTools "mcp__brevis-local" \
  ${MODEL:+--model "$MODEL"}

echo >&2
echo "what it called (the API's audit lines since the question):" >&2
docker compose logs --since "$asked" api 2>/dev/null | grep 'mcp call' \
  | sed -E 's/.*(tool=[a-z0-9_]+).*(outcome=[a-z]+) (ms=[0-9]+).*/  \1 \2 \3/' >&2 || true
