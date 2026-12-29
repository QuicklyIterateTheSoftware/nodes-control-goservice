-- name: SetAgentUpdateWait :exec
INSERT INTO agent_update_wait (node_id, reason, since) VALUES ($1, $2, $3)
ON CONFLICT (node_id) DO UPDATE SET reason = excluded.reason, since = excluded.since;

-- name: ClearAgentUpdateWait :exec
DELETE FROM agent_update_wait WHERE node_id = $1;

-- name: ListAgentUpdateWaits :many
SELECT * FROM agent_update_wait;
