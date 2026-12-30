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

-- name: InsertCleanupRun :exec
INSERT INTO cleanup_run (id, node_id, remove, unused_for_seconds, asked_by, asked_at, state, things) VALUES ($1, $2, $3, $4, $5, $6, 'asked', '[]');

-- name: GetCleanupRun :one
SELECT * FROM cleanup_run WHERE id = $1;

-- name: ListOpenCleanupRuns :many
-- Those that have not ended, of one node, or of all.
SELECT * FROM cleanup_run WHERE ended_at IS NULL AND (sqlc.narg(node_id)::uuid IS NULL OR node_id = sqlc.narg(node_id)) ORDER BY asked_at, id;

-- name: TakeCleanupRun :exec
-- What the agent says of one that has not ended. What was due stays as it was at the look.
UPDATE cleanup_run SET state = $2, removed = $3, freed_bytes = $4, failed = $5, problem = $6, ended_at = $7, looked_at = $8, things = $9, due_count = $10, due_bytes = $11
WHERE id = $1 AND ended_at IS NULL;

-- name: ListCleanupRunsOf :many
-- The newest first, without the things.
SELECT id, node_id, remove, unused_for_seconds, asked_by, asked_at, state, looked_at, '[]'::jsonb AS things, due_count, due_bytes, removed, freed_bytes, failed, ended_at, problem
FROM cleanup_run WHERE node_id = $1 AND asked_at >= sqlc.arg(since) ORDER BY asked_at DESC, id;

-- name: DeleteOldCleanupRuns :exec
DELETE FROM cleanup_run WHERE asked_at < sqlc.arg(since);
