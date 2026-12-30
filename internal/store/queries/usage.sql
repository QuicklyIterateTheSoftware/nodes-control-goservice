-- name: ListContainerReferences :many
-- What the consumers call their containers on a node, and which service owns each.
SELECT id, consumer, reference, owner FROM container WHERE node_id = $1;

-- name: GetContainerUsageSeries :one
SELECT container_id, owner_service, node, cores, node_memory_bytes, disk_measured, every_seconds, points, started_at, updated_at, ended_at
FROM container_usage_series
WHERE container_id = $1;

-- name: GetContainerUsageSeriesForUpdate :one
SELECT container_id, owner_service, node, cores, node_memory_bytes, disk_measured, every_seconds, points, started_at, updated_at, ended_at
FROM container_usage_series
WHERE container_id = $1
FOR UPDATE;

-- name: UpsertContainerUsageSeries :exec
INSERT INTO container_usage_series (
  container_id, owner_service, node, cores, node_memory_bytes, disk_measured, every_seconds, points, started_at, updated_at, ended_at
) VALUES (
  $1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11
)
ON CONFLICT (container_id) DO UPDATE SET
  owner_service     = coalesce(container_usage_series.owner_service, EXCLUDED.owner_service),
  node              = EXCLUDED.node,
  cores             = coalesce(EXCLUDED.cores, container_usage_series.cores),
  node_memory_bytes = coalesce(EXCLUDED.node_memory_bytes, container_usage_series.node_memory_bytes),
  disk_measured     = EXCLUDED.disk_measured,
  every_seconds     = EXCLUDED.every_seconds,
  points            = EXCLUDED.points,
  started_at        = LEAST(container_usage_series.started_at, EXCLUDED.started_at),
  updated_at        = EXCLUDED.updated_at,
  ended_at          = coalesce(EXCLUDED.ended_at, container_usage_series.ended_at);

-- name: PruneContainerUsageSeries :exec
DELETE FROM container_usage_series WHERE coalesce(ended_at, updated_at) < $1;
