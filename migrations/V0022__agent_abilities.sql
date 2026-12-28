-- What the agent of a node can do with containers beyond its first versions, by name (nodes-70). A task from before this runs on beside
-- the new one, and does not write the column: hence the default.
ALTER TABLE docker_agent
  ADD COLUMN abilities text[] NOT NULL DEFAULT '{}'; -- one from before does not say so
