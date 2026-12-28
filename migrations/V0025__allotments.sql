-- How much memory of a node a service may use (nodes-65). A service is the subject of its token. A service without a row gets
-- nothing on that node, once allotments_apply is set there.
CREATE TABLE allotment (
  node_id uuid    NOT NULL REFERENCES node ON DELETE CASCADE,
  service text    NOT NULL,
  percent integer NOT NULL CHECK (percent BETWEEN 0 AND 100), -- of the usable memory of the node
  PRIMARY KEY (node_id, service)
);

-- Whether the allotments of a node decide anything. Without it, as for every node now, they are only shown.
ALTER TABLE node ADD COLUMN allotments_apply boolean NOT NULL DEFAULT false;

-- The containers that a service below its allotment was refused for want of memory. While it goes on asking, services that have
-- used up theirs get no new container on that node.
CREATE TABLE memory_turn (
  node_id      uuid        NOT NULL REFERENCES node ON DELETE CASCADE,
  container_id uuid        NOT NULL, -- which may not be there: its request was refused
  service      text        NOT NULL,
  asked_at     timestamptz NOT NULL, -- when it was refused last
  PRIMARY KEY (node_id, container_id)
);
