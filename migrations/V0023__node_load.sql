-- How loaded the machine of a node is (nodes-71): {seconds, average, busy, waiting}, as its agent sent it.
-- Null: its agent is from before this.
ALTER TABLE node_resources ADD COLUMN load jsonb;
