-- name: PutNodeManaged :exec
-- Every other change of a report comes here too, so only what differs is written: a list that stays as it is keeps its place outside of the row.
-- reported_at is of the images: it stays while they do.
INSERT INTO node_managed (node_id, images, volumes, configs, secrets, reported_at, looked_at)
VALUES ($1, $2, $3, $4, $5, $6, $7)
ON CONFLICT (node_id) DO UPDATE SET
  images      = CASE WHEN node_managed.images = EXCLUDED.images THEN node_managed.images ELSE EXCLUDED.images END,
  volumes     = CASE WHEN node_managed.volumes = EXCLUDED.volumes THEN node_managed.volumes ELSE EXCLUDED.volumes END,
  configs     = CASE WHEN node_managed.configs = EXCLUDED.configs THEN node_managed.configs ELSE EXCLUDED.configs END,
  secrets     = CASE WHEN node_managed.secrets = EXCLUDED.secrets THEN node_managed.secrets ELSE EXCLUDED.secrets END,
  reported_at = CASE WHEN node_managed.images = EXCLUDED.images THEN node_managed.reported_at ELSE EXCLUDED.reported_at END,
  looked_at   = EXCLUDED.looked_at,
  silent_since = NULL
WHERE node_managed.silent_since IS NOT NULL OR (node_managed.images, node_managed.volumes, node_managed.configs, node_managed.secrets, node_managed.looked_at)
  IS DISTINCT FROM (EXCLUDED.images, EXCLUDED.volumes, EXCLUDED.configs, EXCLUDED.secrets, EXCLUDED.looked_at);

-- name: SetManagedLooked :exec
-- The agent looked again, and found the same.
UPDATE node_managed SET looked_at = sqlc.arg(looked)::timestamptz WHERE node_id = $1 AND looked_at IS DISTINCT FROM sqlc.arg(looked)::timestamptz;

-- name: SetManagedSilent :exec
-- A report had no list. That of before stays, and is as old as the report before.
UPDATE node_managed SET silent_since = sqlc.arg(since)::timestamptz WHERE node_id = $1 AND silent_since IS NULL;

-- name: GetNodeImages :one
-- An agent from before nodes-154 does not say when it looked. It repeats its list with every report, also while its looks fail: then its clean-up, which
-- looks by itself, fails too. So the list is as old as the last report that had it, or as the last look of the clean-up.
SELECT m.images, coalesce(m.looked_at, least(coalesce(m.silent_since, d.reported_at, m.reported_at), c.looked_at))::timestamptz AS looked_at
FROM node_managed m LEFT JOIN docker_agent d ON d.node_id = m.node_id LEFT JOIN node_cleanup c ON c.node_id = m.node_id WHERE m.node_id = $1;

-- name: KeepRemovedImages :exec
-- The list of a node whose machine is none any more, or whose keys another one may have now.
INSERT INTO removed_node_images (node_id, target_name, images, looked_at, removed_at)
SELECT n.id, n.target_name, m.images, coalesce(m.looked_at, least(coalesce(m.silent_since, d.reported_at, m.reported_at), c.looked_at)), sqlc.arg(now)::timestamptz
FROM node_managed m JOIN node n ON n.id = m.node_id LEFT JOIN docker_agent d ON d.node_id = m.node_id LEFT JOIN node_cleanup c ON c.node_id = m.node_id
WHERE m.node_id = $1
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
