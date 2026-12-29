-- name: PutNodeCleanup :exec
-- A row that has all of it already is not written again.
INSERT INTO node_cleanup (node_id, looked_at, found, others, networks) VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (node_id) DO UPDATE SET looked_at = excluded.looked_at, found = excluded.found, others = excluded.others, networks = excluded.networks
WHERE (node_cleanup.looked_at, node_cleanup.found, node_cleanup.others, node_cleanup.networks) IS DISTINCT FROM (excluded.looked_at, excluded.found, excluded.others, excluded.networks);

-- name: DeleteNodeCleanup :exec
DELETE FROM node_cleanup WHERE node_id = $1;

-- name: ListNodeCleanups :many
-- Those of one node, or all.
SELECT * FROM node_cleanup WHERE sqlc.narg(node_id)::uuid IS NULL OR node_id = sqlc.narg(node_id);

-- name: PutCleanupRemoval :exec
INSERT INTO cleanup_removal (node_id, id, kind, name, at, freed_bytes, problem) VALUES ($1, $2, $3, $4, $5, $6, $7)
ON CONFLICT (node_id, id) DO UPDATE SET kind = excluded.kind, name = excluded.name, at = excluded.at, freed_bytes = excluded.freed_bytes, problem = excluded.problem;

-- name: PutCleanupNetworkRemoval :exec
INSERT INTO cleanup_network_removal (node_id, id, name, at, problem) VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (node_id, id) DO UPDATE SET name = excluded.name, at = excluded.at, problem = excluded.problem;

-- name: ListCleanupRemovalsOf :many
-- The newest first.
SELECT * FROM cleanup_removal WHERE node_id = $1 AND at >= sqlc.arg(since) ORDER BY at DESC, id;

-- name: ListCleanupNetworkRemovalsOf :many
-- The newest first.
SELECT * FROM cleanup_network_removal WHERE node_id = $1 AND at >= sqlc.arg(since) ORDER BY at DESC, id;

-- name: DeleteOldCleanupRemovals :exec
DELETE FROM cleanup_removal WHERE at < sqlc.arg(since);

-- name: DeleteOldCleanupNetworkRemovals :exec
DELETE FROM cleanup_network_removal WHERE at < sqlc.arg(since);

-- name: SumCleanupRemovals :many
-- For each node that has any, or for one node. last_removed_at means nothing when removed is 0.
SELECT node_id, count(*) FILTER (WHERE problem IS NULL)::integer AS removed, least(coalesce(sum(freed_bytes), 0), 9223372036854775807)::bigint AS freed_bytes,
  count(problem)::integer AS failed, coalesce(max(at) FILTER (WHERE problem IS NULL), 'epoch')::timestamptz AS last_removed_at
FROM cleanup_removal WHERE at >= sqlc.arg(since) AND (sqlc.narg(node_id)::uuid IS NULL OR node_id = sqlc.narg(node_id)) GROUP BY node_id;

-- name: SumCleanupNetworkRemovals :many
-- As SumCleanupRemovals. They free no space.
SELECT node_id, count(*) FILTER (WHERE problem IS NULL)::integer AS removed, count(problem)::integer AS failed,
  coalesce(max(at) FILTER (WHERE problem IS NULL), 'epoch')::timestamptz AS last_removed_at
FROM cleanup_network_removal WHERE at >= sqlc.arg(since) AND (sqlc.narg(node_id)::uuid IS NULL OR node_id = sqlc.narg(node_id)) GROUP BY node_id;
