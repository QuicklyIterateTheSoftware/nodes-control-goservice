-- The end of the log of a swarm service that somebody waits for right now (nodes-76). A row lives for seconds.
-- A task from before this runs on beside the new one: nothing that it writes needs a value for a new column.

CREATE TABLE service_log_question (
  id         uuid PRIMARY KEY,
  service_id uuid NOT NULL REFERENCES service (id) ON DELETE CASCADE,
  node_id    uuid NOT NULL REFERENCES node (id) ON DELETE CASCADE,
  task_id    text,
  lines      integer NOT NULL CHECK (lines BETWEEN 1 AND 200),
  asked_at   timestamptz NOT NULL,
  answer     bytea                          -- the answer as JSON, null until it came
);
CREATE INDEX service_log_question_node ON service_log_question (node_id);
