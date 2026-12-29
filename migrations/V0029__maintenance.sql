-- The maintenance windows of the nodes (nodes-19). While one holds, a node gets nothing new. Whether one holds is never stored: it is worked out
-- of these rows and the time. A task from before this runs on beside the new one, and can come back: it knows none of these tables, and writes none of them.

-- The window by hand, one for each node.
CREATE TABLE maintenance_window (
  node_id    uuid PRIMARY KEY REFERENCES node (id) ON DELETE CASCADE,
  starts_at  timestamptz NOT NULL,
  ends_at    timestamptz,            -- null: until somebody ends it
  reason     text,
  containers text NOT NULL CHECK (containers IN ('keep', 'stop')), -- what becomes of those that run when it starts
  set_by     text NOT NULL,
  set_at     timestamptz NOT NULL,
  CHECK (ends_at > starts_at)
);

-- The recurring ones: on each of days from start_time to end_time, in local time. An end at or before the start is on the next day.
CREATE TABLE maintenance_schedule (
  id         uuid PRIMARY KEY,
  node_id    uuid NOT NULL REFERENCES node (id) ON DELETE CASCADE,
  days       smallint[] NOT NULL,    -- 1 is Monday, 7 Sunday
  start_time text NOT NULL,          -- HH:MM or HH:MM:SS
  end_time   text NOT NULL,
  zone       text NOT NULL,          -- of the IANA database
  reason     text,
  containers text NOT NULL CHECK (containers IN ('keep', 'stop')),
  created_by text NOT NULL,
  created_at timestamptz NOT NULL
);
CREATE INDEX maintenance_schedule_node ON maintenance_schedule (node_id);

-- The containers that a maintenance has stopped, which start again when it ends. A row counts only while the container is still stopped by that very
-- change: whatever anybody else does to it, a task from before this too, gives it another changed_revision.
CREATE TABLE maintenance_stop (
  container_id uuid PRIMARY KEY REFERENCES container (id) ON DELETE CASCADE,
  revision     bigint NOT NULL       -- the changed_revision that the stop gave it
);

-- The nodes of which it was told that they are in maintenance, so that its start and its end are told once.
CREATE TABLE maintenance_told (
  node_id uuid PRIMARY KEY REFERENCES node (id) ON DELETE CASCADE
);
