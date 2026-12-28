-- What the live stream of the containers needs (nodes-68). A task from before this runs on beside the new one: it names
-- none of these columns, so each has a default or can be null.
ALTER TABLE container
  ADD COLUMN memory_change bigint NOT NULL DEFAULT 1 CHECK (memory_change >= 1), -- the number of the last change of memory_mb
  ADD COLUMN owner         text;                                                  -- the subject of the service that requested it, null: a person, or a task from before this

-- Each consumer has requested its containers itself until now, and its name is in that of its client.
UPDATE container SET owner = requested_by WHERE position(consumer IN requested_by) > 0;

-- The limit that is in force on the node, as its agent reported it. Null: not known, as from an agent from before this.
ALTER TABLE reported_container
  ADD COLUMN limit_mb     integer CHECK (limit_mb >= 1),
  ADD COLUMN limit_change bigint;                         -- the memory_change that it belongs to

-- Rises with each write of the containers, those of reports too, so that another task sees that there is something to read.
ALTER TABLE workload ADD COLUMN writes bigint NOT NULL DEFAULT 0;
