-- +goose Up
-- What each gateway and SQL API last published about itself, for the engine's
-- single OpenAPI document and for publishing without a Job: the address
-- callers reach it at, the hash of the manifest (so a changed configuration
-- is noticed on the next token sync) and when the replica that published it
-- started (so an older replica never overwrites a newer one's manifest).
-- New tables and defaulted columns only: a rolling update is safe.
CREATE TABLE gateway_manifests (
    gateway       TEXT        PRIMARY KEY,
    public_url    TEXT        NOT NULL DEFAULT '',
    manifest_hash TEXT        NOT NULL DEFAULT '',
    started_at    TIMESTAMPTZ NOT NULL,
    published_at  TIMESTAMPTZ NOT NULL
);

ALTER TABLE api_manifests
    ADD COLUMN public_url    TEXT NOT NULL DEFAULT '',
    ADD COLUMN manifest_hash TEXT NOT NULL DEFAULT '',
    ADD COLUMN started_at    TIMESTAMPTZ;

-- One row: since when the engine has been watching the services without a
-- gap. Silence is counted from here at the earliest, so the engine's own
-- downtime is never read as the services'.
CREATE TABLE engine_watch (
    id    BOOLEAN     PRIMARY KEY DEFAULT true CHECK (id),
    since TIMESTAMPTZ NOT NULL,
    last  TIMESTAMPTZ NOT NULL
);

COMMENT ON COLUMN gateway_manifests.public_url IS
  'The gateway''s `public_url`: the OpenAPI document''s server for its streams; empty = none published.';
COMMENT ON COLUMN gateway_manifests.manifest_hash IS
  'sha256 of the manifest as a replica published it; empty when published by the CLI.';
COMMENT ON COLUMN gateway_manifests.started_at IS
  'When the publishing replica started (the CLI: when it published). A publish from a replica started earlier is refused.';
COMMENT ON COLUMN api_manifests.public_url IS
  'The API''s `public_url`: the OpenAPI document''s server for its endpoints; empty = none published.';
COMMENT ON COLUMN api_manifests.manifest_hash IS
  'sha256 of the manifest as a replica published it; empty when published by the CLI.';
COMMENT ON COLUMN api_manifests.started_at IS
  'When the publishing replica started (the CLI: when it published); NULL for a publish before this column.';
COMMENT ON TABLE engine_watch IS
  'Since when the engine has watched the services without a gap of more than 15 minutes.';

-- +goose Down
DROP TABLE engine_watch;
ALTER TABLE api_manifests DROP COLUMN started_at, DROP COLUMN manifest_hash, DROP COLUMN public_url;
DROP TABLE gateway_manifests;
