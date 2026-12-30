-- name: ListContainerReferences :many
-- What the consumers call their containers on a node.
SELECT id, consumer, reference FROM container WHERE node_id = $1;
