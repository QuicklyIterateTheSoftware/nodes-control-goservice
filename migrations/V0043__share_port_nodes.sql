-- Ports of a shared network that only named nodes may reach (nodes-138).
-- A task from before this runs on beside the new one, and knows none of it: a table of its own.

CREATE TABLE node_share_port (
  node_id         uuid NOT NULL REFERENCES node_share (node_id) ON DELETE CASCADE,
  port            integer NOT NULL,
  allowed_node_id uuid NOT NULL REFERENCES node (id) ON DELETE CASCADE,
  PRIMARY KEY (node_id, port, allowed_node_id)
);
