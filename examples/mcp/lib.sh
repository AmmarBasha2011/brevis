# Shared by demo.sh and ask.sh: where the local /mcp is, and a token for it.
# Sourced, with the repository's root as the working directory.

URL="http://localhost:${BREVIS_API_PORT:-8080}"
TOKEN_FILE=examples/mcp/.token
# Every group an agent on this stack may use. A scope whose group is off in
# the served mcp.yml reaches nothing, so asking for sql costs nothing on a
# stack without a SQL service.
SCOPES='["workflows","runs","catalog","streams","endpoints","sql"]'
# MCP_WRITE=1 is a second token, with sql_write as well: the only kind whose
# statements reach a connection the SQL service opened to writes
# (BREVIS_SQL_SERVE_WRITES). It can change data; it is asked for, never the
# default, and kept in a file of its own.
# MCP_OPERATE=1 is a third token: the reading scopes plus trigger, schedule
# and ingest, so it starts and cancels runs, pauses schedules and sends
# events to the streams that are tools. Asked for,
# never the default, and kept in a file of its own.
if [ "${MCP_OPERATE:-}" = 1 ]; then
  SCOPES='["workflows","runs","catalog","streams","endpoints","sql","trigger","schedule","ingest"]'
  TOKEN_FILE=examples/mcp/.token.operate
fi
if [ "${MCP_WRITE:-}" = 1 ]; then
  SCOPES='["workflows","runs","catalog","streams","endpoints","sql","sql_write"]'
  TOKEN_FILE=examples/mcp/.token.write
fi

mcp_status() { # the HTTP status of tools/list with the current token
  curl -s -o /dev/null -w '%{http_code}' "$URL/mcp" \
    -H "Authorization: Bearer ${BREVIS_MCP_TOKEN:-none}" -H 'Content-Type: application/json' \
    -d '{"jsonrpc":"2.0","id":1,"method":"tools/list"}'
}

# mcp_token leaves a live token in BREVIS_MCP_TOKEN: the one kept in
# $TOKEN_FILE (ignored by git, mode 600), or a new one minted with the
# console's login, which is this machine's own and never in the repository.
mcp_token() {
  curl -sf "$URL/health" >/dev/null || { echo "the API is not up at $URL: run make up-data" >&2; return 1; }
  case "$(mcp_status)" in
    404) echo "/mcp answers 404: this API has no BREVIS_MCP_FILE. Recreate it: make up" >&2; return 1;;
  esac
  BREVIS_MCP_TOKEN=$(cat "$TOKEN_FILE" 2>/dev/null || true)
  if [ -n "$BREVIS_MCP_TOKEN" ] && [ "$(mcp_status)" = 200 ]; then
    echo "using the token in $TOKEN_FILE" >&2
    return 0
  fi
  [ -f .env.local ] || { echo "no .env.local: minting a token needs the console's login. Run: make up-data" >&2; return 1; }
  set -a; . ./.env.local; set +a
  echo "signing in to the console and minting an mcp token" >&2
  local jar login made
  jar=$(mktemp)
  login=$(printf '{"user":"%s","password":"%s"}' "$BREVIS_AUTH_USER" "$BREVIS_LOCAL_PASSWORD")
  curl -sf -c "$jar" -o /dev/null "$URL/api/login" -H 'Content-Type: application/json' -d "$login" \
    || { rm -f "$jar"; echo "the console refused the login in .env.local; was the stack started without it? Run: make up" >&2; return 1; }
  made=$(curl -sf -b "$jar" "$URL/api/tokens" -H 'Content-Type: application/json' \
    -d "{\"name\":\"mcp-demo $(date +%Y-%m-%dT%H:%M:%S)\",\"kind\":\"mcp\",\"scopes\":$SCOPES}")
  rm -f "$jar"
  BREVIS_MCP_TOKEN=$(printf '%s' "$made" | sed -n 's/.*"secret":"\([^"]*\)".*/\1/p')
  [ -n "$BREVIS_MCP_TOKEN" ] || { echo "the console minted no token: $made" >&2; return 1; }
  (umask 177; printf '%s\n' "$BREVIS_MCP_TOKEN" >| "$TOKEN_FILE")
  echo "kept in $TOKEN_FILE; it is on the console's Tokens page, where you revoke it" >&2
  # The engine re-reads its token list on an unknown bearer at most once
  # every 2 seconds, and every 30 regardless: a new token is not instant.
  printf 'waiting for the engine to know it' >&2
  for _ in $(seq 1 40); do [ "$(mcp_status)" = 200 ] && break; printf . >&2; sleep 1; done
  echo >&2
  [ "$(mcp_status)" = 200 ] || { echo "the token is still refused after 40 s; see: docker compose logs api" >&2; return 1; }
}

mcp_rpc() { # method [params]; prints the body and the status
  local body="{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"$1\"${2:+,\"params\":$2}}"
  curl -s -w '\n  -> HTTP %{http_code}\n' "$URL/mcp" \
    -H "Authorization: Bearer $BREVIS_MCP_TOKEN" -H 'Content-Type: application/json' -d "$body"
}

# mcp_warn_writable says, before a question is asked, that this token's
# statements will be refused: the first connection accepts writes and the
# token has no sql_write. The engine decides by the connection, not by the
# statement, so a SELECT is refused there too.
mcp_warn_writable() {
  [ "${MCP_WRITE:-}" = 1 ] && return 0
  mcp_rpc tools/call '{"name":"sql_tree","arguments":{}}' | grep -q 'writable\\":true' || return 0
  cat >&2 <<TXT

NOTE: the SQL connection here accepts writes (your .env.local opens it; the
variable is the one docs/MCP.md names under "SQL"), and this token has no
sql_write scope, so every statement on it is refused with
sql_write_not_allowed, the reads too. Either:

  - make the connection read-only: take that variable out of .env.local,
    then: make serve-restart
  - or use a token that may write (it can change data):
    MCP_WRITE=1 make mcp-ask Q="..."

TXT
}
