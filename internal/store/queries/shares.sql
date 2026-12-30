-- name: ListShares :many
SELECT * FROM node_share;

-- name: PutShare :exec
-- What the agent said stays, but for a check that the new ports do not allow.
INSERT INTO node_share (node_id, network, subnet, ports, dns, set_at, set_by) VALUES ($1, $2, $3, $4, $5, $6, $7)
ON CONFLICT (node_id) DO UPDATE SET network = excluded.network, subnet = excluded.subnet, ports = excluded.ports, dns = excluded.dns, set_at = excluded.set_at,
  set_by = excluded.set_by, check_at = sqlc.narg(check_at);

-- name: DeleteShare :exec
DELETE FROM node_share WHERE node_id = $1;

-- name: ListSharePorts :many
SELECT * FROM node_share_port;

-- name: ListSharePortsOf :many
SELECT * FROM node_share_port WHERE node_id = $1;

-- name: SharersAllowingNode :many
SELECT DISTINCT node_id FROM node_share_port WHERE allowed_node_id = $1;

-- name: DeleteSharePorts :exec
DELETE FROM node_share_port WHERE node_id = $1;

-- name: PutSharePort :exec
INSERT INTO node_share_port (node_id, port, allowed_node_id) VALUES ($1, $2, $3) ON CONFLICT DO NOTHING;

-- name: SetShareReport :exec
UPDATE node_share SET state = $2, services = $3, check_at = $4, problem = $5, reported_at = $6 WHERE node_id = $1;

-- name: ForgetShareReport :exec
UPDATE node_share SET state = NULL, services = NULL, check_at = NULL, problem = NULL, reported_at = NULL WHERE node_id = $1;

-- name: DeleteTrialsWith :exec
-- With its id kept, the next report would say again that it passed.
DELETE FROM share_use WHERE sharer_id = $1 AND state = 'trial';

-- name: ListShareUses :many
SELECT * FROM share_use;

-- name: PutTrial :exec
-- A new trial replaces what was there.
INSERT INTO share_use (node_id, sharer_id, state, id, seconds, requested_at, requested_by) VALUES ($1, $2, 'trial', $3, $4, $5, $6)
ON CONFLICT (node_id, sharer_id) DO UPDATE SET state = excluded.state, id = excluded.id, seconds = excluded.seconds, requested_at = excluded.requested_at,
  requested_by = excluded.requested_by, said_state = NULL, said_problem = NULL, said_at = NULL;

-- name: ConfirmTrial :exec
UPDATE share_use SET state = 'on', requested_at = $3, requested_by = $4 WHERE node_id = $1 AND sharer_id = $2;

-- name: DeleteShareUse :execrows
DELETE FROM share_use WHERE node_id = $1 AND sharer_id = $2;

-- name: DeleteShareUsesOf :exec
DELETE FROM share_use WHERE node_id = $1;

-- name: SetShareUseReport :exec
UPDATE share_use SET said_state = $3, said_problem = $4, said_at = $5 WHERE node_id = $1 AND sharer_id = $2;

-- name: ForgetShareUseReports :exec
UPDATE share_use SET said_state = NULL, said_problem = NULL, said_at = NULL WHERE node_id = $1;

-- name: SetUploadLimit :exec
UPDATE node_share SET upload_mbit = $2, upload_until = $3 WHERE node_id = $1;

-- name: ListShareUseAutos :many
SELECT * FROM share_use_auto;

-- name: PutShareUseAuto :exec
INSERT INTO share_use_auto (node_id, sharer_id, kind, trial_id, seconds, requested_at, requested_by, said_state, said_problem, said_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
ON CONFLICT (node_id, sharer_id) DO UPDATE SET
  kind = excluded.kind,
  trial_id = excluded.trial_id,
  seconds = excluded.seconds,
  requested_at = excluded.requested_at,
  requested_by = excluded.requested_by,
  said_state = excluded.said_state,
  said_problem = excluded.said_problem,
  said_at = excluded.said_at;

-- name: DeleteShareUseAuto :exec
DELETE FROM share_use_auto WHERE node_id = $1 AND sharer_id = $2;

-- name: DeleteShareUseAutosOf :exec
DELETE FROM share_use_auto WHERE node_id = $1;

-- name: DeleteAutoTrialsWith :exec
DELETE FROM share_use_auto WHERE sharer_id = $1 AND kind = 'trial';
