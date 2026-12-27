-- Which subnets the nodes use, the one that a swarm of a node is to have, and the switch of a node to such a swarm (nodes-12).
-- A task from before this runs on beside the new one, and writes none of it: everything can be null or has a table of its own.

-- What the agent of a node last said of its subnets. No row: nothing since the node's last join, or its agent is from before.
CREATE TABLE node_subnets (
  node_id        uuid PRIMARY KEY REFERENCES node (id) ON DELETE CASCADE,
  swarm_state    text,             -- Docker's word. Null on a machine without Docker, and until it could be read
  networks       jsonb,            -- [{name, driver, scope, subnets}], the last that could be read. Null until then
  local_networks jsonb,            -- [{interface, subnet}], the same
  complete       boolean NOT NULL, -- the last report had everything. Then docker_agent.reported_at says of when it is
  complete_at    timestamptz       -- else: when the last one did that had
);

-- What a node was in a swarm before its Docker went silent: swarm is none then, and the machine may still be in it.
ALTER TABLE docker_agent
  ADD COLUMN swarm_before text;

-- The range that the networks of a swarm get their subnets from, and the size of each. Null until a manager said it. It
-- cannot change, and stays while the managers are away.
ALTER TABLE swarm
  ADD COLUMN subnets      text[],
  ADD COLUMN network_size integer;

-- What a swarm of this node is to have. It is the machine's, so it stays when the node leaves the network.
ALTER TABLE node
  ADD COLUMN swarm_subnet       cidr,
  ADD COLUMN swarm_network_size integer,
  ADD CONSTRAINT node_swarm_subnet CHECK ((swarm_subnet IS NULL) = (swarm_network_size IS NULL));

-- The last switch of a node to a swarm of its own.
CREATE TABLE swarm_switch (
  node_id      uuid PRIMARY KEY REFERENCES node (id) ON DELETE CASCADE,
  id           uuid NOT NULL,      -- another one for each request: the agent tries each once
  subnet       cidr NOT NULL,
  network_size integer NOT NULL,
  requested_at timestamptz NOT NULL,
  requested_by text NOT NULL,
  state        text NOT NULL CHECK (state IN ('requested', 'running', 'done', 'failed')),
  running_at   timestamptz,        -- when the agent said that it has begun
  problem      text,               -- of one that failed
  ended_at     timestamptz,
  CHECK ((state IN ('requested', 'running')) = (ended_at IS NULL))
);
