-- Who runs the mirror of a node, and how it does (nodes-18).
-- A task from before this runs on beside the new one, and reads and writes none of it: both tables are new.

-- No row, or one without switched_at: the node was never switched, and the runner of qits-system has the mirror.
CREATE TABLE node_mirror (
  node_id        uuid PRIMARY KEY REFERENCES node (id) ON DELETE CASCADE,
  manager        text NOT NULL DEFAULT 'runner' CHECK (manager IN ('agent', 'runner')),
  version        text,                      -- of the mirror, for this node alone. Null: the one of the release
  switched_at    timestamptz,               -- when manager or version was last set
  reset_git      bigint NOT NULL DEFAULT 0, -- how often each part was to be emptied
  reset_packages bigint NOT NULL DEFAULT 0,
  reset_images   bigint NOT NULL DEFAULT 0,
  report         jsonb                      -- what the agent last said (ReportedMirror). Null: nothing since the node's last join, or its agent is from before
);

-- The clients at qits-idp with which the mirrors read. A row stays until qits-idp has ended the client, also when its node is gone.
CREATE TABLE mirror_client (
  client_id  text PRIMARY KEY,
  node_id    uuid NOT NULL,
  current    boolean NOT NULL,   -- the one that the wanted list has
  sealed     bytea NOT NULL,     -- its secret, which only the agent of the node can open
  sealed_for text NOT NULL,      -- docker_agent.sealing_key of then
  created_at timestamptz NOT NULL
);
CREATE UNIQUE INDEX mirror_client_current ON mirror_client (node_id) WHERE current;
