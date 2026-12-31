-- name: ListNodeMirrors :many
-- Those of one node, or all.
SELECT * FROM node_mirror WHERE sqlc.narg(node_id)::uuid IS NULL OR node_id = sqlc.narg(node_id);

-- name: SwitchNodeMirror :exec
INSERT INTO node_mirror (node_id, manager, version, switched_at) VALUES ($1, $2, $3, sqlc.arg(now)::timestamptz)
ON CONFLICT (node_id) DO UPDATE SET manager = excluded.manager, version = excluded.version, switched_at = excluded.switched_at;

-- name: SetMirrorResets :exec
UPDATE node_mirror SET reset_git = sqlc.arg(git), reset_packages = sqlc.arg(packages), reset_images = sqlc.arg(images) WHERE node_id = $1;

-- name: PutMirrorReport :exec
-- Null forgets it.
INSERT INTO node_mirror (node_id, report) VALUES ($1, $2) ON CONFLICT (node_id) DO UPDATE SET report = excluded.report;

-- name: ListMirrorClients :many
SELECT * FROM mirror_client ORDER BY client_id;

-- name: GetMirrorClient :one
-- The current one of a node.
SELECT * FROM mirror_client WHERE node_id = $1 AND current;

-- name: RetireMirrorClient :exec
UPDATE mirror_client SET current = false WHERE node_id = $1 AND current;

-- name: PutMirrorClient :exec
INSERT INTO mirror_client (client_id, node_id, current, sealed, sealed_for, created_at) VALUES ($1, $2, $3, $4, $5, $6);

-- name: DeleteMirrorClient :exec
DELETE FROM mirror_client WHERE client_id = $1;

-- name: ListAgentImages :many
-- What the agents are to pull or run, what they last said that runs, what a service can go back to and the agent that a node was told to install, each with the node
-- that needs it: nodes-control while no manager acts for the swarm. Containers are pinned only while wanted = 'running' and the current generation is not yet
-- running (no report at that generation, or pulling/starting), so already-running, stopped, exited and failed containers do not keep old images pinned in the registry;
-- renewing or starting bumps generation and re-pins until the new generation runs. Without the mirrors.
SELECT i.image::text AS image, coalesce(n.target_name, 'nodes-control')::text AS target_name, i.reason::text AS reason FROM (
  SELECT c.spec->>'image' AS image, c.node_id, 'PINNED' AS reason
  FROM container c
  LEFT JOIN reported_container r
    ON r.node_id = c.node_id AND r.id = c.id AND r.generation = c.generation
  WHERE c.wanted = 'running'
    AND (r.id IS NULL OR r.state IN ('pulling', 'starting'))
  UNION SELECT s.spec->>'image', w.acting_node, 'PINNED' FROM service s JOIN swarm w ON w.id = s.swarm_id WHERE s.wanted = 'running' AND s.spec IS NOT NULL
  UNION SELECT r.image, w.acting_node, 'RUNNING' FROM reported_service r JOIN swarm w ON w.id = r.swarm_id WHERE r.state <> 'gone'
  UNION SELECT v.spec->>'image', w.acting_node, 'ROLLBACK' FROM service_version v JOIN service s ON s.id = v.service_id JOIN swarm w ON w.id = s.swarm_id WHERE s.wanted = 'running'
  UNION SELECT s.left_image, w.acting_node, 'ROLLBACK' FROM service s JOIN swarm w ON w.id = s.swarm_id WHERE s.wanted = 'running' AND s.left_image IS NOT NULL
  UNION SELECT 'qits/nodes-control:' || u.offered_version, u.node_id, 'PINNED' FROM agent_update u WHERE u.offered_version <> ''
) i LEFT JOIN node n ON n.id = i.node_id WHERE i.image <> '' ORDER BY image, target_name, reason;

-- name: ForgetMirrorReport :exec
UPDATE node_mirror SET report = NULL WHERE node_id = $1;
