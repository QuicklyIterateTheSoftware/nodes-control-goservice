-- What NodesChanged has not told yet (docs/contract.md, section 11).

ALTER TABLE network ADD COLUMN told_at timestamptz; -- when the last one was published

-- No reference to node: that a node is gone has to be told too.
CREATE TABLE untold (
  node_id uuid NOT NULL,
  change  text NOT NULL,
  hurry   boolean NOT NULL, -- false: an agent reported it, and it can wait longer
  PRIMARY KEY (node_id, change)
);
