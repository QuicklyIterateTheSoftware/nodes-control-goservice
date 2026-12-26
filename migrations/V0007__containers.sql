-- The containers that the control service assigns to nodes, and what the agents say of them (nodes-13).

-- One row. Every write of what follows locks it first, so two requests cannot take the same memory. Its revision rises
-- with every change of a wanted list, and has nothing to do with that of the peer lists.
CREATE TABLE workload (
  one      boolean PRIMARY KEY DEFAULT true CHECK (one),
  revision bigint NOT NULL
);
INSERT INTO workload (revision) VALUES (0);

-- The second process of each node, which has Docker. No row: it has never called.
CREATE TABLE docker_agent (
  node_id          uuid PRIMARY KEY REFERENCES node (id) ON DELETE CASCADE,
  last_call_at     timestamptz,             -- null after a removal and a join too, until it calls again
  reported_at      timestamptz,             -- its last report. All below up to the revisions is from it
  report_hash      bytea,                   -- of that report: the next one is often the same
  agent_version    text,
  sealing_key      text,                    -- X25519, base64: what the secrets for this node are sealed with
  docker_version   text,                    -- null while Docker does not answer
  swarm            text NOT NULL DEFAULT 'none' CHECK (swarm IN ('none', 'manager', 'worker')),
  kvm              boolean NOT NULL DEFAULT false,
  architecture     text,
  applied_revision bigint NOT NULL DEFAULT 0, -- of the last wanted list whose removals were all carried out
  wanted_revision  bigint NOT NULL DEFAULT 0, -- the workload revision at which this node's wanted list last changed
  served_revision  bigint NOT NULL DEFAULT 0  -- of the last wanted list that it was given
);

-- What a consumer requested: a placement with one container in it. It never moves.
CREATE TABLE container (
  id                  uuid PRIMARY KEY,     -- the consumer chooses it
  node_id             uuid NOT NULL REFERENCES node (id) ON DELETE CASCADE,
  consumer            text NOT NULL,
  reference           text,
  memory_mb           integer NOT NULL CHECK (memory_mb BETWEEN 16 AND 1048576),
  requested_memory_mb integer NOT NULL,     -- that of the request; memory_mb can be changed alone
  generation          bigint NOT NULL CHECK (generation >= 1),
  wanted              text NOT NULL CHECK (wanted IN ('running', 'stopped', 'ended')),
  spec                jsonb NOT NULL,       -- the request without its secrets
  secret_names        text[] NOT NULL,
  sealed              bytea,                -- the secrets, which only the agent of the node can open
  sealed_for          text,                 -- the public key that they are sealed with
  salt                bytea NOT NULL,       -- the key of request_mac
  request_mac         bytea NOT NULL,       -- HMAC-SHA256 of the whole request, to know the same one again
  requested_at        timestamptz NOT NULL,
  requested_by        text NOT NULL,
  changed_at          timestamptz NOT NULL, -- the last change of what is wanted
  created_revision    bigint NOT NULL,      -- the first wanted list that has it
  changed_revision    bigint NOT NULL,      -- the last one that changed it
  CHECK ((sealed IS NULL) = (sealed_for IS NULL))
);
CREATE INDEX container_node ON container (node_id);

-- The own volumes of the containers. A row outlives its container: until the volume is gone from the node.
CREATE TABLE container_volume (
  id               uuid PRIMARY KEY,
  node_id          uuid NOT NULL REFERENCES node (id) ON DELETE CASCADE,
  container_id     uuid NOT NULL,           -- no reference: the container can be gone. It is part of the Docker name
  name             text NOT NULL,           -- in the request
  docker_name      text NOT NULL,
  consumer         text NOT NULL,
  orphaned_at      timestamptz,             -- when its placement was given up
  delete_at        timestamptz,             -- when the service removes it by itself. Only with orphaned_at
  changed_revision bigint NOT NULL,         -- of the wanted list that made, orphaned or removed it
  remove           boolean NOT NULL DEFAULT false, -- the agent is told to remove it
  CHECK ((orphaned_at IS NULL) = (delete_at IS NULL))
);
CREATE INDEX container_volume_node ON container_volume (node_id);
CREATE UNIQUE INDEX container_volume_name ON container_volume (container_id, name) WHERE NOT remove;

-- Volumes of a node that somebody uses by their Docker name. Nobody's own, so never orphans and never removed.
CREATE TABLE shared_volume (
  id      uuid PRIMARY KEY,
  node_id uuid NOT NULL REFERENCES node (id) ON DELETE CASCADE,
  name    text NOT NULL,
  UNIQUE (node_id, name)
);

-- Every container with a label of ours, as the agent of its node last reported it, orphans too.
CREATE TABLE reported_container (
  node_id           uuid NOT NULL REFERENCES node (id) ON DELETE CASCADE,
  id                uuid NOT NULL,
  generation        bigint NOT NULL,
  consumer          text,
  state             text NOT NULL CHECK (state IN ('pulling', 'starting', 'running', 'restarting', 'stopping', 'stopped', 'exited', 'failed', 'gone')),
  state_since       timestamptz NOT NULL,   -- by the clock of the service
  health            text NOT NULL CHECK (health IN ('none', 'starting', 'healthy', 'unhealthy')),
  started_at        timestamptz,
  finished_at       timestamptz,
  exit_code         integer,
  out_of_memory     boolean NOT NULL,
  image_digest      text,
  memory_used_bytes bigint CHECK (memory_used_bytes >= 0),
  problem           text,
  pull              jsonb,                  -- {layers, layersDone, bytes, bytesDone}
  inspect_hash      text,
  first_seen_at     timestamptz NOT NULL,
  PRIMARY KEY (node_id, id)
);

-- Every volume with a label of ours, likewise.
CREATE TABLE reported_volume (
  node_id       uuid NOT NULL REFERENCES node (id) ON DELETE CASCADE,
  id            uuid NOT NULL,
  name          text NOT NULL,
  docker_name   text NOT NULL,
  consumer      text,
  shared        boolean NOT NULL,
  size_bytes    bigint CHECK (size_bytes >= 0), -- null until it was measured
  first_seen_at timestamptz NOT NULL,
  PRIMARY KEY (node_id, id)
);

-- What Docker says of a container. The agent has blanked the secrets before it left the machine.
CREATE TABLE container_inspect (
  node_id    uuid NOT NULL,
  id         uuid NOT NULL,
  generation bigint NOT NULL,
  hash       text NOT NULL,
  document   bytea NOT NULL,                -- as it came: jsonb takes not every JSON
  PRIMARY KEY (node_id, id),
  FOREIGN KEY (node_id, id) REFERENCES reported_container (node_id, id) ON DELETE CASCADE
);

-- What somebody told to remove of what no other table here knows.
CREATE TABLE orphan_removal (
  node_id      uuid NOT NULL REFERENCES node (id) ON DELETE CASCADE,
  kind         text NOT NULL CHECK (kind IN ('container', 'volume')),
  id           uuid NOT NULL,
  requested_by text NOT NULL,
  revision     bigint NOT NULL,             -- the first wanted list that has it
  PRIMARY KEY (node_id, kind, id)
);

-- A page of logs that somebody waits for right now. A row lives for seconds.
CREATE TABLE log_question (
  id           uuid PRIMARY KEY,
  container_id uuid NOT NULL REFERENCES container (id) ON DELETE CASCADE,
  node_id      uuid NOT NULL REFERENCES node (id) ON DELETE CASCADE,
  cursor       text,
  lines        integer NOT NULL CHECK (lines BETWEEN 1 AND 1000),
  asked_at     timestamptz NOT NULL,
  answer       bytea                        -- the page as JSON, null until it came
);
CREATE INDEX log_question_node ON log_question (node_id);
