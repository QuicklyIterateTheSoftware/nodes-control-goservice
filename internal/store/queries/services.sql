-- name: SetDockerSwarm :exec
UPDATE docker_agent SET swarm_node_id = $2, swarm_answers = $3, services_revision = $4, volume_names = $5, upstream_dns = $6,
  service_abilities = $7, container_networks = $8 WHERE node_id = $1;

-- name: SetSwarmSilent :exec
UPDATE docker_agent SET swarm_answers = false WHERE node_id = $1;

-- name: PutSwarm :exec
INSERT INTO swarm (id, managers) VALUES ($1, $2) ON CONFLICT (id) DO UPDATE SET managers = excluded.managers WHERE swarm.managers <> excluded.managers;

-- name: ListSwarms :many
SELECT * FROM swarm ORDER BY id;

-- name: GetSwarm :one
SELECT * FROM swarm WHERE id = $1;

-- name: GetSwarmOf :one
-- The swarm that a node is in, as a manager of it sees it.
SELECT s.* FROM swarm s JOIN swarm_node n ON n.swarm_id = s.id JOIN docker_agent d ON d.swarm_node_id = n.id
WHERE d.node_id = $1 ORDER BY s.id LIMIT 1;

-- name: SetActingNode :exec
UPDATE swarm SET acting_node = $2 WHERE id = $1;

-- name: SetSwarmLive :exec
-- How old the live facts are, as long as the node acts for the swarm.
UPDATE swarm SET live_at = $2 WHERE id = $1 AND acting_node = sqlc.arg(node)::uuid;

-- name: ForgetReport :exec
-- The next report is taken over, also when it repeats the last one.
UPDATE docker_agent SET report_hash = NULL WHERE node_id = $1;

-- name: ListSwarmNodes :many
-- With the node here that each one is, if any.
SELECT n.*, d.node_id, node.target_name FROM swarm_node n
LEFT JOIN docker_agent d ON d.swarm_node_id = n.id LEFT JOIN node ON node.id = d.node_id
WHERE sqlc.narg(swarm)::text IS NULL OR n.swarm_id = sqlc.narg(swarm) ORDER BY n.swarm_id, n.hostname, n.id, d.node_id;

-- name: ListSwarmNodeNetworks :many
-- What each machine of a swarm says of the networks that its containers have, if it is a node here.
SELECT n.id, d.node_id, d.reported_at, d.docker_version, d.container_networks
FROM swarm_node n LEFT JOIN docker_agent d ON d.swarm_node_id = n.id
WHERE n.swarm_id = $1 ORDER BY n.id, d.node_id;

-- name: PutSwarmNode :exec
INSERT INTO swarm_node (swarm_id, id, hostname, role, state, availability, changed_at) VALUES ($1, $2, $3, $4, $5, $6, $7)
ON CONFLICT (swarm_id, id) DO UPDATE SET hostname = excluded.hostname, role = excluded.role, state = excluded.state, availability = excluded.availability,
  changed_at = excluded.changed_at
WHERE (swarm_node.hostname, swarm_node.role, swarm_node.state, swarm_node.availability, swarm_node.changed_at)
  IS DISTINCT FROM (excluded.hostname, excluded.role, excluded.state, excluded.availability, excluded.changed_at);

-- name: DeleteSwarmNodes :exec
DELETE FROM swarm_node WHERE swarm_id = $1 AND id <> ALL(sqlc.arg(keep)::text[]);

-- name: ListManagers :many
-- The nodes that are managers of a swarm.
SELECT n.swarm_id, d.node_id, d.last_call_at, d.docker_version, d.swarm, d.swarm_answers, d.sealing_key
FROM swarm_node n JOIN docker_agent d ON d.swarm_node_id = n.id
WHERE n.role = 'manager' AND (sqlc.narg(swarm)::text IS NULL OR n.swarm_id = sqlc.narg(swarm)) ORDER BY n.swarm_id, d.node_id;

-- name: IsAbandoned :one
-- No node is in the swarm any more, and it is not only that its last manager says nothing now.
SELECT (NOT EXISTS (SELECT 1 FROM swarm_node n JOIN docker_agent d ON d.swarm_node_id = n.id WHERE n.swarm_id = s.id)
  AND NOT EXISTS (SELECT 1 FROM docker_agent d WHERE d.node_id = s.acting_node AND (d.report_hash IS NULL OR d.docker_version IS NULL)))::boolean AS abandoned
FROM swarm s WHERE s.id = $1;

-- name: DeleteEndedServices :execrows
DELETE FROM service WHERE swarm_id = $1 AND wanted <> 'running';

-- name: DeleteUnusedSwarm :execrows
DELETE FROM swarm WHERE swarm.id = $1 AND NOT EXISTS (SELECT 1 FROM service WHERE service.swarm_id = $1);

-- name: ListNodesWithVolume :many
SELECT n.* FROM swarm_node n JOIN docker_agent d ON d.swarm_node_id = n.id
WHERE n.swarm_id = $1 AND sqlc.arg(name)::text = ANY(d.volume_names) ORDER BY n.hostname, n.id;

-- name: ListDataNodes :many
-- The swarm nodes that have every volume of a service.
SELECT DISTINCT s.id AS service_id, w.acting_node, n.id AS node FROM service s JOIN swarm w ON w.id = s.swarm_id
JOIN swarm_node n ON n.swarm_id = s.swarm_id JOIN docker_agent d ON d.swarm_node_id = n.id
WHERE cardinality(s.volume_names) > 0 AND d.volume_names @> s.volume_names ORDER BY s.id, n.id;

-- name: ListServices :many
SELECT * FROM service WHERE sqlc.narg(id)::uuid IS NULL OR id = sqlc.narg(id) ORDER BY requested_at, id;

-- name: ListServicesOf :many
SELECT * FROM service WHERE swarm_id = $1 ORDER BY id;

-- name: GetService :one
SELECT * FROM service WHERE id = $1;

-- name: SumServices :one
-- About how many bytes the services of a swarm have in the wanted list, without one of them.
SELECT coalesce(sum(1024 + coalesce(octet_length(spec::text), 0) + (
  SELECT coalesce(max(octet_length(x.sealed)), 0) FROM service_secret x WHERE x.service_id = service.id) * 4 / 3), 0)::bigint AS bytes
FROM service WHERE swarm_id = $1 AND id <> sqlc.arg(without)::uuid;

-- name: InsertService :exec
INSERT INTO service (id, swarm_id, name, application, consumer, generation, operation, deployment, wanted, asked_swarm, requested_at, requested_by,
  changed_at, changed_revision)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 'running', $9, $10, $11, $12, $13);

-- name: DefineService :exec
-- The definition of the present generation.
UPDATE service SET spec = $2, spec_generation = generation, spec_healthy = false, replicas = sqlc.arg(replicas)::integer, consumer = $3, volume_names = $4,
  secret_names = $5, asked_swarm = $6, asked_node = $7, asked_replicas = sqlc.arg(replicas)::integer, salt = $8, request_mac = $9 WHERE id = $1;

-- name: NextService :exec
UPDATE service SET generation = $2, operation = $3, deployment = $4, begun = false, requested_at = $5, requested_by = $6, changed_at = $5,
  changed_revision = $7 WHERE id = $1;

-- name: SetServiceOwner :exec
-- It stays that of the first one.
UPDATE service SET owner = sqlc.arg(owner)::text WHERE id = $1 AND owner IS NULL;

-- name: SetServiceReplicas :exec
UPDATE service SET replicas = sqlc.arg(replicas)::integer WHERE id = $1;

-- name: EndService :exec
UPDATE service SET wanted = $2, changed_at = $3, changed_revision = $4 WHERE id = $1;

-- name: TouchEndedServices :exec
-- Another manager has to confirm them.
UPDATE service SET changed_revision = $2 WHERE swarm_id = $1 AND wanted <> 'running';

-- name: SetServiceBegun :exec
UPDATE service SET begun = true WHERE id = $1;

-- name: SetServiceHealthy :exec
UPDATE service SET spec_healthy = true, left_image = NULL WHERE id = $1;

-- name: SetServiceTaken :exec
-- A takeover is done: the name, and how many replicas it had then.
UPDATE service SET name = $2, replicas = sqlc.arg(replicas)::integer WHERE id = $1;

-- name: SetServicesServed :exec
UPDATE service SET served = true WHERE swarm_id = $1 AND NOT served;

-- name: DeleteService :exec
DELETE FROM service WHERE id = $1;

-- name: PutServiceSecret :exec
INSERT INTO service_secret (service_id, node_id, sealed, sealed_for) VALUES ($1, $2, $3, $4);

-- name: DeleteServiceSecrets :exec
DELETE FROM service_secret WHERE service_id = $1;

-- name: ListServiceSecretsOf :many
-- Those that a node can open.
SELECT * FROM service_secret WHERE node_id = $1;

-- name: InsertServiceResult :exec
INSERT INTO service_result (service_id, generation, operation, deployment, outcome, requested_at, requested_by) VALUES ($1, $2, $3, $4, 'pending', $5, $6);

-- name: DropOldServiceResults :exec
DELETE FROM service_result WHERE service_id = $1 AND generation <= $2;

-- name: SettleService :execrows
UPDATE service_result SET outcome = $3, kept = $4, reason = $5, problem = $6, failed_tasks = $7, image_digest = $8, at = sqlc.arg(at)::timestamptz,
  healthy_since = $9, image_local = $10
WHERE service_id = $1 AND generation = $2 AND outcome = 'pending';

-- name: SetServiceProgress :execrows
-- What a pending result says already.
UPDATE service_result SET healthy_since = $3, image_local = $4
WHERE service_id = $1 AND generation = $2 AND outcome = 'pending' AND (healthy_since, image_local) IS DISTINCT FROM ($3, $4);

-- name: SetServiceReturns :exec
UPDATE service_result SET returns_to = $3 WHERE service_id = $1 AND generation = $2;

-- name: KeepServiceVersion :exec
-- The present definition, before another one takes its place.
INSERT INTO service_version (service_id, generation, spec, consumer, replicas, volume_names, secret_names, asked_swarm, asked_node, asked_replicas, salt, request_mac)
SELECT id, spec_generation, spec, consumer, replicas, volume_names, secret_names, asked_swarm, asked_node, asked_replicas, salt, request_mac FROM service WHERE id = $1;

-- name: KeepServiceVersionSecrets :exec
INSERT INTO service_version_secret (service_id, generation, node_id, sealed, sealed_for)
SELECT s.id, s.spec_generation, x.node_id, x.sealed, x.sealed_for FROM service s JOIN service_secret x ON x.service_id = s.id WHERE s.id = $1;

-- name: ListServiceVersions :many
-- The newest first.
SELECT * FROM service_version WHERE sqlc.narg(service)::uuid IS NULL OR service_id = sqlc.narg(service) ORDER BY service_id, generation DESC;

-- name: ReturnService :exec
-- The present generation has the definition of an earlier one again.
-- What runs is the definition that was healthy last: after a rollback that failed it is still the one that the first rollback left.
UPDATE service SET left_image = CASE WHEN service.spec_healthy THEN service.spec->>'image' ELSE coalesce(service.left_image, service.spec->>'image') END, spec = v.spec, spec_generation = service.generation, spec_healthy = false, consumer = v.consumer, replicas = v.replicas, volume_names = v.volume_names,
  secret_names = v.secret_names, asked_swarm = v.asked_swarm, asked_node = v.asked_node, asked_replicas = v.asked_replicas, salt = v.salt, request_mac = v.request_mac
FROM service_version v WHERE service.id = $1 AND v.service_id = service.id AND v.generation = $2;

-- name: ReturnServiceSecrets :exec
INSERT INTO service_secret (service_id, node_id, sealed, sealed_for)
SELECT x.service_id, x.node_id, x.sealed, x.sealed_for FROM service_version_secret x WHERE x.service_id = $1 AND x.generation = $2;

-- name: DeleteServiceVersion :exec
DELETE FROM service_version WHERE service_id = $1 AND generation = $2;

-- name: DeleteServiceVersionsBefore :exec
DELETE FROM service_version WHERE service_id = $1 AND generation < $2;

-- name: SizeOfService :one
-- As SumServices counts it.
SELECT (1024 + coalesce(octet_length(spec::text), 0) + (
  SELECT coalesce(max(octet_length(x.sealed)), 0) FROM service_secret x WHERE x.service_id = service.id) * 4 / 3)::bigint AS bytes
FROM service WHERE id = $1;

-- name: ListNodesWithVolumes :many
-- The swarm nodes that have all of these volumes.
SELECT DISTINCT n.id FROM swarm_node n JOIN docker_agent d ON d.swarm_node_id = n.id
WHERE n.swarm_id = $1 AND d.volume_names @> sqlc.arg(names)::text[] ORDER BY n.id;

-- name: InsertServiceQuestion :exec
INSERT INTO service_question (id, node_id, service, asked_at) VALUES ($1, $2, $3, $4);

-- name: NextServiceQuestion :many
-- One at a time: each has a whole definition, and the wanted list has a limit.
SELECT id, service FROM service_question WHERE node_id = $1 AND answer IS NULL ORDER BY asked_at, id LIMIT 1;

-- name: AnswerServiceQuestion :execrows
UPDATE service_question SET answer = $3 WHERE id = $1 AND node_id = $2 AND answer IS NULL;

-- name: GetServiceAnswer :one
SELECT answer FROM service_question WHERE id = $1;

-- name: DropServiceQuestion :execrows
DELETE FROM service_question WHERE id = $1;

-- name: DropOldServiceQuestions :many
DELETE FROM service_question WHERE asked_at < sqlc.arg(before)::timestamptz RETURNING node_id;

-- name: InsertServiceLogQuestion :exec
INSERT INTO service_log_question (id, service_id, node_id, task_id, lines, asked_at) VALUES ($1, $2, $3, $4, $5, $6);

-- name: ListServiceLogQuestionsOf :many
SELECT id, service_id, task_id, lines FROM service_log_question WHERE node_id = $1 AND answer IS NULL ORDER BY asked_at, id LIMIT 100;

-- name: AnswerServiceLogQuestion :execrows
UPDATE service_log_question SET answer = $3 WHERE id = $1 AND node_id = $2 AND answer IS NULL;

-- name: GetServiceLogAnswer :one
SELECT answer FROM service_log_question WHERE id = $1;

-- name: DeleteServiceLogQuestion :execrows
DELETE FROM service_log_question WHERE id = $1 AND answer IS NOT NULL;

-- name: DropServiceLogQuestion :execrows
DELETE FROM service_log_question WHERE id = $1;

-- name: DropOldServiceLogQuestions :many
DELETE FROM service_log_question WHERE asked_at < sqlc.arg(before)::timestamptz RETURNING node_id;

-- name: GetServiceResult :one
SELECT * FROM service_result WHERE service_id = $1 AND generation = $2;

-- name: ListServiceResults :many
SELECT * FROM service_result WHERE service_id = $1 ORDER BY generation DESC;

-- name: ListPresentResults :many
-- That of the present generation of each service.
SELECT r.* FROM service_result r JOIN service s ON s.id = r.service_id AND s.generation = r.generation
WHERE sqlc.narg(id)::uuid IS NULL OR s.id = sqlc.narg(id);

-- name: ListReportedServices :many
SELECT * FROM reported_service WHERE sqlc.narg(id)::uuid IS NULL OR id = sqlc.narg(id) ORDER BY swarm_id, id;

-- name: ListReportedServicesOf :many
SELECT * FROM reported_service WHERE swarm_id = $1 ORDER BY id;

-- name: PutReportedService :exec
INSERT INTO reported_service (swarm_id, id, name, consumer, generation, state, state_since, problem, image, replicas, running, update_status, tasks,
  inspect_hash, first_seen_at, content_hash, live)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17)
ON CONFLICT (swarm_id, id) DO UPDATE SET name = excluded.name, consumer = excluded.consumer, generation = excluded.generation, state = excluded.state,
  state_since = excluded.state_since, problem = excluded.problem, image = excluded.image, replicas = excluded.replicas, running = excluded.running,
  update_status = excluded.update_status, tasks = excluded.tasks, inspect_hash = excluded.inspect_hash, content_hash = excluded.content_hash,
  live = excluded.live;

-- name: DeleteReportedServices :exec
DELETE FROM reported_service WHERE swarm_id = $1 AND id <> ALL(sqlc.arg(keep)::uuid[]);

-- name: ListMissingServiceInspects :many
-- Of the swarm that the node acts for. One whose memory limit was never read counts as missing.
SELECT r.id FROM reported_service r JOIN swarm s ON s.id = r.swarm_id LEFT JOIN service_inspect i ON i.swarm_id = r.swarm_id AND i.id = r.id
WHERE s.acting_node = $1 AND r.inspect_hash IS NOT NULL AND (r.inspect_hash IS DISTINCT FROM i.hash OR i.memory_of IS DISTINCT FROM i.hash) ORDER BY r.id;

-- name: PutServiceInspect :execrows
INSERT INTO service_inspect (swarm_id, id, hash, document, memory_bytes, memory_of)
SELECT r.swarm_id, r.id, sqlc.arg(hash)::text, sqlc.arg(document)::bytea, sqlc.narg(memory_bytes)::bigint, sqlc.arg(hash)::text FROM reported_service r JOIN swarm s ON s.id = r.swarm_id
WHERE s.acting_node = $1 AND r.id = $2
ON CONFLICT (swarm_id, id) DO UPDATE SET hash = excluded.hash, document = excluded.document, memory_bytes = excluded.memory_bytes, memory_of = excluded.memory_of;

-- name: ListServiceLoads :many
-- What decides how much memory each service takes, and where (nodes-75). ran is the last generation before this one that got healthy: by its result, and by the definition that would be put back
-- when the result is older than that, as a version of this service from before nodes-75 writes none. docker_fresh: the memory is of the document that Docker has now.
SELECT s.id, s.swarm_id, s.name, s.owner, s.wanted, s.operation, s.replicas, s.asked_replicas, s.volume_names, s.spec_healthy, res.outcome,
  (s.spec IS NOT NULL)::boolean AS defined, coalesce(s.spec_generation = s.generation, false)::boolean AS defines, coalesce((s.spec->>'memoryMb')::integer, 0)::integer AS memory_mb,
  coalesce(s.spec->>'node', '')::text AS node, coalesce(jsonb_array_length(s.spec->'volumes') + jsonb_array_length(s.spec->'binds') + coalesce(jsonb_array_length(s.spec->'directories'), 0) > 0, false)::boolean AS has_data,
  (s.application IS NOT NULL AND s.name IS NOT NULL)::boolean AS taken,
  (b.service_id IS NOT NULL)::boolean AS has_before, coalesce(ran.ran_replicas, CASE WHEN b.service_id IS NOT NULL THEN b.replicas END) AS ran_replicas,
  coalesce(ran.ran_memory_bytes, CASE WHEN b.service_id IS NOT NULL THEN coalesce((b.spec->>'memoryMb')::bigint * 1048576, 0) END) AS ran_memory_bytes,
  r.state, r.replicas AS docker_replicas, r.tasks, (r.live IS NOT NULL AND r.live->>'replicas' IS NULL)::boolean AS is_global, i.memory_bytes AS docker_memory_bytes,
  coalesce(i.memory_of = r.inspect_hash, false)::boolean AS docker_fresh
FROM service s
LEFT JOIN service_result res ON res.service_id = s.id AND res.generation = s.generation
LEFT JOIN service_version b ON b.service_id = s.id AND b.generation = (SELECT max(v.generation) FROM service_version v WHERE v.service_id = s.id)
LEFT JOIN service_result ran ON ran.service_id = s.id AND ran.generation = (SELECT max(x.generation) FROM service_result x WHERE x.service_id = s.id AND x.ran_replicas IS NOT NULL)
  AND ran.generation >= coalesce(b.generation, 0)
LEFT JOIN reported_service r ON r.swarm_id = s.swarm_id AND r.id = s.id
LEFT JOIN service_inspect i ON i.swarm_id = s.swarm_id AND i.id = s.id
ORDER BY s.id;

-- name: KeepWhatRan :exec
-- Before the next generation of a service: what the present one ran with, if it got healthy. A restart or a scale after a definition that never did runs what Docker has, and only the scale
-- has a number of tasks of its own. Nothing is kept while that is not known.
UPDATE service_result res SET ran_replicas = x.replicas, ran_memory_bytes = x.bytes
FROM (SELECT s.id, s.generation, CASE WHEN s.spec IS NOT NULL AND NOT s.spec_healthy AND s.operation = 'restart' THEN r.replicas ELSE s.replicas END AS replicas,
    CASE WHEN s.spec_healthy THEN greatest(coalesce((s.spec->>'memoryMb')::bigint * 1048576, 0), CASE WHEN i.memory_of = r.inspect_hash THEN i.memory_bytes END)
      WHEN s.spec IS NULL OR i.memory_of = r.inspect_hash THEN i.memory_bytes END AS bytes
  FROM service s LEFT JOIN reported_service r ON r.swarm_id = s.swarm_id AND r.id = s.id LEFT JOIN service_inspect i ON i.swarm_id = s.swarm_id AND i.id = s.id
  WHERE s.id = $1) x
WHERE res.service_id = x.id AND res.generation = x.generation AND res.outcome = 'healthy' AND x.replicas IS NOT NULL AND x.bytes IS NOT NULL;

-- name: ListWhatRan :many
-- What a service ran healthy with before: by its results, and by the definitions that are kept, with the replicas that they came with and those that they had last.
SELECT replicas, memory_bytes FROM (
  SELECT e.ran_replicas::integer AS replicas, e.ran_memory_bytes::bigint AS memory_bytes FROM service_result e WHERE e.service_id = $1 AND e.ran_replicas IS NOT NULL
  UNION SELECT v.replicas, coalesce((v.spec->>'memoryMb')::bigint * 1048576, 0)::bigint FROM service_version v WHERE v.service_id = $1
  UNION SELECT v.asked_replicas, coalesce((v.spec->>'memoryMb')::bigint * 1048576, 0)::bigint FROM service_version v WHERE v.service_id = $1) x
ORDER BY 1, 2;

-- name: GetReportedMemory :one
-- The memory limit of a service in Docker, null when it is not known.
SELECT i.memory_bytes FROM reported_service r LEFT JOIN service_inspect i ON i.swarm_id = r.swarm_id AND i.id = r.id WHERE r.swarm_id = $1 AND r.id = $2;

-- name: GetServiceInspect :one
SELECT document FROM service_inspect WHERE swarm_id = $1 AND id = $2;

-- name: ListUnmanagedServices :many
SELECT * FROM unmanaged_service WHERE sqlc.narg(swarm)::text IS NULL OR swarm_id = sqlc.narg(swarm) ORDER BY swarm_id, name;

-- name: DeleteUnmanagedServices :exec
DELETE FROM unmanaged_service WHERE swarm_id = $1;

-- name: InsertUnmanagedService :exec
INSERT INTO unmanaged_service (swarm_id, name, application, image, live) VALUES ($1, $2, $3, $4, $5);

-- name: ListTaskContainers :many
SELECT * FROM task_container WHERE sqlc.narg(node)::uuid IS NULL OR node_id = sqlc.narg(node) ORDER BY node_id, id;

-- name: DeleteTaskContainers :exec
DELETE FROM task_container WHERE node_id = $1;

-- name: InsertTaskContainer :exec
INSERT INTO task_container (node_id, id, task, state, health, exit_code, out_of_memory) VALUES ($1, $2, $3, $4, $5, $6, $7);

-- name: MoveServiceRemovals :exec
-- To another acting manager.
UPDATE orphan_removal o SET node_id = sqlc.arg(new_node), revision = sqlc.arg(revision) WHERE o.kind = 'service' AND o.node_id = sqlc.arg(old_node)
  AND NOT EXISTS (SELECT 1 FROM orphan_removal x WHERE x.kind = 'service' AND x.node_id = sqlc.arg(new_node) AND x.id = o.id);

-- name: ListServiceNamesOf :many
-- The services that are wanted in a swarm whose last manager a node is. A node that has left the network can still be the one that acted for it.
SELECT coalesce(s.name, s.application, s.id::text)::text AS name FROM service s
WHERE s.wanted = 'running'
  AND (EXISTS (SELECT 1 FROM swarm w WHERE w.id = s.swarm_id AND w.acting_node = sqlc.arg(node)::uuid)
    OR EXISTS (SELECT 1 FROM swarm_node n JOIN docker_agent d ON d.swarm_node_id = n.id WHERE n.swarm_id = s.swarm_id AND n.role = 'manager' AND d.node_id = sqlc.arg(node)::uuid))
  AND NOT EXISTS (SELECT 1 FROM swarm_node n JOIN docker_agent d ON d.swarm_node_id = n.id WHERE n.swarm_id = s.swarm_id AND n.role = 'manager' AND d.node_id <> sqlc.arg(node)::uuid)
ORDER BY 1;

-- name: CountRunningTasksOf :one
SELECT count(*) FROM task_container WHERE node_id = $1 AND state = 'running';
