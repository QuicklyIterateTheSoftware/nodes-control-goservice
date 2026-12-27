-- The shared networks of the nodes, and which node uses which (nodes-15).
-- A task from before this runs on beside the new one, and knows none of it: both are tables of their own.

-- The one network of its swarm that a node shares. It is the machine's, so it stays when the node leaves the network.
CREATE TABLE node_share (
  node_id     uuid PRIMARY KEY REFERENCES node (id) ON DELETE CASCADE,
  network     text NOT NULL,      -- its name in Docker
  subnet      cidr NOT NULL,      -- as an admin confirmed it. An agent's report never changes it
  ports       integer[] NOT NULL, -- TCP, of the services in it
  dns         text,               -- the service that answers DNS there, with its port. Null: none
  set_at      timestamptz NOT NULL,
  set_by      text NOT NULL,
  state       text,               -- what its agent last said, null until then
  services    integer,
  check_at    text,               -- a service that the agent has reached, for the users to test their way. The last one stays
  problem     text,
  reported_at timestamptz
);

-- A node that is to reach the shared network of another one. No row: it does not.
CREATE TABLE share_use (
  node_id      uuid NOT NULL REFERENCES node (id) ON DELETE CASCADE,
  sharer_id    uuid NOT NULL REFERENCES node_share (node_id) ON DELETE CASCADE,
  state        text NOT NULL CHECK (state IN ('trial', 'on')),
  id           uuid NOT NULL,     -- of the trial, also once it is on: the agent tries each once, and keeps only what it has tried
  seconds      integer NOT NULL,  -- how long the trial takes
  requested_at timestamptz NOT NULL,
  requested_by text NOT NULL,
  said_state   text,              -- what the agent last said of this very trial, null until then
  said_problem text,
  said_at      timestamptz,       -- since when it says so
  PRIMARY KEY (node_id, sharer_id)
);
