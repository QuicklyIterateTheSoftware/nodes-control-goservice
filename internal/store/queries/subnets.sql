-- name: PutNodeSubnets :exec
INSERT INTO node_subnets (node_id, swarm_state, networks, local_networks, complete, complete_at) VALUES ($1, $2, $3, $4, $5, $6)
ON CONFLICT (node_id) DO UPDATE SET swarm_state = excluded.swarm_state, networks = excluded.networks, local_networks = excluded.local_networks,
  complete = excluded.complete, complete_at = excluded.complete_at;

-- name: ListNodeSubnets :many
SELECT * FROM node_subnets;

-- name: GetNodeSubnets :one
SELECT * FROM node_subnets WHERE node_id = $1;

-- name: DeleteNodeSubnets :execrows
DELETE FROM node_subnets WHERE node_id = $1;

-- name: SetSwarmRange :execrows
UPDATE swarm SET subnets = sqlc.arg(subnets)::text[], network_size = sqlc.arg(network_size)::integer
WHERE id = $1 AND (subnets, network_size) IS DISTINCT FROM (sqlc.arg(subnets)::text[], sqlc.arg(network_size)::integer);

-- name: SetSwarmSubnet :exec
UPDATE node SET swarm_subnet = sqlc.arg(subnet)::cidr, swarm_network_size = sqlc.arg(network_size)::integer WHERE id = $1;

-- name: ListPlatformHosts :many
-- The nodes whose runner says that they are the platform's own machine.
SELECT node_id FROM agent_update WHERE platform_host;

-- name: PutSwarmSwitch :exec
-- A new request replaces the last one.
INSERT INTO swarm_switch (node_id, id, subnet, network_size, requested_at, requested_by, state) VALUES ($1, $2, $3, $4, $5, $6, 'requested')
ON CONFLICT (node_id) DO UPDATE SET id = excluded.id, subnet = excluded.subnet, network_size = excluded.network_size, requested_at = excluded.requested_at,
  requested_by = excluded.requested_by, state = excluded.state, running_at = NULL, problem = NULL, ended_at = NULL;

-- name: ListSwarmSwitches :many
SELECT * FROM swarm_switch ORDER BY node_id;

-- name: GetSwarmSwitch :one
SELECT * FROM swarm_switch WHERE node_id = $1;

-- name: SetSwarmSwitchRunning :exec
UPDATE swarm_switch SET state = 'running', running_at = sqlc.arg(now)::timestamptz WHERE node_id = $1;

-- name: EndSwarmSwitch :exec
UPDATE swarm_switch SET state = $2, problem = $3, ended_at = sqlc.arg(now)::timestamptz WHERE node_id = $1;

-- name: ListOpenSwitchesOf :many
SELECT * FROM swarm_switch WHERE node_id = $1 AND ended_at IS NULL;
