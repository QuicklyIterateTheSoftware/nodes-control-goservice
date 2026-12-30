-- name: SetAgentUpdateWait :exec
INSERT INTO agent_update_wait (node_id, reason, since) VALUES ($1, $2, $3)
ON CONFLICT (node_id) DO UPDATE SET reason = excluded.reason, since = excluded.since;

-- name: ClearAgentUpdateWait :exec
DELETE FROM agent_update_wait WHERE node_id = $1;

-- name: ListAgentUpdateWaits :many
SELECT * FROM agent_update_wait;

-- name: MarkAgentUpdateBehind :exec
INSERT INTO agent_update_behind (node_id, since) VALUES ($1, $2)
ON CONFLICT (node_id) DO NOTHING;

-- name: DeferAgentUpdate :exec
INSERT INTO agent_update_behind (node_id, since, deferred_at) VALUES ($1, $2, $3)
ON CONFLICT (node_id) DO UPDATE SET deferred_at = excluded.deferred_at;

-- name: ClearAgentUpdateDeferred :exec
UPDATE agent_update_behind SET deferred_at = NULL WHERE node_id = $1;

-- name: ClearAgentUpdateBehind :exec
DELETE FROM agent_update_behind WHERE node_id = $1;

-- name: ListAgentUpdateBehind :many
SELECT * FROM agent_update_behind;
