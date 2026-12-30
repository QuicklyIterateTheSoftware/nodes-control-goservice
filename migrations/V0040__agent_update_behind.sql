-- Since when a node is behind the offered agent build, and when a waiting node yielded its offer
-- to another eligible node (nodes-155). Kept in its own table so an older control service running
-- alongside this one during a deployment or after a rollback is unaffected.
CREATE TABLE agent_update_behind (
  node_id     uuid PRIMARY KEY REFERENCES node (id) ON DELETE CASCADE,
  since       timestamptz NOT NULL,
  deferred_at timestamptz
);
