-- Containers can mount directories of their node (nodes-32). A task from before this runs on beside the new one, and does not
-- write the column: hence the default.
ALTER TABLE docker_agent
  ADD COLUMN directories boolean NOT NULL DEFAULT false; -- its agent can mount them. One from before does not say so
