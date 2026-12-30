-- name: IsMaintenanceKnown :one
-- Whether there is anything to look after at all.
SELECT (EXISTS (SELECT FROM maintenance_window) OR EXISTS (SELECT FROM maintenance_schedule) OR EXISTS (SELECT FROM maintenance_stop)
  OR EXISTS (SELECT FROM maintenance_told))::boolean;

-- name: ListMaintenanceWindows :many
SELECT * FROM maintenance_window;

-- name: PutMaintenanceWindow :exec
INSERT INTO maintenance_window (node_id, starts_at, ends_at, reason, containers, set_by, set_at) VALUES ($1, $2, $3, $4, $5, $6, $7)
ON CONFLICT (node_id) DO UPDATE SET starts_at = excluded.starts_at, ends_at = excluded.ends_at, reason = excluded.reason, containers = excluded.containers,
  set_by = excluded.set_by, set_at = excluded.set_at;

-- name: DeleteMaintenanceWindow :execrows
DELETE FROM maintenance_window WHERE node_id = $1;

-- name: ListMaintenanceSchedules :many
SELECT * FROM maintenance_schedule ORDER BY created_at, id;

-- name: InsertMaintenanceSchedule :exec
INSERT INTO maintenance_schedule (id, node_id, days, start_time, end_time, zone, reason, containers, created_by, created_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10);

-- name: EndMaintenanceOccurrence :exec
UPDATE maintenance_schedule SET ended_at = sqlc.arg(at)::timestamptz WHERE id = $1 AND node_id = $2;

-- name: DeleteMaintenanceSchedule :execrows
DELETE FROM maintenance_schedule WHERE id = $1 AND node_id = $2;

-- name: ListMaintenanceStops :many
-- Those that still count.
SELECT c.id, c.node_id, m.revision FROM maintenance_stop m JOIN container c ON c.id = m.container_id
WHERE c.wanted = 'stopped' AND c.changed_revision = m.revision ORDER BY c.requested_at, c.id;

-- name: PutMaintenanceStop :exec
INSERT INTO maintenance_stop (container_id, revision) VALUES ($1, $2) ON CONFLICT (container_id) DO UPDATE SET revision = excluded.revision;

-- name: DeleteMaintenanceStop :execrows
DELETE FROM maintenance_stop WHERE container_id = $1;

-- name: ForgetMaintenanceStop :exec
-- The node says that this generation has ended by itself: it is not started again.
DELETE FROM maintenance_stop m USING container c WHERE c.id = m.container_id AND c.id = $1 AND c.node_id = $2 AND c.generation = $3;

-- name: DeleteMaintenanceStopsOf :exec
DELETE FROM maintenance_stop WHERE container_id IN (SELECT id FROM container WHERE node_id = $1);

-- name: ListMaintenanceTold :many
SELECT node_id FROM maintenance_told;

-- name: PutMaintenanceTold :execrows
INSERT INTO maintenance_told (node_id) VALUES ($1) ON CONFLICT DO NOTHING;

-- name: DeleteMaintenanceTold :execrows
DELETE FROM maintenance_told WHERE node_id = $1;

-- name: KeepMemoryTurns :execrows
-- Whoever asks for a node in maintenance keeps the turn that it has there, and gets none by it.
UPDATE memory_turn SET asked_at = sqlc.arg(now) WHERE container_id = $1 AND node_id = ANY(sqlc.arg(nodes)::uuid[]) AND asked_at > sqlc.arg(after);
