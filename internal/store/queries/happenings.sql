-- name: InsertHappening :exec
INSERT INTO happening (id, name, about, occurred_at, description, payload, written_at) VALUES ($1, $2, $3, $4, $5, $6, $7);

-- name: AnyHappeningDue :one
SELECT EXISTS (SELECT FROM happening WHERE told_at IS NULL);

-- name: LockDueHappenings :many
SELECT * FROM happening WHERE told_at IS NULL ORDER BY seq FOR UPDATE;

-- name: SetHappeningTold :exec
UPDATE happening SET told_at = sqlc.arg(now)::timestamptz WHERE id = $1;

-- name: ForgetHappenings :exec
DELETE FROM happening WHERE told_at < sqlc.arg(before)::timestamptz;

-- name: HappenedSince :one
SELECT EXISTS (SELECT FROM happening WHERE name = $1 AND about = $2 AND written_at > sqlc.arg(after)::timestamptz);

-- name: ListContacts :many
-- When the agent of each node that has joined last called: either of its two processes.
SELECT n.id, n.target_name, n.last_contact_at, d.last_call_at, l.since AS lost_since
FROM node n LEFT JOIN docker_agent d ON d.node_id = n.id LEFT JOIN node_lost l ON l.node_id = n.id
WHERE n.address IS NOT NULL ORDER BY n.id;

-- name: PutNodeLost :execrows
INSERT INTO node_lost (node_id, since) VALUES ($1, $2) ON CONFLICT DO NOTHING;

-- name: DeleteNodeLost :execrows
DELETE FROM node_lost WHERE node_id = $1;

-- name: GetServiceOfTask :one
-- The service that a swarm task belongs to, as its manager last reported it.
SELECT r.id, r.name, r.consumer FROM reported_service r WHERE r.tasks @> jsonb_build_array(jsonb_build_object('id', sqlc.arg(task)::text)) LIMIT 1;
