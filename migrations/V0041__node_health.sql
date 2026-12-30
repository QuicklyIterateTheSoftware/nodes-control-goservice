-- Why a node takes no new containers now, as its agent finds out (nodes-145). Null: nothing is wrong, or the agent is from before this.
-- A task from before this runs on beside the new one, and does not write it.

ALTER TABLE docker_agent
  ADD COLUMN health       jsonb,       -- [{check, problem}], never empty
  ADD COLUMN health_since timestamptz, -- since when these checks fail
  ADD CONSTRAINT docker_agent_health CHECK ((health IS NULL) = (health_since IS NULL));
