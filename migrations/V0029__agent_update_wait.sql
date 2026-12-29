-- What the agent's own updater waits for before installing an offered build, and since when (qits-5865).
-- Kept in its own table so an older control service running alongside this one during a deployment or after
-- a rollback is unaffected. No row: the updater does not wait, or has not said so.
CREATE TABLE agent_update_wait (
  node_id uuid PRIMARY KEY REFERENCES node (id) ON DELETE CASCADE,
  reason  text NOT NULL,
  since   timestamptz NOT NULL
);
