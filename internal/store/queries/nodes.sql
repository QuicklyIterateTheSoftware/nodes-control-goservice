-- name: LockNetwork :one
SELECT * FROM network FOR UPDATE;

-- name: GetNetwork :one
SELECT * FROM network;

-- name: BumpRevision :one
UPDATE network SET revision = revision + 1 RETURNING revision;

-- name: ListNodes :many
SELECT * FROM node ORDER BY target_name, id;

-- name: GetNode :one
SELECT * FROM node WHERE id = $1;

-- name: GetNodeByTargetName :one
SELECT * FROM node WHERE target_name = $1 ORDER BY name IS NULL, id LIMIT 1;

-- name: PutTarget :exec
INSERT INTO node (id, target_name, name_problem, revision) VALUES ($1, $2, 'in-use', 0)
ON CONFLICT (id) DO UPDATE SET target_name = excluded.target_name;

-- name: SetName :exec
UPDATE node SET name = $2, name_problem = $3, revision = $4 WHERE id = $1;

-- name: JoinNode :exec
UPDATE node SET address = $2, public_key = $3, signing_key = $4, joined_at = $5, last_contact_at = NULL, revision = $6 WHERE id = $1;

-- name: SetNodeRevision :exec
UPDATE node SET revision = $2 WHERE id = $1;

-- name: LeaveNode :exec
UPDATE node SET address = NULL, public_key = NULL, signing_key = NULL, joined_at = NULL, last_contact_at = NULL,
  memory_limit_mb = DEFAULT WHERE id = $1;

-- name: SetMemoryLimit :exec
UPDATE node SET memory_limit_mb = $2 WHERE id = $1;

-- name: SetLastContact :exec
UPDATE node SET last_contact_at = sqlc.arg(now)::timestamptz
WHERE id = $1 AND (last_contact_at IS NULL OR last_contact_at < sqlc.arg(before)::timestamptz);

-- name: DeleteNode :execrows
DELETE FROM node WHERE id = $1;

-- name: PutJoinToken :exec
INSERT INTO join_token (node_id, token_hash, created_by, expires_at, memory_limit_mb) VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (node_id) DO UPDATE
SET token_hash = excluded.token_hash, created_by = excluded.created_by, expires_at = excluded.expires_at,
  memory_limit_mb = excluded.memory_limit_mb, used_at = NULL;

-- name: GetJoinToken :one
SELECT * FROM join_token WHERE token_hash = $1;

-- name: UseJoinToken :exec
UPDATE join_token SET used_at = $2 WHERE node_id = $1;

-- name: DeleteJoinToken :exec
DELETE FROM join_token WHERE node_id = $1;

-- name: ListJoinTokens :many
SELECT node_id, expires_at, used_at FROM join_token;

-- name: ListPublicAddresses :many
SELECT * FROM public_address ORDER BY node_id, purpose, address, protocol, port;

-- name: DeletePublicAddresses :exec
DELETE FROM public_address WHERE node_id = $1;

-- name: InsertPublicAddress :exec
INSERT INTO public_address (node_id, address, protocol, port, purpose) VALUES ($1, $2, $3, $4, $5);

-- name: ListAllowedPorts :many
SELECT * FROM allowed_port ORDER BY node_id, port, protocol;

-- name: DeleteAllowedPorts :exec
DELETE FROM allowed_port WHERE node_id = $1;

-- name: InsertAllowedPort :exec
INSERT INTO allowed_port (node_id, protocol, port) VALUES ($1, $2, $3);

-- name: UseAgentToken :execrows
INSERT INTO agent_token (node_id, token_id, expires_at) VALUES ($1, $2, $3) ON CONFLICT DO NOTHING;

-- name: DeleteExpiredAgentTokens :exec
DELETE FROM agent_token WHERE expires_at < $1;
