-- The list of nodes is this service's own, and no more that of the targets of qits-system (nodes-143). Nothing of a node changes here: its id,
-- name, keys and containers stay. A task from before this runs on beside the new one, and can come back.

-- The targets of qits-system that were ever seen. Each gives a node once: a node that was removed here does not come back with its target.
CREATE TABLE system_target (
  id      uuid PRIMARY KEY,
  name    text NOT NULL,                              -- as qits-system last said it: only a change of it can rename the node
  node_id uuid REFERENCES node (id) ON DELETE SET NULL -- its node, mostly of the same id. Null: that one was removed here
);
CREATE INDEX system_target_node ON system_target (node_id);
INSERT INTO system_target (id, name, node_id) SELECT id, target_name, id FROM node;

-- A task from before this deletes every node that qits-system has no target for, with its containers. It may not any more: only a transaction
-- that says nodes.delete deletes one. For the others the row stays and nothing fails, as if it had been gone already.
CREATE FUNCTION node_stays() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF current_setting('nodes.delete', true) = 'on' THEN
    RETURN OLD;
  END IF;
  RETURN NULL;
END $$;
CREATE TRIGGER node_stays BEFORE DELETE ON node FOR EACH ROW EXECUTE FUNCTION node_stays();
