-- What a service was before its present definition, what a definition would change, and what the agents say more of a result (nodes-72).
-- A task from before this runs on beside the new one: nothing that it writes needs a value for a new column.

ALTER TABLE docker_agent
  ADD COLUMN service_abilities text[] NOT NULL DEFAULT '{}'; -- of a manager: what its agent can do with services beyond its first version

ALTER TABLE service_result
  ADD COLUMN healthy_since timestamptz,     -- all tasks run this version and are healthy, also while it is pending
  ADD COLUMN image_local   boolean,         -- the image was the one that the node had. Null: the agent does not say
  ADD COLUMN returns_to    bigint;          -- the generation whose definition this one brings back

-- The definitions that were healthy before the present one: at most the one that can be put back, and the one before that until the present one is healthy.
CREATE TABLE service_version (
  service_id   uuid NOT NULL REFERENCES service (id) ON DELETE CASCADE,
  generation   bigint NOT NULL,             -- the one that brought it
  spec         jsonb NOT NULL,              -- this and what follows are as in service
  consumer     text NOT NULL,
  replicas     integer NOT NULL,
  volume_names text[] NOT NULL,
  secret_names text[] NOT NULL,
  asked_swarm  text NOT NULL,
  asked_node   text NOT NULL,
  asked_replicas integer NOT NULL,
  salt         bytea NOT NULL,
  request_mac  bytea NOT NULL,
  PRIMARY KEY (service_id, generation)
);

-- Its secrets, as they were in service_secret.
CREATE TABLE service_version_secret (
  service_id uuid NOT NULL,
  generation bigint NOT NULL,
  node_id    uuid NOT NULL REFERENCES node (id) ON DELETE CASCADE,
  sealed     bytea NOT NULL,
  sealed_for text NOT NULL,
  PRIMARY KEY (service_id, generation, node_id),
  FOREIGN KEY (service_id, generation) REFERENCES service_version (service_id, generation) ON DELETE CASCADE
);

-- A definition that somebody waits right now to have compared. A row lives for seconds.
CREATE TABLE service_question (
  id       uuid PRIMARY KEY,
  node_id  uuid NOT NULL REFERENCES node (id) ON DELETE CASCADE,
  service  jsonb NOT NULL,                  -- as the wanted list has it. Its secrets are sealed for the node
  asked_at timestamptz NOT NULL,
  answer   bytea                            -- as JSON, null until it came
);
CREATE INDEX service_question_node ON service_question (node_id);
