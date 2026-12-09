# MCP: an agent reading the local stack

The engine serves the Model Context Protocol on `POST /mcp`
([`docs/MCP.md`](../../docs/MCP.md)). This example is the file that switches
it on in the local stack, and a script that walks it end to end.

```bash
make up-data     # the stack, with a console login and a project in it
make mcp-demo    # mints an mcp token and calls /mcp with it
```

`make up` is enough for the route to exist, but **minting a token needs the
console's login**, which `make up-data` makes (`.env.local`, never committed).
On a stack with no project, `list_workflows` answers an empty list.

## What is here

| | |
|---|---|
| [`mcp.yml`](mcp.yml) | what `/mcp` serves: the four read groups on, everything that acts off. The root `docker-compose.yml` mounts it into the API and sets `BREVIS_MCP_FILE` |
| [`demo.sh`](demo.sh) | signs in, mints a token with the scopes `workflows`, `runs`, `catalog` and `streams`, then `initialize`, `tools/list`, `tools/call`, a tool the token cannot reach, and a request with no token |

The token is written to `examples/mcp/.token` (ignored by git, mode 600) and
reused by the next run. It is listed on the console's **Tokens** page; revoke
it there and the next `make mcp-demo` mints another.

## Connect a client

```bash
export BREVIS_MCP_TOKEN=$(cat examples/mcp/.token)
claude mcp add --transport http brevis-local http://localhost:8080/mcp \
  --header "Authorization: Bearer $BREVIS_MCP_TOKEN"
```

Any other client: its HTTP server type, the URL `http://localhost:8080/mcp`
and the same header.

## Change what it serves

Edit `mcp.yml` and recreate the API, which reads the file once at start:

```bash
docker compose up -d --force-recreate api
```

A file that is wrong stops the API and names the key
(`docker compose logs api`). A group needs both switches: on in the file,
and one of the token's scopes. A token minted before you turned a group on
does not gain it; mint another on the Tokens page with that scope.

## What you can watch

```bash
docker compose logs api | grep 'mcp call'     # one line per tool call: token, tool, outcome, ms
```

The traffic chart on the token's page stays empty here: it is drawn from pods
the scheduler finds in Kubernetes ([`docs/OBSERVABILITY.md`](../../docs/OBSERVABILITY.md)).
