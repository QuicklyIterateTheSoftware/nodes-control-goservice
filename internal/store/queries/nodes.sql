-- name: LockNetwork :one
SELECT * FROM network FOR UPDATE;

-- name: GetNetwork :one
SELECT * FROM network;

-- name: BumpRevision :one
UPDATE network SET revision = revision + 1 RETURNING revision;

-- name: ListNodes :many
SELECT * FROM node ORDER BY target_name, id;

-- name: GetNode :one
SELECT * FROM node WHERE id = $1;

-- name: GetNodeByTargetName :one
SELECT * FROM node WHERE target_name = $1 ORDER BY name IS NULL, id LIMIT 1;

-- name: InsertNode :exec
-- Once the allotments of any node apply, those of a new one do from the start: it takes no work until somebody says whose.
INSERT INTO node (id, target_name, name_problem, revision, allotments_apply)
VALUES ($1, $2, 'in-use', 0, EXISTS (SELECT FROM node n WHERE n.allotments_apply));

-- name: InsertPublicEndpointNode :exec
INSERT INTO node (id, target_name, name_problem, revision, allotments_apply, kind)
VALUES ($1, $2, 'in-use', 0, false, 'public-endpoint');

-- name: PutPublicEndpoint :exec
INSERT INTO public_endpoint (
  node_id, management_port, enroll_token_hash, enroll_expires_at, enroll_created_by,
  key_id, key_expires_at, outside, pinned_version, script_sha256
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
ON CONFLICT (node_id) DO UPDATE SET
  management_port = excluded.management_port,
  enroll_token_hash = excluded.enroll_token_hash,
  enroll_expires_at = excluded.enroll_expires_at,
  enroll_created_by = excluded.enroll_created_by,
  key_id = excluded.key_id,
  key_expires_at = excluded.key_expires_at,
  outside = excluded.outside,
  pinned_version = excluded.pinned_version,
  script_sha256 = excluded.script_sha256;

-- name: GetPublicEndpoint :one
SELECT * FROM public_endpoint WHERE node_id = $1;

-- name: ListPublicEndpoints :many
SELECT * FROM public_endpoint;

-- name: PinPublicEndpoint :exec
UPDATE public_endpoint
SET cert_fingerprint = $2, pinned_at = $3,
  enroll_token_hash = NULL, enroll_expires_at = NULL, enroll_created_by = NULL,
  key_id = NULL, key_expires_at = NULL, pinned_version = NULL, script_sha256 = NULL
WHERE node_id = $1;

-- name: HasActivePublicEndpointVersion :one
SELECT EXISTS (
  SELECT FROM public_endpoint
  WHERE pinned_version = $1
    AND cert_fingerprint IS NULL
    AND enroll_expires_at IS NOT NULL
    AND enroll_expires_at > sqlc.arg(now)::timestamptz
);

-- name: SetTargetName :exec
UPDATE node SET target_name = $2 WHERE id = $1;

-- name: ListSystemTargets :many
SELECT * FROM system_target;

-- name: PutSystemTarget :exec
INSERT INTO system_target (id, name, node_id) VALUES ($1, $2, $3)
ON CONFLICT (id) DO UPDATE SET name = excluded.name, node_id = excluded.node_id;

-- name: GetNodeOfSystemTarget :one
SELECT * FROM node WHERE node.id = (SELECT s.node_id FROM system_target s WHERE s.id = $1);

-- name: SetName :exec
UPDATE node SET name = $2, name_problem = $3, revision = $4 WHERE id = $1;

-- name: JoinNode :exec
UPDATE node SET address = $2, public_key = $3, signing_key = $4, joined_at = $5, last_contact_at = NULL, revision = $6,
  reported_at = NULL, agent_version = NULL, listen_port = NULL, wsl2_nat = false, proxy_problem = NULL WHERE id = $1;

-- name: SetNodeRevision :exec
UPDATE node SET revision = $2 WHERE id = $1;

-- name: LeaveNode :exec
UPDATE node SET address = NULL, public_key = NULL, signing_key = NULL, joined_at = NULL, last_contact_at = NULL,
  memory_limit_mb = DEFAULT, proxy = DEFAULT, reported_at = NULL, agent_version = NULL, listen_port = NULL, wsl2_nat = false, proxy_problem = NULL WHERE id = $1;

-- name: SetMemoryLimit :exec
UPDATE node SET memory_limit_mb = $2 WHERE id = $1;

-- name: SetUsableMemory :exec
UPDATE node SET usable_memory_mb = $2 WHERE id = $1;

-- name: SetProxy :exec
UPDATE node SET proxy = $2 WHERE id = $1;

-- name: SetLastContact :exec
UPDATE node SET last_contact_at = sqlc.arg(now)::timestamptz
WHERE id = $1 AND (last_contact_at IS NULL OR last_contact_at < sqlc.arg(before)::timestamptz);

-- name: AllowDeletingNodes :exec
-- Until the transaction ends: the trigger node_stays keeps every node else.
SELECT set_config('nodes.delete', 'on', true);

-- name: DeleteNode :execrows
DELETE FROM node WHERE id = $1;

-- name: PutJoinToken :exec
INSERT INTO join_token (node_id, token_hash, created_by, expires_at, memory_limit_mb, key_id, key_expires_at, outside, script_sha256) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
ON CONFLICT (node_id) DO UPDATE
SET token_hash = excluded.token_hash, created_by = excluded.created_by, expires_at = excluded.expires_at,
  memory_limit_mb = excluded.memory_limit_mb, used_at = NULL, key_id = excluded.key_id, key_expires_at = excluded.key_expires_at,
  outside = excluded.outside, script_sha256 = excluded.script_sha256;

-- name: PutJoinScript :exec
INSERT INTO join_script (sha256, agent_version, script, created_at) VALUES ($1, $2, $3, $4)
ON CONFLICT (sha256) DO NOTHING;

-- name: GetJoinScript :one
SELECT script FROM join_script WHERE sha256 = $1;

-- name: HasJoinScriptAgentVersion :one
SELECT EXISTS (SELECT FROM join_script WHERE agent_version = $1);

-- name: DeleteUnusedJoinScripts :exec
DELETE FROM join_script js
WHERE js.created_at < sqlc.arg(before)::timestamptz
  AND NOT EXISTS (
    SELECT FROM join_token jt
    WHERE jt.script_sha256 = js.sha256
      AND jt.expires_at > sqlc.arg(now)::timestamptz
      AND (jt.used_at IS NULL OR jt.used_at + make_interval(secs => sqlc.arg(used_key_seconds)::float8) > sqlc.arg(now)::timestamptz)
  )
  AND NOT EXISTS (
    SELECT FROM public_endpoint pe
    WHERE pe.script_sha256 = js.sha256
      AND pe.cert_fingerprint IS NULL
      AND pe.enroll_expires_at IS NOT NULL
      AND pe.enroll_expires_at > sqlc.arg(now)::timestamptz
  );

-- name: GetJoinToken :one
SELECT * FROM join_token WHERE token_hash = $1;

-- name: UseJoinToken :exec
UPDATE join_token SET used_at = $2 WHERE node_id = $1;

-- name: DeleteJoinToken :exec
DELETE FROM join_token WHERE node_id = $1;

-- name: ListJoinTokens :many
SELECT node_id, expires_at, used_at FROM join_token;

-- name: GetOutsideUntil :one
-- The end of the invitation for a machine outside that ends last: that of its token, or of its key once it is used,
-- or of an active outside public-endpoint invitation. LEAST leaves out a NULL.
SELECT until FROM (
  SELECT LEAST(expires_at, used_at + make_interval(secs => sqlc.arg(used_key_seconds)::float8))::timestamptz AS until
  FROM join_token WHERE outside IS NOT FALSE
  UNION ALL
  SELECT enroll_expires_at::timestamptz AS until
  FROM public_endpoint WHERE outside IS TRUE AND cert_fingerprint IS NULL AND enroll_expires_at IS NOT NULL
) t
ORDER BY until DESC LIMIT 1;

-- name: ListPublicAddresses :many
SELECT * FROM public_address ORDER BY node_id, address;

-- name: DeletePublicAddresses :exec
DELETE FROM public_address WHERE node_id = $1;

-- name: InsertPublicAddress :exec
INSERT INTO public_address (node_id, address, port) VALUES ($1, $2, $3);

-- name: ListAllowedPorts :many
SELECT * FROM allowed_port ORDER BY node_id, port, protocol;

-- name: DeleteAllowedPorts :exec
DELETE FROM allowed_port WHERE node_id = $1;

-- name: InsertAllowedPort :exec
INSERT INTO allowed_port (node_id, protocol, port) VALUES ($1, $2, $3);

-- name: UseAgentToken :execrows
INSERT INTO agent_token (node_id, token_id, expires_at) VALUES ($1, $2, $3) ON CONFLICT DO NOTHING;

-- name: DeleteExpiredAgentTokens :exec
DELETE FROM agent_token WHERE expires_at < $1;

-- name: SetReport :exec
UPDATE node SET reported_at = sqlc.arg(at)::timestamptz, listen_port = sqlc.arg(port)::integer, wsl2_nat = $2,
  agent_version = sqlc.arg(version)::text, proxy_problem = $3 WHERE id = $1;

-- name: ListAgentVersions :many
SELECT agent_version::text AS version, target_name FROM node WHERE agent_version IS NOT NULL ORDER BY version, target_name;

-- name: ListReportedAddresses :many
SELECT * FROM reported_address ORDER BY node_id, address;

-- name: IsReported :one
SELECT EXISTS (SELECT FROM reported_address WHERE node_id = $1 AND address = $2);

-- name: DeleteReportedAddresses :exec
DELETE FROM reported_address WHERE node_id = $1;

-- name: InsertReportedAddress :exec
INSERT INTO reported_address (node_id, address, interface, kind) VALUES ($1, $2, $3, $4);

-- name: ListPaths :many
SELECT * FROM path WHERE node_id = $1;

-- name: DeletePaths :exec
DELETE FROM path WHERE node_id = $1;

-- name: DeletePathsWith :exec
DELETE FROM path WHERE node_id = $1 OR peer_id = $1 OR gateway_id = $1;

-- name: InsertPath :exec
INSERT INTO path (node_id, peer_id, way, gateway_id, since, problem, seen_at) VALUES ($1, $2, $3, $4, $5, $6, $7);

-- name: ListDirectConnections :many
SELECT * FROM direct_connection ORDER BY defined_at, caller_id, callee_id;

-- name: DeleteDirectConnection :execrows
DELETE FROM direct_connection
WHERE caller_id = sqlc.arg(one) AND callee_id = sqlc.arg(other) OR caller_id = sqlc.arg(other) AND callee_id = sqlc.arg(one);

-- name: InsertDirectConnection :exec
INSERT INTO direct_connection (caller_id, callee_id, address, port, was_reported, defined_by, defined_at) VALUES ($1, $2, $3, $4, $5, $6, $7);

-- name: ListSeen :many
SELECT node_id, peer_id, seen_at::inet AS seen_at FROM path
WHERE seen_at IS NOT NULL
ORDER BY node_id, peer_id;

-- name: DeleteTests :exec
DELETE FROM test WHERE node_id = $1;

-- name: DeleteTestsWith :exec
DELETE FROM test WHERE node_id = $1 OR peer_id = $1;

-- name: InsertTests :exec
INSERT INTO test (node_id, peer_id, address, port, round_trip_micros, tested_at)
SELECT sqlc.arg(node_id)::uuid, unnest(sqlc.arg(peers)::uuid[]), unnest(sqlc.arg(addresses)::inet[]), unnest(sqlc.arg(ports)::integer[]),
  nullif(unnest(sqlc.arg(round_trips)::integer[]), 0), unnest(sqlc.arg(tested_at)::timestamptz[]);

-- name: ListPassedTests :many
SELECT * FROM test WHERE round_trip_micros IS NOT NULL ORDER BY round_trip_micros, address;

-- name: ListSuggestions :many
SELECT * FROM suggestion ORDER BY created_at DESC, id;

-- name: GetSuggestion :one
SELECT * FROM suggestion WHERE id = $1;

-- name: PutSuggestion :exec
INSERT INTO suggestion (id, caller_id, callee_id, address, port, round_trip_micros, tested_at, created_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
ON CONFLICT (id) DO UPDATE SET caller_id = excluded.caller_id, callee_id = excluded.callee_id, address = excluded.address,
  port = excluded.port, round_trip_micros = excluded.round_trip_micros, tested_at = excluded.tested_at;

-- name: DeleteSuggestion :exec
DELETE FROM suggestion WHERE id = $1;

-- name: DecideSuggestion :exec
UPDATE suggestion SET state = $2, decided_by = sqlc.arg(by)::text, decided_at = sqlc.arg(at)::timestamptz,
  settled = ARRAY(SELECT address FROM reported_address WHERE node_id IN (caller_id, callee_id))
WHERE id = $1;

-- name: DeleteAnnouncementsUntil :exec
DELETE FROM announcement WHERE announced_at <= $1;

-- name: InsertAnnouncement :execrows
INSERT INTO announcement (one_id, other_id, address, announced_at) SELECT $1, $2, $3, $4
WHERE (SELECT count(*) FROM announcement WHERE one_id = $1 AND other_id = $2) < sqlc.arg(most)::bigint
ON CONFLICT DO NOTHING;

-- name: ListAgentUpdates :many
SELECT * FROM agent_update;

-- name: PutAgentUpdate :exec
INSERT INTO agent_update (node_id, asked_at, installed, platform_host, wanted_build, wanted_at, offered_build, offered_version, offered_at, problem, silent, skipped_at,
  updater, other_asked_at, alone_since, own_offered_at, failed_build, failed_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18)
ON CONFLICT (node_id) DO UPDATE SET asked_at = excluded.asked_at, installed = excluded.installed, platform_host = excluded.platform_host,
  wanted_build = excluded.wanted_build, wanted_at = excluded.wanted_at, offered_build = excluded.offered_build,
  offered_version = excluded.offered_version, offered_at = excluded.offered_at,
  problem = excluded.problem, silent = excluded.silent, skipped_at = excluded.skipped_at,
  updater = excluded.updater, other_asked_at = excluded.other_asked_at, alone_since = excluded.alone_since, own_offered_at = excluded.own_offered_at,
  failed_build = excluded.failed_build, failed_at = excluded.failed_at;

-- name: DeleteAgentUpdate :exec
DELETE FROM agent_update WHERE node_id = $1;

-- name: ListUpdaterQuestions :many
SELECT * FROM agent_updater_question;

-- name: PutUpdaterQuestion :exec
INSERT INTO agent_updater_question (node_id, asked_at) VALUES ($1, $2)
ON CONFLICT (node_id) DO UPDATE SET asked_at = excluded.asked_at;

-- name: DeleteUpdaterQuestion :exec
DELETE FROM agent_updater_question WHERE node_id = $1;

-- name: PutUntold :exec
INSERT INTO untold (node_id, change, hurry) VALUES ($1, $2, $3)
ON CONFLICT (node_id, change) DO UPDATE SET hurry = untold.hurry OR excluded.hurry;

-- name: CountUntold :one
SELECT count(*) AS untold, count(*) FILTER (WHERE hurry) AS hurried FROM untold;

-- name: TakeUntold :many
DELETE FROM untold RETURNING node_id, change;

-- name: SetToldAt :exec
UPDATE network SET told_at = sqlc.arg(at)::timestamptz;

-- name: GetServiceKey :one
SELECT seed FROM service_key;

-- name: PutServiceKey :execrows
INSERT INTO service_key (seed, created_at) VALUES ($1, $2) ON CONFLICT DO NOTHING;

-- name: PutNodeResources :execrows
-- Only for the node as it joined with that signing key: a removal or a new join that comes first wins, and one
-- that comes later waits for this and deletes it.
INSERT INTO node_resources (node_id, received_at, memory_total_bytes, memory_available_bytes, memory_used_bytes,
  cpu_cores, cpu_busy_percent, file_systems, unmeasurable_mount_points, load)
SELECT node.id, sqlc.arg(received_at)::timestamptz, sqlc.arg(memory_total_bytes)::bigint, sqlc.arg(memory_available_bytes)::bigint,
  sqlc.arg(memory_used_bytes)::bigint, sqlc.arg(cpu_cores)::integer, sqlc.narg(cpu_busy_percent)::double precision,
  sqlc.arg(file_systems)::jsonb, sqlc.arg(unmeasurable_mount_points)::text[], sqlc.narg(load)::jsonb
FROM node WHERE node.id = sqlc.arg(node_id) AND node.address IS NOT NULL AND node.signing_key = sqlc.arg(signing_key)::text
FOR SHARE
ON CONFLICT (node_id) DO UPDATE SET received_at = excluded.received_at,
  memory_total_bytes = excluded.memory_total_bytes, memory_available_bytes = excluded.memory_available_bytes,
  memory_used_bytes = excluded.memory_used_bytes, cpu_cores = excluded.cpu_cores, cpu_busy_percent = excluded.cpu_busy_percent,
  file_systems = excluded.file_systems, unmeasurable_mount_points = excluded.unmeasurable_mount_points, load = excluded.load;

-- name: ListNodeResources :many
SELECT * FROM node_resources;

-- name: DeleteNodeResources :exec
DELETE FROM node_resources WHERE node_id = $1;

-- name: GetDownloadKey :one
SELECT seed FROM download_key;

-- name: PutDownloadKey :execrows
INSERT INTO download_key (seed, created_at) VALUES ($1, $2) ON CONFLICT DO NOTHING;

-- name: EndDownloadKey :many
INSERT INTO ended_download_key (key_id, ends_at, until)
SELECT k.key_id, sqlc.arg(ends_at)::timestamptz, k.key_expires_at FROM (
  SELECT jt.key_id, jt.key_expires_at FROM join_token jt
  WHERE jt.node_id = sqlc.arg(node_id)::uuid AND jt.key_id IS NOT NULL AND jt.key_expires_at > sqlc.arg(now)::timestamptz
  UNION ALL
  SELECT pe.key_id, pe.key_expires_at FROM public_endpoint pe
  WHERE pe.node_id = sqlc.arg(node_id)::uuid AND pe.key_id IS NOT NULL AND pe.key_expires_at > sqlc.arg(now)::timestamptz
) k
ON CONFLICT (key_id) DO UPDATE SET ends_at = excluded.ends_at WHERE excluded.ends_at < ended_download_key.ends_at
RETURNING key_id, ends_at, until;

-- name: ListEndedDownloadKeys :many
SELECT key_id, until FROM ended_download_key
WHERE ends_at > sqlc.arg(after)::timestamptz AND ends_at <= sqlc.arg(now)::timestamptz AND until > sqlc.arg(now)::timestamptz
ORDER BY ends_at, key_id;

-- name: DeleteEndedDownloadKeys :exec
DELETE FROM ended_download_key WHERE until <= $1;
