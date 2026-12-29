-- What Swarm has of each service now, whichever generation that is, and what the clean-up of networks needs (nodes-74).
-- A task from before this runs on beside the new one: nothing that it writes needs a value for a new column.

-- Whose service it is, for the live stream (nodes-73): the subject of the first service that defined it or took it over. Null: a person did, or a task from before this.
ALTER TABLE service ADD COLUMN owner text;
UPDATE service SET owner = requested_by WHERE position(consumer IN requested_by) > 0;

ALTER TABLE swarm
  ADD COLUMN live_at timestamptz;    -- the last report of the acting manager in which Swarm answered. Null: never, or its agent does not say the rest

ALTER TABLE swarm_node
  ADD COLUMN changed_at timestamptz; -- when Docker last changed anything of it, by its own clock. Null: not known

-- As in the report: {labels, image, replicas, ports, networks, dns, updatedAt}. Null: not known. json and not jsonb, as it comes from Docker and is only handed on.
ALTER TABLE reported_service ADD COLUMN live json;
ALTER TABLE unmanaged_service ADD COLUMN live json;

-- The networks of the clean-up are beside the rest and not in it: a control service from before this, which can come back, answers 500 for a kind that it does not know.
ALTER TABLE node_cleanup
  ADD COLUMN networks jsonb;         -- those of found that are networks, in the order of the report. Null: none

CREATE TABLE cleanup_network_removal (
  node_id     uuid NOT NULL REFERENCES node (id) ON DELETE CASCADE,
  id          uuid NOT NULL,        -- the agent makes it
  name        text NOT NULL,
  at          timestamptz NOT NULL, -- by the clock of the machine
  problem     text,                 -- why it is still there. Null: it is removed
  PRIMARY KEY (node_id, id)
);
