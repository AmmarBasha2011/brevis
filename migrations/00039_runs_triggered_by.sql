-- +goose Up
-- Who started a manual run.
--
-- A run kept how it was made (trigger_type) and not who made it: the console
-- had one operator and the answer was on the screen. With mcp tokens an agent
-- triggers runs too, and "manual" no longer says whether a person did.
-- triggered_by is the console's user or `mcp:<token name>`; '' is a console
-- without login, the CLI, and every run nobody clicked (a schedule, a
-- landing), which is also what every run made before this migration has.
ALTER TABLE runs
  ADD COLUMN triggered_by TEXT NOT NULL DEFAULT '';

COMMENT ON COLUMN runs.triggered_by IS
  'Who started a manual run: a console user, mcp:<token name>, or empty.';

-- +goose Down
ALTER TABLE runs
  DROP COLUMN triggered_by;
