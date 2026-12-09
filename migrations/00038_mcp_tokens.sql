-- +goose Up
-- A third kind of console token: the one the engine's own MCP endpoint
-- accepts. It names no service and no tenant; what it carries is the groups
-- of tools it may call. A new column with a default and a wider CHECK: a
-- rolling update is safe, since an older replica reads the columns it names
-- and never writes this kind.
ALTER TABLE api_tokens DROP CONSTRAINT api_tokens_kind_check;
ALTER TABLE api_tokens ADD CONSTRAINT api_tokens_kind_check
    CHECK (kind IN ('gateway', 'endpoints', 'mcp'));

ALTER TABLE api_tokens ADD COLUMN scopes TEXT[] NOT NULL DEFAULT '{}';

-- The rule lives here and not only in the handler: scopes are an mcp token's,
-- every mcp token has at least one, and it is the engine's.
ALTER TABLE api_tokens ADD CONSTRAINT api_tokens_mcp_check CHECK (
    (kind = 'mcp') = (cardinality(scopes) > 0)
    AND (kind <> 'mcp' OR (owner = 'engine' AND tenant = ''))
);

COMMENT ON TABLE api_tokens IS
  'The bearer tokens of gateways, SQL APIs and the engine''s MCP endpoint. A revoked row stays, so the console can show what was.';
COMMENT ON COLUMN api_tokens.kind IS 'gateway, endpoints or mcp.';
COMMENT ON COLUMN api_tokens.owner IS
  'The gateway''s or the API''s name, as the console knows it; `engine` for an mcp token.';
COMMENT ON COLUMN api_tokens.scopes IS
  'The groups of MCP tools this token may call; empty for every kind but mcp.';

-- +goose Down
-- The narrower CHECK cannot hold an mcp row, so those go: a token of a kind
-- the older engine does not know is one nothing could accept anyway.
DELETE FROM api_tokens WHERE kind = 'mcp';
ALTER TABLE api_tokens DROP CONSTRAINT api_tokens_mcp_check;
ALTER TABLE api_tokens DROP COLUMN scopes;
ALTER TABLE api_tokens DROP CONSTRAINT api_tokens_kind_check;
ALTER TABLE api_tokens ADD CONSTRAINT api_tokens_kind_check
    CHECK (kind IN ('gateway', 'endpoints'));
COMMENT ON TABLE api_tokens IS
  'The bearer tokens of gateways and SQL APIs. A revoked row stays, so the console can show what was.';
COMMENT ON COLUMN api_tokens.kind IS 'gateway or endpoints.';
COMMENT ON COLUMN api_tokens.owner IS 'The gateway''s or the API''s name, as the console knows it.';
