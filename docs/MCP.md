# MCP: the engine as tools for an agent

The engine serves the [Model Context Protocol](https://modelcontextprotocol.io)
on `POST /mcp`, so an agent (Claude Code, Cursor, anything that speaks MCP over
HTTP) reads Brevis the way the console does. It is a thin layer: **every tool
is one of the engine's own routes**, called in-process as the operator
`mcp:<token name>`. There is no second implementation of anything, and nothing
the console cannot do.

It is off until you turn it on, and each of three switches must agree before
an agent reaches a tool:

1. the engine has `BREVIS_MCP_FILE`, and the file turns the tool's **group** on;
2. the caller presents an **mcp token** minted in the console;
3. that token carries the group as one of its **scopes**.

**What exists today.** The protocol, the tokens, the file, the response
ceiling, the audit trail, and these tools:

| group | tool | what it reads |
|---|---|---|
| `workflows` | `list_workflows` | the workflows, with schedule and state, filtered |
| | `get_workflow` | one workflow as published: its YAML, steps, the params it accepts, schedule, stats, latest runs |
| | `get_workflow_graph` | its steps and what each depends on |
| `runs` | `list_runs` | runs, by state, workflow and time |
| | `get_run` | one run: status, trigger, the params it ran with, every step and its attempts, why it is in its state, alerts, context |
| | `get_run_graph` | the graph with each step's state in that run |
| | `get_run_log` | what the steps printed, from the end (`tail_lines`, default 200) |
| | `get_overview` | indicators, queue, next and recent runs, events, over 24h, 7d or 30d |
| | `get_attention` | what is failing, late or stale right now |
| `catalog` | `list_destinations` | every destination, who writes it and whether it is on time |
| | `get_destination` | one destination: its writers and loads |
| `streams` | `list_streams`, `get_stream` | the gateways' streams as declared: schema, batching, destinations, dead letter |
| | `list_stream_metrics`, `get_stream_metrics` | their live volume per minute (never the events) |
| | `list_loads`, `get_load` | the steps that write a destination, and a step's configuration |
| `endpoints` | `list_endpoints`, `get_endpoint` | the published endpoints, and one's contract: parameters, limits, what its SQL reads, how it is cached |
| | `list_endpoint_metrics`, `get_endpoint_metrics` | their live traffic per minute |
| | `endpoint_<api>_<name>` | **one tool per endpoint that asked to be one**: calls it and answers its rows |
| `trigger` | `trigger_workflow` | starts a run now, or a past slot, with params |
| | `cancel_run` | stops a run |
| `schedule` | `pause_workflow`, `resume_workflow` | pauses and resumes a workflow's schedule |
| `ingest` | `ingest_<gateway>_<stream>` | **one tool per stream that asked to be one**: sends events to it |
| `sql` | `sql_tree` | the connections that can be queried, and one's schemas and tables |
| | `sql_describe` | a table's columns |
| | `sql_query` | one statement, run by `brevis-sql serve` |
| | `sql_cost` | what a statement would cost, without running it |

**An agent reads what the console reads.** Every `GET /api/*` of the engine is
one of these tools or is left out on purpose, with the reason beside it in
`internal/api/mcp_read.go`, and a test fails when a route is added without
that decision. Left out: the console's own plumbing (session, configuration,
translations, palette), the event stream, and everything about tokens, which
people manage. What the console has no route for (a connection's credentials,
a file in your repository) no tool reaches either.

`get_run_log` answers `{"totalLines", "omittedLines", "text"}`: the log is
kept from its end, since that is where a run says how it finished.


## Turn it on

Write the file:

```yaml
# mcp.yml
name: brevis            # required: the server's name, as a client shows it

instructions: |         # optional: told to the agent when it connects
  Prefer a declared endpoint over ad-hoc SQL.

tools:                  # a group that is absent is off
  workflows: true       # read workflows
  runs: true            # read runs and their logs
  catalog: true         # read the catalog
  streams: true         # read gateway streams
  endpoints: false      # call endpoints; needs BREVIS_ENDPOINTS_URLS
  sql: false            # run read-only SQL; needs BREVIS_SQL_SERVE_URL
  sql_write: false      # run SQL that writes; needs sql
  trigger: false        # trigger and cancel runs
  schedule: false       # pause and resume workflows
  ingest: false         # send events to streams; needs BREVIS_GATEWAY_URLS

limits:
  max_response_bytes: 256KiB   # bytes, KiB or MiB; from 16KiB to 1MiB
```

and point the process that serves the console at it:

```bash
BREVIS_MCP_FILE=/etc/brevis/mcp.yml brevis serve
```

The file is read **once, at start**: change it and restart. It is read
strictly, and **a file that is wrong stops the engine** with a message that
names the key (`mcp.yml: tools.sqll: unknown group; ...`): a typo in a switch
must read neither as off nor as on. The same goes for a group that cannot work
here: `sql: true` without `BREVIS_SQL_SERVE_URL`, `endpoints: true` without
`BREVIS_ENDPOINTS_URLS`, `ingest: true` without `BREVIS_GATEWAY_URLS`,
`sql_write: true` without `sql: true`.

Without `BREVIS_MCP_FILE` there is no MCP: `/mcp` answers 404.

**The console says which it is.** The Tokens page shows whether the MCP server
is on, under which name and with which groups, and marks, where an mcp
token's scopes are chosen, the ones whose group the file keeps off: a token
is minted there whatever the file says, and one that reaches nothing should
not be a surprise.

**To try it on your machine**, the local stack already has it on:
`make up-data`, then `make mcp-demo` mints a token and walks the protocol, and
`make mcp-ask Q="..."` puts a model in front of the same tools
([`examples/mcp`](../examples/mcp/)).

## Mint a token

In the console, **Tokens → New token → MCP**: a name and at least one scope.
The scopes are the ten group names above. `sql_write` needs `sql` (a write
nobody could look at first is refused). The secret is shown once.

An mcp token is rotated and revoked on the same page as a gateway's or an
API's. The engine reads the list of live tokens every 30 seconds; a token
minted a moment ago works within a couple of seconds (an unknown bearer makes
the engine look again, at most once every 2 seconds), and **a revoked one stops
working within 30 seconds**.

A console session is not an mcp token, and an mcp token opens nothing but
`/mcp`.

## Connect a client

The transport is plain HTTP: one `POST /mcp` per JSON-RPC 2.0 message, with
`Authorization: Bearer <token>`, answered with one JSON body. There is no
session, no server-sent stream and no OAuth flow, so a client must be told the
header. Keep the token in a variable; do not write it in a file you commit.

```bash
export BREVIS_URL=https://brevis.example.com
export BREVIS_MCP_TOKEN=...   # from the console, shown once

curl -s "$BREVIS_URL/mcp" \
  -H "Authorization: Bearer $BREVIS_MCP_TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{"jsonrpc":"2.0","id":1,"method":"tools/list"}'

curl -s "$BREVIS_URL/mcp" \
  -H "Authorization: Bearer $BREVIS_MCP_TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{"jsonrpc":"2.0","id":2,"method":"tools/call",
       "params":{"name":"list_workflows","arguments":{"state":"failing"}}}'
```

Claude Code:

```bash
claude mcp add --transport http brevis "$BREVIS_URL/mcp" \
  --header "Authorization: Bearer $BREVIS_MCP_TOKEN"
```

Any other client: its "HTTP" (or "streamable HTTP") server type, the URL
`<console>/mcp`, and the same header.

The methods are `initialize`, `ping`, `tools/list` and `tools/call`; a
notification is answered `202` with no body. The protocol versions spoken are
`2025-06-18`, `2025-03-26` and `2024-11-05`.

`tools/list` shows **only the tools this token can call**: a tool whose group
is off, or is not one of the token's scopes, is not listed and answers as a
tool that does not exist.

## What a tool answers

The JSON the console's own screen receives, as text: the same fields, and
message keys rather than sentences, because the server has no language
([`../CLAUDE.md`](../CLAUDE.md)).

**No answer goes over `limits.max_response_bytes`.** A list that would is cut
from the end and says so: `"truncated": true` and `"truncatedRows": <n>` beside
the rows that fit. Ask for the next page or narrow the filter. An answer that
is not a list, or that does not fit even empty, becomes
`{"error":"response_too_large","bytes":<n>,"maxBytes":<n>}` with `isError`.

## Operating: runs and schedules

Two groups change something, and only what is already published: an agent
never creates or edits a workflow.

| tool | route | answers |
|---|---|---|
| `trigger_workflow` (`slug`, `params`, `slot`, `from_run`) | `POST /api/workflows/{slug}/trigger` | `{"runId", "href"}` |
| `cancel_run` (`id`) | `POST /api/runs/{id}/cancel` | `{"outcome": "canceled" or "requested", "status"}` |
| `pause_workflow` (`slug`) | `POST /api/workflows/{slug}/toggle` with `{"active": false}` | `{"active": false}` |
| `resume_workflow` (`slug`) | the same, with `{"active": true}` | `{"active": true}` |

- **The refusals are the console's**, with the route's own body and `isError`:
  `invalid_params` with the reason per field for a value a param does not
  take or a slot off the cron, `not_found`, `no_schedule`, and
  `run_just_started` when the same request arrives twice within a second.
- **Pause and resume say the state they want.** The console's switch inverts
  what it shows; an agent that inverted blindly would pause what it meant to
  resume. So the route takes an optional `{"active": true|false}` and leaves
  the schedule there, answering the same when it already was: pausing twice
  pauses once.
- **Who did it is recorded**, as `mcp:<token name>`: on the run
  (`triggeredBy` in `get_run`, beside the trigger on the run's page), and in
  the overview's feed for a run started, a run canceled and a schedule
  paused or resumed. A console user's own clicks are recorded the same way.
- **The client is told what each one risks**: `cancel_run` is destructive
  (the work in flight is thrown away), `trigger_workflow` adds a run each
  time, pausing and resuming are idempotent. A client that asks a person
  before a destructive call asks before `cancel_run`.
- **There is no brake per token.** What keeps an agent in a loop from a
  hundred runs is the one-per-second fold and the workflow's own
  `max_active`. Keep `trigger` off, or off the token, where that is not
  enough.
- `from_run` records which run this one repeats; the params are not copied
  from it, the agent sends them. `slot` is one instant; a range is several
  calls.

Both groups are off in the example file above, and a token has them only if
the operator ticks them.

## Endpoints as tools

An endpoint of `brevis-sql-api` ([`ENDPOINTS.md`](ENDPOINTS.md)) is already
what a tool is: a name, typed parameters, a prepared read-only query, limits
and a cache. It becomes a tool when its owner says so, in its own YAML:

```yaml
endpoints:
  - name: clicks
    path: /v1/clicks
    mcp:
      description: >-
        Clicks per day for one campaign. Use it for trend questions.
    params:
      campaign: {type: string, max_len: 64, required: true, description: Campaign slug.}
      period: {ref: period}
    sql_file: endpoints/clicks.sql
```

- **It is opt-in, per endpoint.** No `mcp:` block, no tool: publishing an API
  never hands its endpoints to agents by accident. The description is
  required (an agent chooses a tool by it) and is at most 1024 characters; a
  parameter's `description` is optional, at most 256.
- **The tool is `endpoint_<api>_<name>`**, lowercase, anything outside
  `a-z0-9` an underscore: `clicks` of `metrics-api` is
  `endpoint_metrics_api_clicks`. Two endpoints that come to one name are one
  tool, and a line in the engine's log names the one left out.
- **Its arguments are the endpoint's parameters**, with the type, bounds,
  values and default the API declares: the same schema `GET /openapi.json`
  tells an HTTP client. An argument off that schema never reaches the API.
- **Publishing is all it takes.** The list is read when an agent asks for it,
  so `brevis endpoints publish` adds and removes tools with no restart. A
  client that cached `tools/list` sees the change when it lists again.
- **It exists where the engine can call the API**: the group `endpoints` on,
  the scope `endpoints` on the token, the API's address in
  `BREVIS_ENDPOINTS_URLS` and a key in `BREVIS_ENDPOINTS_KEY`. It is the
  console's "Try it", called by an agent: the same route, the same limits,
  the same cache.
- **It answers** `{"status", "cache", "millis", "columns", "rows",
  "truncated", "error"}`. The API's own refusal (a `400` for a value it does
  not take, a `429`) comes back with `isError` and the API's message.

**As whom.** The engine calls the API with its one key, so **every agent reads
as that key's tenant**: an mcp token chooses which tools, never which tenant.
That is right for an operator's own agents and for endpoints declared
`tenant: none`. It is not a way to hand one customer's agent its own slice:
give that customer a key of the API, which is what the keys are for. An
endpoint that must not be read as the engine's tenant by whoever holds an
`endpoints` token simply has no `mcp:` block.

## Streams as tools

A stream of the gateway ([`GATEWAY.md`](GATEWAY.md)) becomes a tool that
writes when its owner says so, in the gateway's file:

```yaml
streams:
  - name: events
    path: /v1/events
    format: json
    mcp:
      description: Record one product event. Use it only when asked to log one.
      input_schema:                 # optional: the shape of ONE event
        type: object
        required: [name]
        properties:
          name: {type: string, description: The event's name.}
          user_id: {type: string}
```

- **It is opt-in, per stream**, and the block is the owner's consent for the
  engine to write there: the route behind the tool reaches no other stream.
- **The tool is `ingest_<gateway>_<stream>`**. A `json` stream takes
  `event`, one object; `array` and `ndjson` take `events`, 1 to 100. The
  engine writes the body in the stream's format and posts it to the stream's
  path, so the event takes the road of any producer's: hook, identity,
  buffer, dead letter.
- **`input_schema` is what the agent is told and what the engine enforces**
  before an event leaves it; an event off it is `-32602` and reaches
  nothing. The gateway does not check it. The keywords are the ones the
  engine checks (`type`, `description`, `properties`, `required`,
  `additionalProperties`, `enum`, `items`, `maxItems`, `maxLength`,
  `minimum`, `maximum`); any other is refused when the gateway loads. **An
  object takes only the properties it declares unless it says
  `additionalProperties: true`**, which is stricter than JSON Schema's
  default and is what the listed schema says. With no `input_schema` the
  tool takes any object.
- **Where the engine posts is the operator's list, never the manifest's.**
  `BREVIS_GATEWAY_URLS` is `gateway=url` pairs and `BREVIS_GATEWAY_KEY` a key
  those gateways accept (their `listen.auth`). A
  manifest's `public_url` is not used: whoever can publish a manifest must
  not be able to send the engine's key to an address of their choosing. A
  stream of a gateway that is not listed is no tool.
- **It answers** the gateway's own `{"status": 202, "accepted", "rejected"}`
  (and `archived` when the claim check kept an event). A full buffer is
  `status: 503` with `retryAfterSeconds` and `isError`.
- **The client is told what a repeat costs**: `idempotentHint` is true only
  when the stream declares an `identity`, which is what makes the same event
  sent twice one record. An `auto_table` stream is marked destructive: its
  event names its own table (created if missing) and may say `DELETE`.
- **The gateway sees the engine's key**, not the agent: which token sent an
  event is in the engine's audit line (`mcp call`, with the tool), not in
  the row.

## SQL

The four `sql` tools are the doors of the console's SQL screen. **The engine
neither runs nor reads the statement**: it hands it to `brevis-sql serve`
(`BREVIS_SQL_SERVE_URL`), whose guard is the guard. A connection is read-only
(a `READ ONLY` transaction on Postgres, a credential that cannot write on
BigQuery) unless its operator named it in `BREVIS_SQL_SERVE_WRITES`, and the
service returns at most 100 rows of a result, saying `truncated` when there
were more.

One rule is the engine's, and it is about the token, not the text. **A
statement reaches a connection that accepts writes only when `sql_write` is on
in `mcp.yml` and is one of the token's scopes.** Without both, every statement
on such a connection is refused, the reads too (`sql_write_not_allowed`),
because the engine cannot tell a `SELECT` from a `DELETE` and does not try.
A connection that cannot say whether it accepts writes is refused the same
way (`sql_target_unverified`). `sql_query` is listed as read-only to a token
without `sql_write` and as destructive to one with it.

The statement of `sql_query` and `sql_cost` **is written to the audit line**
(`arg.q`), up to 16 KiB: of a query, what was asked is the trail.

## Errors

| what happened | the answer |
|---|---|
| no `BREVIS_MCP_FILE` | `404` |
| a browser on another origin | `403` (`/mcp` is for agents, not for a page) |
| no bearer, or one that is not a live mcp token | `401`, `WWW-Authenticate: Bearer` |
| the engine cannot read its token list (the database is away) | `503` |
| a method other than `POST` | `405` |
| a body over 1 MiB | `413` |
| not JSON / not JSON-RPC 2.0 | JSON-RPC `-32700` / `-32600` |
| an unknown method | `-32601` |
| an unknown tool, one this token cannot reach, or arguments the tool's schema refuses | `-32602` |
| the engine failed before reaching the tool | `-32603` |
| the tool's own route refused (a 4xx or 5xx of the API) | a result with `isError: true` and the route's JSON |

The HTTP codes come with the API's usual `{"error": "<code>"}` body.

## What is recorded

**Every `tools/call` is one log line**, `mcp call`, with the token's id and
name, the tool, its group, the outcome (`ok`, `refused` or `error`), the
milliseconds it took, and the **names** of the arguments. Values are not
logged, except those a tool declares as its audit trail: the statement of
`sql_query` and `sql_cost`, as `arg.q`. A failure is logged at error level
with its cause.

**A call is made as the token, not as a person**: the engine's route runs as
the operator `mcp:<token name>`, so whatever that route records about who
asked names the token.

**Requests are counted by token** on the engine's `/metrics`, in the series a
gateway uses: `brevis_token_requests_total{token,outcome}` and
`brevis_token_request_seconds{token}`. The label is the token's id, or
`unknown` for a bearer that is no token; it never carries what somebody sent.

## Outside Kubernetes

Everything above works with any way of running the engine. One thing does
not: **the traffic chart on an mcp token's page**. The console draws it from
the scheduler's collector, which finds what to scrape among the annotated pods
of its own namespace ([`OBSERVABILITY.md`](OBSERVABILITY.md)); the Helm chart
annotates the API pod (`brevis.sh/metrics-kind: engine`). With `docker
compose`, a bare binary, or a chart of your own without that annotation, the
token works, the log lines and the `/metrics` series are there, and the page
shows no requests.
