-- name: PutNodeManaged :exec
INSERT INTO node_managed (node_id, images, volumes, configs, secrets, reported_at, looked_at)
VALUES ($1, $2, $3, $4, $5, $6, $7)
ON CONFLICT (node_id) DO UPDATE SET
  images      = EXCLUDED.images,
  volumes     = EXCLUDED.volumes,
  configs     = EXCLUDED.configs,
  secrets     = EXCLUDED.secrets,
  reported_at = EXCLUDED.reported_at,
  looked_at   = EXCLUDED.looked_at;

-- name: SetManagedLooked :exec
-- The agent looked again, and found the same.
UPDATE node_managed SET looked_at = sqlc.arg(looked)::timestamptz WHERE node_id = $1 AND looked_at IS DISTINCT FROM sqlc.arg(looked)::timestamptz;

-- name: KeepRemovedImages :exec
-- The list of a node whose machine is none any more, or whose keys another one may have now.
INSERT INTO removed_node_images (node_id, target_name, images, looked_at, removed_at)
SELECT n.id, n.target_name, m.images, coalesce(m.looked_at, m.reported_at), sqlc.arg(now)::timestamptz
FROM node_managed m JOIN node n ON n.id = m.node_id WHERE m.node_id = $1
ON CONFLICT DO NOTHING;

-- name: ListRemovedImages :many
-- The last removal first.
SELECT * FROM removed_node_images WHERE removed_at > sqlc.arg(since) AND (sqlc.narg(node)::uuid IS NULL OR node_id = sqlc.narg(node)) ORDER BY removed_at DESC, node_id;

-- name: DeleteOldRemovedImages :exec
DELETE FROM removed_node_images WHERE removed_at <= sqlc.arg(since);

-- name: GetNodeManaged :one
SELECT * FROM node_managed WHERE node_id = $1;

-- name: ListNodeManaged :many
SELECT * FROM node_managed;

-- name: DeleteNodeManaged :exec
DELETE FROM node_managed WHERE node_id = $1;

-- name: ListInspectsOf :many
SELECT id, document FROM container_inspect WHERE node_id = $1;

-- name: ListTaskContainersOf :many
SELECT * FROM task_container WHERE node_id = $1;
