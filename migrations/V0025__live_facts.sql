-- What Swarm has of each service now, whichever generation that is, and what the clean-up of networks needs (nodes-74).
-- A task from before this runs on beside the new one: nothing that it writes needs a value for a new column.

ALTER TABLE swarm
  ADD COLUMN live_at timestamptz;    -- the last report of the acting manager in which Swarm answered. Null: never, or its agent does not say the rest

ALTER TABLE swarm_node
  ADD COLUMN changed_at timestamptz; -- when Docker last changed anything of it, by its own clock. Null: not known

-- As in the report: {labels, image, replicas, ports, networks, dns, updatedAt}. Null: not known. json and not jsonb, as it comes from Docker and is only handed on.
ALTER TABLE reported_service ADD COLUMN live json;
ALTER TABLE unmanaged_service ADD COLUMN live json;

ALTER TABLE cleanup_removal
  DROP CONSTRAINT cleanup_removal_kind_check,
  ADD CONSTRAINT cleanup_removal_kind_check CHECK (kind IN ('image', 'container', 'network'));
