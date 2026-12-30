-- name: ListAllotments :many
SELECT * FROM allotment ORDER BY node_id, service;

-- name: PutAllotment :exec
INSERT INTO allotment (node_id, service, percent) VALUES ($1, $2, $3)
ON CONFLICT (node_id, service) DO UPDATE SET percent = excluded.percent;

-- name: DeleteAllotment :execrows
DELETE FROM allotment WHERE node_id = $1 AND service = $2;

-- name: SetAllotmentsApply :exec
UPDATE node SET allotments_apply = $2 WHERE id = $1;

-- name: ListMemoryTurns :many
SELECT * FROM memory_turn WHERE asked_at > sqlc.arg(after);

-- name: PutMemoryTurn :exec
INSERT INTO memory_turn (node_id, container_id, service, asked_at) VALUES ($1, $2, $3, $4)
ON CONFLICT (node_id, container_id) DO UPDATE SET service = excluded.service, asked_at = excluded.asked_at;

-- name: EndMemoryTurns :exec
-- Those of a container on every node, and all that nobody has asked for since.
DELETE FROM memory_turn WHERE container_id = $1 OR asked_at <= sqlc.arg(until);

-- name: DeleteMemoryTurnsOf :exec
DELETE FROM memory_turn WHERE node_id = $1;

-- name: ListAllotmentServicesOf :many
SELECT service FROM allotment WHERE node_id = $1 ORDER BY service;
