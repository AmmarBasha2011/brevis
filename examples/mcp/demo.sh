#!/usr/bin/env bash
# /mcp end to end against the local stack: sign in to the console, mint an mcp
# token, and speak the protocol with it. Run it with `make mcp-demo`.
#
# The token is kept in examples/mcp/.token (ignored by git, mode 600) so the
# next run, and your MCP client, use the same one.
set -euo pipefail
cd "$(dirname "$0")/../.."

URL="http://localhost:${BREVIS_API_PORT:-8080}"
TOKEN_FILE=examples/mcp/.token
SCOPES='["workflows","runs","catalog","streams"]'

# The console's login is this machine's own, never written in the repository.
[ -f .env.local ] || { echo "no .env.local: minting a token needs the console's login. Run: make up-data" >&2; exit 1; }
set -a; . ./.env.local; set +a

curl -sf "$URL/health" >/dev/null || { echo "the API is not up at $URL: run make up" >&2; exit 1; }

rpc() { # method [params]; prints the status line and the body
  local body="{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"$1\"${2:+,\"params\":$2}}"
  curl -s -w '\n  -> HTTP %{http_code}\n' "$URL/mcp" \
    -H "Authorization: Bearer $BREVIS_MCP_TOKEN" -H 'Content-Type: application/json' -d "$body"
}
status() { # the HTTP status of tools/list with the current token
  curl -s -o /dev/null -w '%{http_code}' "$URL/mcp" \
    -H "Authorization: Bearer ${BREVIS_MCP_TOKEN:-none}" -H 'Content-Type: application/json' \
    -d '{"jsonrpc":"2.0","id":1,"method":"tools/list"}'
}

case "$(status)" in
  404) echo "/mcp answers 404: this API has no BREVIS_MCP_FILE. Recreate it: make up" >&2; exit 1;;
esac

BREVIS_MCP_TOKEN=$(cat "$TOKEN_FILE" 2>/dev/null || true)
if [ -z "$BREVIS_MCP_TOKEN" ] || [ "$(status)" != 200 ]; then
  echo "1. sign in to the console and mint an mcp token"
  jar=$(mktemp); trap 'rm -f "$jar"' EXIT
  login=$(printf '{"user":"%s","password":"%s"}' "$BREVIS_AUTH_USER" "$BREVIS_LOCAL_PASSWORD")
  curl -sf -c "$jar" -o /dev/null "$URL/api/login" -H 'Content-Type: application/json' -d "$login" \
    || { echo "the console refused the login in .env.local; was the stack started without it? Run: make up" >&2; exit 1; }
  made=$(curl -sf -b "$jar" "$URL/api/tokens" -H 'Content-Type: application/json' \
    -d "{\"name\":\"mcp-demo $(date +%Y-%m-%dT%H:%M:%S)\",\"kind\":\"mcp\",\"scopes\":$SCOPES}")
  BREVIS_MCP_TOKEN=$(printf '%s' "$made" | sed -n 's/.*"secret":"\([^"]*\)".*/\1/p')
  [ -n "$BREVIS_MCP_TOKEN" ] || { echo "the console minted no token: $made" >&2; exit 1; }
  (umask 177; printf '%s\n' "$BREVIS_MCP_TOKEN" > "$TOKEN_FILE")
  echo "   kept in $TOKEN_FILE; it is on the console's Tokens page, where you revoke it"
  # The engine re-reads its token list on an unknown bearer at most once
  # every 2 seconds, and every 30 regardless: a new token is not instant.
  printf '   waiting for the engine to know it'
  for _ in $(seq 1 40); do [ "$(status)" = 200 ] && break; printf .; sleep 1; done
  echo
  [ "$(status)" = 200 ] || { echo "the token is still refused after 40 s; see: docker compose logs api" >&2; exit 1; }
else
  echo "1. using the token in $TOKEN_FILE"
fi

echo; echo "2. initialize"
rpc initialize '{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"mcp-demo","version":"0"}}'

echo; echo "3. tools/list: only what this token's scopes and mcp.yml both allow"
rpc tools/list

echo; echo "4. tools/call list_workflows"
rpc tools/call '{"name":"list_workflows","arguments":{}}'

echo; echo "5. a tool that does not exist for this token"
rpc tools/call '{"name":"run_sql","arguments":{}}'

echo; echo "6. no token"
curl -s -o /dev/null -w '  -> HTTP %{http_code}\n' "$URL/mcp" -H 'Content-Type: application/json' \
  -d '{"jsonrpc":"2.0","id":1,"method":"tools/list"}'

cat <<TXT

Connect a client with the same token:

  export BREVIS_MCP_TOKEN=\$(cat $TOKEN_FILE)
  claude mcp add --transport http brevis-local $URL/mcp \\
    --header "Authorization: Bearer \$BREVIS_MCP_TOKEN"

Every call above is one \`mcp call\` line in the API's log:

  docker compose logs api | grep 'mcp call'
TXT
