-- The clean-ups of a node that somebody asked for (nodes-109), for 30 days.
-- A task from before this runs on beside the new one, and reads and writes none of it: the table is new.

CREATE TABLE cleanup_run (
  id                 uuid PRIMARY KEY,
  node_id            uuid NOT NULL REFERENCES node (id) ON DELETE CASCADE,
  remove             boolean NOT NULL,          -- false: a dry run
  unused_for_seconds bigint NOT NULL CHECK (unused_for_seconds BETWEEN 600 AND 2592000),
  asked_by           text NOT NULL,
  asked_at           timestamptz NOT NULL,
  state              text NOT NULL CHECK (state IN ('asked', 'running', 'done', 'stopped')),
  looked_at          timestamptz,               -- by the clock of the machine. Null: the agent has not looked yet
  things             jsonb NOT NULL,            -- [{kind, id, name, ownBytes, unusedForSeconds}], what was due then
  due_count          bigint NOT NULL DEFAULT 0, -- of things
  due_bytes          bigint NOT NULL DEFAULT 0,
  removed            bigint NOT NULL DEFAULT 0,
  freed_bytes        bigint NOT NULL DEFAULT 0,
  failed             bigint NOT NULL DEFAULT 0,
  ended_at           timestamptz,
  problem            text,                      -- why it was stopped
  CHECK ((ended_at IS NULL) = (state IN ('asked', 'running')))
);
CREATE INDEX cleanup_run_node ON cleanup_run (node_id, asked_at DESC);
-- A node has one at a time.
CREATE UNIQUE INDEX cleanup_run_open ON cleanup_run (node_id) WHERE ended_at IS NULL;
