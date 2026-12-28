-- The proxy for the programs of a machine (nodes-45), off until an admin switches it on.
-- A task from before this runs on beside the new one: it neither names the column nor needs it.
ALTER TABLE node ADD COLUMN proxy boolean NOT NULL DEFAULT false;
