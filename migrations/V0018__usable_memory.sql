-- How much memory of a node containers may use (nodes-64), in MiB. Null: what was measured, less what the machine keeps.
ALTER TABLE node ADD COLUMN usable_memory_mb integer CHECK (usable_memory_mb > 0);

-- What uses memory on the machine beside the containers of its wanted list, as its agent measured both at one moment.
-- Null: its agent is from before this, or has not measured yet.
ALTER TABLE docker_agent ADD COLUMN memory_others_bytes bigint CHECK (memory_others_bytes >= 0);
