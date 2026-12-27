-- What the agents find unused on their nodes, and what they have removed of it (nodes-16).
-- A task from before this runs on beside the new one, and reads and writes none of it: both tables are new.

-- What the last report of a node says. No row: nothing since the node's last join, or its agent is from before.
CREATE TABLE node_cleanup (
  node_id   uuid PRIMARY KEY REFERENCES node (id) ON DELETE CASCADE,
  looked_at timestamptz,    -- the last complete look. Null before the first
  found     jsonb NOT NULL, -- [{kind, id, name, sizeBytes, ownBytes, state, unusedForSeconds}], in the order of the report
  others    jsonb           -- {mirrored, foreign}, each {count, sizeBytes}. Null when the agent does not know them
);

-- What the agents removed or could not remove, for 30 days. It is history, so it stays when the node leaves the network.
CREATE TABLE cleanup_removal (
  node_id     uuid NOT NULL REFERENCES node (id) ON DELETE CASCADE,
  id          uuid NOT NULL,        -- the agent makes it
  kind        text NOT NULL CHECK (kind IN ('image', 'container')),
  name        text NOT NULL,
  at          timestamptz NOT NULL, -- by the clock of the machine
  freed_bytes bigint,               -- null: not known, and of a failure
  problem     text,                 -- why it is still there. Null: it is removed
  PRIMARY KEY (node_id, id),
  CHECK (problem IS NULL OR freed_bytes IS NULL)
);
