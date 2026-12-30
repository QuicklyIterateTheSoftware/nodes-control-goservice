-- name: RecordNodeDiskLow :exec
-- Keeps the lowest figure of the interval, also over a restart. A node that is gone gets no row.
INSERT INTO node_disk_history (node_id, at, lowest_free_bytes, total_bytes)
SELECT n.id, sqlc.arg('at')::timestamptz, sqlc.arg('lowest_free_bytes')::bigint, sqlc.arg('total_bytes')::bigint
FROM node n WHERE n.id = sqlc.arg('node_id')::uuid
ON CONFLICT (node_id, at) DO UPDATE SET
    lowest_free_bytes = EXCLUDED.lowest_free_bytes,
    total_bytes = EXCLUDED.total_bytes
WHERE EXCLUDED.lowest_free_bytes < node_disk_history.lowest_free_bytes;

-- name: ListNodeDiskHistory :many
SELECT * FROM node_disk_history WHERE node_id = $1 AND at >= $2 ORDER BY at;

-- name: PruneNodeDiskHistory :exec
DELETE FROM node_disk_history WHERE at < $1;
