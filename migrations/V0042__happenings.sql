-- What is told of a node: lost and back, its maintenance, and containers killed for memory (nodes-144).
-- A task from before this runs on beside the new one, and reads and writes none of it: the tables are new.

-- The nodes that are told as lost, so that each loss and each return is told once.
CREATE TABLE node_lost (
  node_id uuid PRIMARY KEY REFERENCES node (id) ON DELETE CASCADE,
  since   timestamptz NOT NULL              -- the last call of its agent before that
);
-- Who is away already is no news.
INSERT INTO node_lost (node_id, since)
SELECT n.id, GREATEST(n.last_contact_at, d.last_call_at) FROM node n LEFT JOIN docker_agent d ON d.node_id = n.id
WHERE n.address IS NOT NULL AND GREATEST(n.last_contact_at, d.last_call_at) < now() - interval '5 minutes';

-- The events of a node. Each is written with what it tells, and stays due until the event stream has it. No reference to
-- the node: what happened is told although the node is deleted meanwhile.
CREATE TABLE happening (
  id          uuid PRIMARY KEY,             -- of the event, so that a second try is the same event
  seq         bigint GENERATED ALWAYS AS IDENTITY,
  name        text NOT NULL,
  about       text NOT NULL,                -- what it is about: the node, or the container or service on it
  occurred_at timestamptz NOT NULL,
  description text NOT NULL,
  payload     jsonb NOT NULL,
  written_at  timestamptz NOT NULL,
  told_at     timestamptz                   -- null: still due. Kept for a day after that
);
CREATE INDEX happening_due ON happening (seq) WHERE told_at IS NULL;
CREATE INDEX happening_about ON happening (name, about, written_at);
