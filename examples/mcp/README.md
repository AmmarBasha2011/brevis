# MCP: an agent reading the local stack

The engine serves the Model Context Protocol on `POST /mcp`
([`docs/MCP.md`](../../docs/MCP.md)). This example is the files that switch it
on in the local stack, a script that walks the protocol by hand, and one that
puts a model in front of it.

```bash
make up-data     # the stack: a console login, a demo warehouse (Postgres), the SQL service, a project
make up-run      # one run of daily_sales, so the warehouse has rows
make mcp-demo    # mints an mcp token and calls /mcp with it, by curl
make mcp-ask Q="which workflows exist, and when did each last run?"
```

`make mcp-ask` runs [Claude Code](https://claude.com/claude-code) headless with
the stack's MCP tools **and nothing else** (no shell, no files, no other MCP
server), so whatever it answers came through `/mcp`. It uses your own Claude
Code login; no API key is read or written. `MODEL=sonnet make mcp-ask Q=...`
picks the model. After the answer it prints the tools the model called, from
the API's audit lines.

A plain `make up` is enough for the route to exist, but **minting a token
needs the console's login**, which `make up-data` makes (`.env.local`, never
committed), and the SQL tools need its SQL service.

## What is here

| | |
|---|---|
| [`mcp.yml`](mcp.yml) | what `/mcp` serves on the empty platform of a plain `make up`: the four read groups |
| [`mcp.sql.yml`](mcp.sql.yml) | the same plus `endpoints`, `sql`, `sql_write`, `trigger`, `schedule` and `ingest`, served once `.env.local` exists (it is what sets `BREVIS_SQL_SERVE_URL`, and `sql: true` without it stops the engine) |
| [`demo.sh`](demo.sh) | `make mcp-demo`: `initialize`, `tools/list`, `list_workflows`, `sql_tree`, a tool the token cannot reach, a request with no token |
| [`ask.sh`](ask.sh) | `make mcp-ask`: a model with these tools and no other |
| [`lib.sh`](lib.sh) | what both share: the token, minted once with the console's login |

The root `docker-compose.yml` mounts both files into the API, and the Makefile
points `BREVIS_MCP_FILE` at one of them.

The token is written to `examples/mcp/.token` (ignored by git, mode 600) and
reused. It is listed on the console's **Tokens** page; revoke it there and the
next run mints another.

## Reading, and the connection that accepts writes

The token the scripts mint has the scopes `workflows`, `runs`, `catalog`,
`streams`, `endpoints` and `sql`: it reads. (A token kept from before
`endpoints` was added does not have it: delete `examples/mcp/.token` and the
next run mints another.) The SQL service decides what a statement may
do: a connection is read-only unless its operator opened it to writes
([`docs/MCP.md`](../../docs/MCP.md#sql) names the variable).

**If your `.env.local` names the warehouse there, this token's statements are
refused, the reads too** (`sql_write_not_allowed`): the engine does not read
SQL, so it keeps a token without `sql_write` off a connection that accepts
writes, whatever the statement says. The scripts say so when they see it. Two
ways on:

```bash
# the connection read-only again: take BREVIS_SQL_SERVE_WRITES out of .env.local, then
make serve-restart

# or a second token, with sql_write, which can change the demo warehouse
MCP_WRITE=1 make mcp-ask Q="how many rows does each table have?"
```

`MCP_WRITE=1` keeps its token apart, in `examples/mcp/.token.write`.

## Operating: runs and schedules

The served file has `trigger` and `schedule` on, and the default token has
neither scope, so it sees none of these tools. A third token does (it also has `ingest`, below):

```bash
MCP_OPERATE=1 make mcp-ask Q="the last run of daily_sales: run it again with the same params and tell me the new run's id"
MCP_OPERATE=1 make mcp-ask Q="pause daily_sales, then tell me whether it is paused"
```

`trigger_workflow`, `cancel_run`, `pause_workflow` and `resume_workflow` are
the routes behind the console's buttons, called as `mcp:<token name>`: the
run page shows who triggered it, and the overview's feed who paused. The
token is kept apart, in `examples/mcp/.token.operate`. These start real work
on the local stack; `make mcp-ask` runs the model with no person approving
each call, so ask for it on purpose.

## Streams as tools

The local gateway's `orders` stream carries an `mcp:` block
([`gateway.local.yaml`](../../gateway/example/gateway.local.yaml)), so it is
`ingest_events_gateway_orders` for a token with the `ingest` scope, which
`MCP_OPERATE=1`'s token has:

```bash
MCP_OPERATE=1 make mcp-ask Q="record an order: id demo-42, 3 units of W-100, total 59.70, placed now; then show me its row in sales.events"
```

The order takes the gateway's own road into the warehouse; sent twice, it is
one row, because the stream declares an identity. (A token kept from before
`ingest` was added does not have it: delete `examples/mcp/.token.operate`.)

## Endpoints as tools

`make up-data` serves and publishes [`../endpoints/api.yaml`](../endpoints/api.yaml),
whose two endpoints carry an `mcp:` block. Each is a tool of its own here,
`endpoint_example_api_orders` and `endpoint_example_api_sales`, taking the
endpoint's parameters and answering its rows, cache and all. They read the
warehouse through the API, not through the SQL service, so they answer even
when this token's SQL is refused. Change a description or add a block, then
`make up-data` again (or `make endpoints-publish` once the API serves the new
file): the tools follow what is published, with no restart of the engine.

## Things to ask

```bash
make mcp-ask Q="is anything failing or late right now?"
make mcp-ask Q="what did the last run of daily_sales do, step by step, and what did it print?"
make mcp-ask Q="which params does daily_sales accept, and which steps run only on a condition?"
make mcp-ask Q="who writes sales.daily, and when was it last loaded?"
make mcp-ask Q="how many rows does each table in the warehouse have?"
make mcp-ask Q="what were the three best-selling SKUs, and which workflow loaded that table?"
make mcp-ask Q="which SKU has the most revenue on record? say which tool told you"   # endpoint_example_api_sales
make mcp-ask Q="trigger a run of daily_sales"     # it cannot: no such tool for this token (MCP_OPERATE=1 has it)
```

## Connect your own client

```bash
export BREVIS_MCP_TOKEN=$(cat examples/mcp/.token)
claude mcp add --transport http brevis-local http://localhost:8080/mcp \
  --header "Authorization: Bearer $BREVIS_MCP_TOKEN"
```

Any other client: its HTTP server type, the URL `http://localhost:8080/mcp`
and the same header.

## Change what it serves

Edit the served file and recreate the API, which reads it once at start.
Through `make`, so the API keeps its login and its file:

```bash
make up
```

A file that is wrong stops the API and names the key
(`docker compose logs api`). A group needs both switches: on in the file,
and one of the token's scopes. A token minted before you turned a group on
does not gain it; mint another on the Tokens page with that scope.

## What you can watch

```bash
docker compose logs api | grep 'mcp call'     # one line per tool call: token, tool, outcome, ms, and a query's statement
```

The traffic chart on the token's page stays empty here: it is drawn from pods
the scheduler finds in Kubernetes ([`docs/OBSERVABILITY.md`](../../docs/OBSERVABILITY.md)).
