-- name: PutNodeManaged :exec
INSERT INTO node_managed (node_id, images, volumes, configs, secrets, reported_at)
VALUES ($1, $2, $3, $4, $5, $6)
ON CONFLICT (node_id) DO UPDATE SET
  images      = EXCLUDED.images,
  volumes     = EXCLUDED.volumes,
  configs     = EXCLUDED.configs,
  secrets     = EXCLUDED.secrets,
  reported_at = EXCLUDED.reported_at;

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
