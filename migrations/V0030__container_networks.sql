-- The networks of all containers on a node in a swarm, running or not, for the clean-up of overlay networks (nodes-106).
-- Null: the node has not reported with an agent that sends them yet, or is away.
ALTER TABLE docker_agent ADD COLUMN container_networks text[];
