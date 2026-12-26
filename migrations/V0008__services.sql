-- The swarm services that the control service assigns to the acting manager of a swarm, and what the agents say of them
-- (nodes-14). A task from before this runs on beside the new one: nothing that it writes needs a value for a new column.

-- A Docker swarm that a manager reported.
CREATE TABLE swarm (
  id          text PRIMARY KEY,             -- the one that Docker gives it
  acting_node uuid REFERENCES node (id) ON DELETE SET NULL, -- the one manager that carries out what is wanted
  managers    integer NOT NULL
);

-- The machines of a swarm, as its managers see them. Which of them is a node here: docker_agent.swarm_node_id.
CREATE TABLE swarm_node (
  swarm_id     text NOT NULL REFERENCES swarm (id) ON DELETE CASCADE,
  id           text NOT NULL,
  hostname     text NOT NULL,
  role         text NOT NULL,               -- manager or worker. This and what follows are Docker's words, as they came
  state        text NOT NULL,
  availability text NOT NULL,
  PRIMARY KEY (swarm_id, id)
);

ALTER TABLE docker_agent
  ADD COLUMN swarm_node_id     text,        -- the node's id in its swarm. Null outside of one, and for an agent from before
  ADD COLUMN swarm_answers     boolean NOT NULL DEFAULT false, -- a manager's last report had the state of the swarm
  ADD COLUMN services_revision bigint NOT NULL DEFAULT 0, -- as applied_revision, for the services
  ADD COLUMN volume_names      text[] NOT NULL DEFAULT '{}', -- of all volumes of a node in a swarm, sorted
  ADD COLUMN upstream_dns      text[] NOT NULL DEFAULT '{}'; -- of a manager: the DNS servers of its machine

-- What a consumer requested, or took over.
CREATE TABLE service (
  id                    uuid PRIMARY KEY,   -- the consumer chooses it
  swarm_id              text NOT NULL REFERENCES swarm (id),
  name                  text,               -- in Docker. Null until a takeover is done
  application           text,               -- only of one that was taken over: the label that it was found by
  consumer              text NOT NULL,
  generation            bigint NOT NULL CHECK (generation >= 1),
  operation             text NOT NULL CHECK (operation IN ('deploy', 'restart', 'scale', 'takeover')), -- of this generation
  deployment            text,               -- the consumer's word for this generation
  wanted                text NOT NULL CHECK (wanted IN ('running', 'ended', 'released')),
  replicas              integer CHECK (replicas >= 0), -- null until a takeover is done
  begun                 boolean NOT NULL DEFAULT false, -- a manager reported that it has begun this generation
  served                boolean NOT NULL DEFAULT false, -- some manager was given a wanted list with the service
  spec                  jsonb,              -- the last definition without its secrets. Null until the first one
  spec_generation       bigint,             -- the generation that brought it
  spec_healthy          boolean NOT NULL DEFAULT false, -- that generation got healthy
  volume_names          text[] NOT NULL DEFAULT '{}', -- of the definition
  secret_names          text[] NOT NULL DEFAULT '{}',
  asked_swarm           text NOT NULL,      -- how the request named the swarm, the node and the replicas: to know it again
  asked_node            text NOT NULL DEFAULT '',
  asked_replicas        integer,
  salt                  bytea,              -- the key of request_mac
  request_mac           bytea,              -- HMAC-SHA256 of the rest of the request with the definition
  requested_at          timestamptz NOT NULL,
  requested_by          text NOT NULL,
  changed_at            timestamptz NOT NULL, -- the last change of what is wanted
  changed_revision      bigint NOT NULL,    -- the wanted list with that change
  UNIQUE (swarm_id, name),
  UNIQUE (swarm_id, application),
  CHECK ((spec IS NULL) = (spec_generation IS NULL) AND (spec IS NULL) = (request_mac IS NULL) AND (salt IS NULL) = (request_mac IS NULL))
);

-- The secrets of a definition, once for each manager that was known when it came. Only that manager's agent can open them.
CREATE TABLE service_secret (
  service_id uuid NOT NULL REFERENCES service (id) ON DELETE CASCADE,
  node_id    uuid NOT NULL REFERENCES node (id) ON DELETE CASCADE,
  sealed     bytea NOT NULL,
  sealed_for text NOT NULL,                 -- the public key that they are sealed with
  PRIMARY KEY (service_id, node_id)
);

-- What became of each generation, the last 20 of a service. One that is not pending never changes.
CREATE TABLE service_result (
  service_id   uuid NOT NULL REFERENCES service (id) ON DELETE CASCADE,
  generation   bigint NOT NULL,
  operation    text NOT NULL,
  deployment   text,
  outcome      text NOT NULL CHECK (outcome IN ('pending', 'healthy', 'rolled-back', 'failed', 'superseded')),
  kept         boolean NOT NULL DEFAULT false, -- the tasks of the version before run on
  reason       text,                        -- for programs
  problem      text,                        -- for people
  failed_tasks jsonb NOT NULL DEFAULT '[]', -- with the end of their logs
  image_digest text,
  requested_at timestamptz NOT NULL,
  requested_by text NOT NULL,
  at           timestamptz,                 -- when it was decided
  PRIMARY KEY (service_id, generation)
);

-- Every service with a label of ours, as the acting manager last reported it, orphans too.
CREATE TABLE reported_service (
  swarm_id      text NOT NULL REFERENCES swarm (id) ON DELETE CASCADE,
  id            uuid NOT NULL,
  name          text NOT NULL,
  consumer      text,
  generation    bigint NOT NULL,
  state         text NOT NULL CHECK (state IN ('pulling', 'updating', 'rolling-back', 'running', 'degraded', 'stopped', 'gone')),
  state_since   timestamptz NOT NULL,       -- by the clock of the service
  problem       text,
  image         text NOT NULL,
  replicas      integer NOT NULL,
  running       integer NOT NULL,
  update_status jsonb,                      -- {state, startedAt, message}, Docker's
  tasks         jsonb NOT NULL,
  inspect_hash  text,
  first_seen_at timestamptz NOT NULL,
  content_hash  bytea NOT NULL,             -- of what was reported: most reports repeat it
  PRIMARY KEY (swarm_id, id)
);

-- What Docker says of a service. The agent has blanked the secrets before it left the machine.
CREATE TABLE service_inspect (
  swarm_id text NOT NULL,
  id       uuid NOT NULL,
  hash     text NOT NULL,
  document bytea NOT NULL,                  -- as it came: jsonb takes not every JSON
  PRIMARY KEY (swarm_id, id),
  FOREIGN KEY (swarm_id, id) REFERENCES reported_service (swarm_id, id) ON DELETE CASCADE
);

-- Services that qits-deployments started and nobody has taken over, as the acting manager last reported them.
CREATE TABLE unmanaged_service (
  swarm_id    text NOT NULL REFERENCES swarm (id) ON DELETE CASCADE,
  name        text NOT NULL,
  application text NOT NULL,
  image       text NOT NULL,
  PRIMARY KEY (swarm_id, name)
);

-- The containers of Swarm's tasks, from the agent of the machine that each runs on.
CREATE TABLE task_container (
  node_id       uuid NOT NULL REFERENCES node (id) ON DELETE CASCADE,
  id            text NOT NULL,
  task          text NOT NULL,
  state         text NOT NULL,
  health        text NOT NULL CHECK (health IN ('none', 'starting', 'healthy', 'unhealthy')),
  exit_code     integer,
  out_of_memory boolean NOT NULL,
  PRIMARY KEY (node_id, id)
);

-- A service can be an orphan too. Its node is the acting manager.
ALTER TABLE orphan_removal DROP CONSTRAINT orphan_removal_kind_check;
ALTER TABLE orphan_removal ADD CONSTRAINT orphan_removal_kind_check CHECK (kind IN ('container', 'volume', 'service'));
