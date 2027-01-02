-- name: ListDevices :many
-- Without an owner those of all. Removed ones only when asked for.
SELECT * FROM device WHERE (sqlc.narg(owner)::text IS NULL OR owner = sqlc.narg(owner)) AND (sqlc.arg(removed)::boolean OR removed_at IS NULL)
ORDER BY owner, name, client, created_at, id;

-- name: GetDevice :one
SELECT * FROM device WHERE id = $1;

-- name: GetDeviceByKey :one
SELECT * FROM device WHERE public_key = $1;

-- name: InsertDevice :one
INSERT INTO device (id, owner, name, client, client_version, client_version_updated_at, public_key, address, managed, created_at, created_by) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11) RETURNING *;

-- name: UpdateDeviceClientVersion :one
UPDATE device SET client_version = $2, client_version_updated_at = $3 WHERE id = $1 RETURNING *;

-- name: ListDeviceClientVersions :many
SELECT
  client,
  client_version::text AS client_version,
  count(*)::int AS device_count,
  max(client_version_updated_at)::timestamptz AS last_updated_at
FROM device
WHERE removed_at IS NULL AND client_version IS NOT NULL
GROUP BY client, client_version
ORDER BY client, client_version;

-- name: RemoveDevice :one
UPDATE device SET removed_at = $2, removed_by = $3, removed_reason = $4 WHERE id = $1 RETURNING *;

-- name: SeeDevice :exec
UPDATE device SET last_seen_at = sqlc.arg(at)::timestamptz WHERE id = $1 AND removed_at IS NULL AND (last_seen_at IS NULL OR last_seen_at < sqlc.arg(at)::timestamptz);

-- name: LockUntoldRemovals :many
-- Another task that tells them now has them locked.
SELECT * FROM device WHERE removed_at IS NOT NULL AND NOT removal_told ORDER BY removed_at, id FOR UPDATE SKIP LOCKED;

-- name: SetRemovalTold :exec
UPDATE device SET removal_told = true WHERE id = $1;

-- name: GetDeviceEntrance :one
SELECT * FROM device_entrance;

-- name: PutDeviceEntrance :exec
INSERT INTO device_entrance (node_id, set_at, set_by) VALUES ($1, $2, $3);

-- name: DeleteDeviceEntrance :exec
DELETE FROM device_entrance;

-- name: CountDevicesAdded :one
-- Removed ones too.
SELECT count(*) FROM device WHERE owner = $1 AND created_at > sqlc.arg(since);

-- name: PutDeletedPerson :exec
INSERT INTO deleted_person (id, at) VALUES ($1, $2) ON CONFLICT DO NOTHING;

-- name: IsDeletedPerson :one
SELECT EXISTS (SELECT 1 FROM deleted_person WHERE id = $1);

-- name: GetLostEntrance :one
SELECT * FROM device_entrance_lost;

-- name: PutLostEntrance :exec
INSERT INTO device_entrance_lost (target, reason, at) VALUES ($1, $2, $3) ON CONFLICT (one) DO UPDATE SET target = excluded.target, reason = excluded.reason, at = excluded.at;

-- name: DeleteLostEntrance :exec
DELETE FROM device_entrance_lost;
