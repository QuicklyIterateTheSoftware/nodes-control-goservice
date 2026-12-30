-- What the clean-up of the registry needs of the images of a node: when the agent last looked, and what a machine had that is no node any more (nodes-154).
-- A task from before this runs on beside the new one: it writes no looked_at, so the time of its list is that of an older look, or as for an agent from before.

ALTER TABLE node_managed
  ADD COLUMN looked_at    timestamptz,       -- when the agent last looked, by the clock of the machine. Null: an agent from before does not say
  ADD COLUMN silent_since timestamptz;       -- the last report that had the list, when a later one had none: the agent has started again, or its Docker is silent

-- After a rollback, the image of the definition that was left. Docker returns to it when the rollback fails, so it counts as in use until the service is healthy.
ALTER TABLE service ADD COLUMN left_image text;

-- The images of a machine whose node was removed, deleted or joined again: it may run them still. Kept for a day, also without the node.
CREATE TABLE removed_node_images (
  node_id     uuid NOT NULL,                 -- the row of the node may be gone
  target_name text NOT NULL,                 -- its name then
  images      jsonb NOT NULL,                -- as in node_managed
  looked_at   timestamptz NOT NULL,          -- when the agent had looked
  removed_at  timestamptz NOT NULL,
  PRIMARY KEY (node_id, removed_at)
);
