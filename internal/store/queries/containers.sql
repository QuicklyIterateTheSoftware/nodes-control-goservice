-- name: LockWorkload :one
SELECT revision FROM workload FOR UPDATE;

-- name: ShareWorkload :one
SELECT revision FROM workload FOR SHARE;

-- name: GetWorkload :one
SELECT revision, writes FROM workload;

-- name: BumpWorkload :one
UPDATE workload SET revision = revision + 1 RETURNING revision;

-- name: NoteWrite :exec
UPDATE workload SET writes = writes + 1;

-- name: HoldAgent :execrows
-- The node, if it is still joined with that signing key. It stays so until the end of the transaction.
SELECT 1 FROM node WHERE id = $1 AND address IS NOT NULL AND signing_key = sqlc.arg(signing_key)::text FOR SHARE;

-- name: SetWantedRevision :exec
INSERT INTO docker_agent (node_id, wanted_revision) VALUES ($1, $2)
ON CONFLICT (node_id) DO UPDATE SET wanted_revision = excluded.wanted_revision;

-- name: SetServedRevision :exec
UPDATE docker_agent SET served_revision = wanted_revision WHERE node_id = $1;

-- name: DockerCalled :exec
INSERT INTO docker_agent (node_id, last_call_at) VALUES ($1, sqlc.arg(now)::timestamptz)
ON CONFLICT (node_id) DO UPDATE SET last_call_at = excluded.last_call_at;

-- name: DockerAway :exec
-- Another machine can come with the next call, and be in another swarm: it gets no services before its first report.
UPDATE docker_agent SET last_call_at = NULL, report_hash = NULL, swarm_node_id = NULL, swarm_before = NULL, memory_others_bytes = NULL, container_networks = NULL, health = NULL, health_since = NULL WHERE node_id = $1;

-- name: ForgetDocker :exec
-- After a join by another machine: until its first report nobody knows its Docker, nor what to seal its secrets with.
UPDATE docker_agent SET sealing_key = NULL, docker_version = NULL, architecture = NULL WHERE node_id = $1;

-- name: ListDockerAgents :many
SELECT * FROM docker_agent;

-- name: GetDockerAgent :one
SELECT * FROM docker_agent WHERE node_id = $1;

-- name: SetDockerSame :exec
UPDATE docker_agent SET last_call_at = sqlc.arg(now)::timestamptz, reported_at = sqlc.arg(now)::timestamptz WHERE node_id = $1;

-- name: SetDockerSilent :exec
UPDATE docker_agent SET last_call_at = sqlc.arg(now)::timestamptz, reported_at = sqlc.arg(now)::timestamptz, report_hash = $2,
  swarm_before = CASE WHEN docker_version IS NULL THEN swarm_before ELSE swarm END, docker_version = NULL, swarm = 'none', kvm = false WHERE node_id = $1;

-- name: SetHealth :exec
UPDATE docker_agent SET health = $2, health_since = $3 WHERE node_id = $1;

-- name: SetDockerReport :exec
UPDATE docker_agent SET last_call_at = sqlc.arg(now)::timestamptz, reported_at = sqlc.arg(now)::timestamptz, report_hash = $2,
  agent_version = $3, sealing_key = $4, docker_version = $5, swarm = $6, kvm = $7, architecture = $8, applied_revision = $9, directories = $10, abilities = sqlc.arg(abilities),
  memory_others_bytes = $11
WHERE node_id = $1;

-- name: ListRooms :many
-- What decides whether a node can take a container.
SELECT node.id, node.target_name, (node.address IS NOT NULL)::boolean AS joined, r.received_at, r.memory_total_bytes, r.memory_used_bytes, node.usable_memory_mb, d.memory_others_bytes,
  d.last_call_at, d.reported_at, d.docker_version, d.kvm, d.directories, d.abilities, d.sealing_key, d.health, d.health_since,
  node.allotments_apply, EXISTS (SELECT FROM memory_turn t WHERE t.node_id = node.id) AS memory_turns,
  m.starts_at AS maintenance_since, m.ends_at AS maintenance_until, m.reason AS maintenance_reason, m.containers AS maintenance_containers,
  EXISTS (SELECT FROM maintenance_schedule s WHERE s.node_id = node.id) AS maintenance_scheduled
FROM node LEFT JOIN node_resources r ON r.node_id = node.id LEFT JOIN docker_agent d ON d.node_id = node.id LEFT JOIN maintenance_window m ON m.node_id = node.id
WHERE node.kind = 'node'
ORDER BY node.id;

-- name: ListLoads :many
-- What decides how much memory each container still takes.
SELECT c.id, c.node_id, c.consumer, c.memory_mb, c.generation, c.wanted, r.state, r.generation AS reported_generation, r.memory_used_bytes, r.limit_mb,
  coalesce(r.pull_failed, false)::boolean AS pull_failed, c.owner,
  (m.container_id IS NOT NULL)::boolean AS starts_again -- a maintenance has stopped it
FROM container c LEFT JOIN reported_container r ON r.node_id = c.node_id AND r.id = c.id
LEFT JOIN maintenance_stop m ON m.container_id = c.id AND m.revision = c.changed_revision AND c.wanted = 'stopped';

-- name: SumWanted :one
-- About how many bytes the requests of a node have in its wanted list, without one container.
SELECT coalesce(sum(octet_length(spec::text) + coalesce(octet_length(sealed), 0) * 4 / 3), 0)::bigint AS bytes
FROM container WHERE node_id = $1 AND id <> sqlc.arg(without)::uuid;

-- name: ListContainers :many
SELECT * FROM container WHERE sqlc.narg(id)::uuid IS NULL OR id = sqlc.narg(id) ORDER BY requested_at, id;

-- name: GetContainer :one
SELECT * FROM container WHERE id = $1;

-- name: ListContainersOf :many
SELECT * FROM container WHERE node_id = $1 ORDER BY id;

-- name: ListContainersInSwarm :many
-- Those on all nodes that are in it.
SELECT DISTINCT c.* FROM container c JOIN docker_agent d ON d.node_id = c.node_id JOIN swarm_node n ON n.id = d.swarm_node_id WHERE n.swarm_id = $1;

-- name: InsertContainer :exec
INSERT INTO container (id, node_id, consumer, reference, memory_mb, requested_memory_mb, generation, wanted, spec, secret_names, sealed, sealed_for,
  salt, request_mac, requested_at, requested_by, changed_at, created_revision, changed_revision, owner)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20);

-- name: ReplaceContainer :exec
UPDATE container SET consumer = $2, reference = $3, memory_mb = $4, requested_memory_mb = $5, generation = $6, wanted = 'running', spec = $7,
  secret_names = $8, sealed = $9, sealed_for = $10, salt = $11, request_mac = $12, requested_at = $13, requested_by = $14, changed_at = $15,
  changed_revision = $16, owner = $17, memory_change = memory_change + 1
WHERE id = $1;

-- name: StartContainer :exec
UPDATE container SET wanted = 'running', generation = $2, changed_at = $3, changed_revision = $4 WHERE id = $1;

-- name: StopContainer :exec
UPDATE container SET wanted = 'stopped', changed_at = $2, changed_revision = $3 WHERE id = $1;

-- name: EndContainer :exec
UPDATE container SET wanted = 'ended', changed_at = $2, changed_revision = $3 WHERE id = $1;

-- name: SetContainerMemory :exec
-- The revision is for the limit that is held (HoldLimit): once the node has a list with the change, a change of before cannot come any more.
UPDATE container SET memory_mb = $2, memory_change = memory_change + 1,
  changed_revision = CASE WHEN wanted = 'running' THEN sqlc.arg(revision)::bigint ELSE changed_revision END WHERE id = $1;

-- name: DeleteContainer :exec
DELETE FROM container WHERE id = $1;

-- name: ListContainerVolumes :many
SELECT * FROM container_volume WHERE sqlc.narg(container)::uuid IS NULL OR container_id = sqlc.narg(container) ORDER BY container_id, name, id;

-- name: ListContainerVolumesOf :many
SELECT * FROM container_volume WHERE node_id = $1 ORDER BY id;

-- name: InsertContainerVolume :exec
INSERT INTO container_volume (id, node_id, container_id, name, docker_name, consumer, changed_revision) VALUES ($1, $2, $3, $4, $5, $6, $7);

-- name: OrphanVolumes :exec
UPDATE container_volume SET orphaned_at = sqlc.arg(now)::timestamptz, delete_at = sqlc.arg(delete_at)::timestamptz, changed_revision = $2
WHERE container_id = $1 AND orphaned_at IS NULL;

-- name: RemoveVolume :exec
UPDATE container_volume SET remove = true, changed_revision = $2 WHERE id = $1;

-- name: ListDueVolumes :many
-- Only what was given up has a time: a volume that is unknown here, as after a lost database, has no row.
SELECT id, node_id FROM container_volume WHERE orphaned_at IS NOT NULL AND NOT remove AND delete_at <= sqlc.arg(now)::timestamptz ORDER BY id;

-- name: DeleteVolumes :exec
DELETE FROM container_volume WHERE id = ANY(sqlc.arg(ids)::uuid[]);

-- name: DeleteVolumesOfContainer :exec
DELETE FROM container_volume WHERE container_id = $1;

-- name: PutSharedVolume :exec
INSERT INTO shared_volume (id, node_id, name) VALUES ($1, $2, $3) ON CONFLICT (node_id, name) DO NOTHING;

-- name: ListSharedVolumes :many
SELECT * FROM shared_volume WHERE node_id = $1;

-- name: ListReportedContainers :many
SELECT * FROM reported_container WHERE sqlc.narg(id)::uuid IS NULL OR id = sqlc.narg(id) ORDER BY node_id, id;

-- name: ListReportedContainersOf :many
SELECT * FROM reported_container WHERE node_id = $1 ORDER BY id;

-- name: PutReportedContainer :exec
INSERT INTO reported_container (node_id, id, generation, consumer, state, state_since, health, started_at, finished_at, exit_code, out_of_memory,
  image_digest, memory_used_bytes, problem, pull, inspect_hash, first_seen_at, limit_mb, limit_change, pull_failed)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20)
ON CONFLICT (node_id, id) DO UPDATE SET generation = excluded.generation, consumer = excluded.consumer, state = excluded.state,
  state_since = excluded.state_since, health = excluded.health, started_at = excluded.started_at, finished_at = excluded.finished_at,
  exit_code = excluded.exit_code, out_of_memory = excluded.out_of_memory, image_digest = excluded.image_digest,
  memory_used_bytes = excluded.memory_used_bytes, problem = excluded.problem, pull = excluded.pull, inspect_hash = excluded.inspect_hash,
  limit_mb = excluded.limit_mb, limit_change = excluded.limit_change, pull_failed = excluded.pull_failed;

-- name: HoldLimit :exec
-- The wanted limit before has not come into force, and still can: until its node says more the larger of the two may be there. 0 is the
-- number of no change. A node that never said a limit has none to hold.
UPDATE reported_container SET limit_mb = greatest(limit_mb, sqlc.arg(before)::integer), limit_change = 0
WHERE node_id = $1 AND id = $2 AND limit_mb IS NOT NULL AND coalesce(limit_change, 0) < sqlc.arg(change)::bigint;

-- name: DeleteReportedContainers :exec
DELETE FROM reported_container WHERE node_id = $1 AND id <> ALL(sqlc.arg(keep)::uuid[]);

-- name: ListReportedVolumes :many
SELECT * FROM reported_volume WHERE sqlc.narg(node)::uuid IS NULL OR node_id = sqlc.narg(node) ORDER BY node_id, id;

-- name: PutReportedVolume :exec
INSERT INTO reported_volume (node_id, id, name, docker_name, consumer, shared, size_bytes, first_seen_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
ON CONFLICT (node_id, id) DO UPDATE SET name = excluded.name, docker_name = excluded.docker_name, consumer = excluded.consumer,
  shared = excluded.shared, size_bytes = excluded.size_bytes;

-- name: DeleteReportedVolumes :exec
DELETE FROM reported_volume WHERE node_id = $1 AND id <> ALL(sqlc.arg(keep)::uuid[]);

-- name: ListMissingInspects :many
SELECT r.id FROM reported_container r LEFT JOIN container_inspect i ON i.node_id = r.node_id AND i.id = r.id
WHERE r.node_id = $1 AND r.inspect_hash IS NOT NULL AND r.inspect_hash IS DISTINCT FROM i.hash ORDER BY r.id;

-- name: PutInspect :execrows
INSERT INTO container_inspect (node_id, id, generation, hash, document)
SELECT r.node_id, r.id, r.generation, sqlc.arg(hash)::text, sqlc.arg(document)::bytea FROM reported_container r WHERE r.node_id = $1 AND r.id = $2
ON CONFLICT (node_id, id) DO UPDATE SET generation = excluded.generation, hash = excluded.hash, document = excluded.document;

-- name: GetInspect :one
SELECT document FROM container_inspect WHERE node_id = $1 AND id = $2 AND generation = $3;

-- name: ListOrphanRemovals :many
SELECT * FROM orphan_removal ORDER BY node_id, kind, id;

-- name: ListOrphanRemovalsOf :many
SELECT * FROM orphan_removal WHERE node_id = $1 ORDER BY kind, id;

-- name: PutOrphanRemoval :execrows
INSERT INTO orphan_removal (node_id, kind, id, requested_by, revision) VALUES ($1, $2, $3, $4, $5) ON CONFLICT DO NOTHING;

-- name: DeleteOrphanRemoval :exec
DELETE FROM orphan_removal WHERE node_id = $1 AND kind = $2 AND id = $3;

-- name: InsertLogQuestion :exec
INSERT INTO log_question (id, container_id, node_id, cursor, lines, asked_at) VALUES ($1, $2, $3, $4, $5, $6);

-- name: ListLogQuestionsOf :many
SELECT id, container_id, cursor, lines FROM log_question WHERE node_id = $1 AND answer IS NULL ORDER BY asked_at, id LIMIT 100;

-- name: AnswerLogQuestion :execrows
UPDATE log_question SET answer = $3 WHERE id = $1 AND node_id = $2 AND answer IS NULL;

-- name: GetLogAnswer :one
SELECT answer FROM log_question WHERE id = $1;

-- name: DeleteLogQuestion :execrows
DELETE FROM log_question WHERE id = $1 AND answer IS NOT NULL;

-- name: DropLogQuestion :execrows
DELETE FROM log_question WHERE id = $1;

-- name: ListOldLogQuestions :many
SELECT id, node_id FROM log_question WHERE asked_at < sqlc.arg(before)::timestamptz;

-- name: ListVolumeNamesOf :many
-- What is on a node by its Docker name, as far as is known: its own volumes of containers, and those that others use too.
SELECT docker_name FROM container_volume v WHERE v.node_id = $1 UNION SELECT docker_name FROM reported_volume r WHERE r.node_id = $1;

-- name: ListContainersLeftOn :many
-- Those that were given up and whose end the node has not confirmed, and those that it reported and nobody requested.
SELECT id::text FROM container c WHERE c.node_id = $1 AND c.wanted = 'ended'
UNION SELECT id::text FROM reported_container r WHERE r.node_id = $1 AND r.state <> 'gone' ORDER BY 1;
