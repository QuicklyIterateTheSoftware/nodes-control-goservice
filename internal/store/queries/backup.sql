-- name: GetBackupStore :one
SELECT * FROM backup_store WHERE singleton = true;

-- name: SetBackupStore :exec
INSERT INTO backup_store (singleton, node_id, configured_at, configured_by)
VALUES (true, $1, $2, $3);

-- name: DeleteBackupStore :execrows
DELETE FROM backup_store WHERE singleton = true AND node_id = $1;

-- name: SetBackupStoreCert :exec
UPDATE backup_store
SET leaf_cert_pem = $2,
    leaf_chain_pem = $3,
    leaf_serial = $4,
    cert_not_after = $5,
    sealed_key = $6,
    sealed_for = $7
WHERE singleton = true AND node_id = $1;

-- name: ClearBackupStoreCert :exec
UPDATE backup_store
SET leaf_cert_pem = NULL,
    leaf_chain_pem = NULL,
    leaf_serial = NULL,
    cert_not_after = NULL,
    sealed_key = NULL,
    sealed_for = NULL
WHERE singleton = true AND node_id = $1;

-- name: SetBackupStoreReport :exec
UPDATE backup_store
SET state = $2,
    problem = $3,
    reported_at = $4
WHERE singleton = true AND node_id = $1;

-- name: ClearBackupStoreReport :exec
UPDATE backup_store
SET state = 'pending',
    problem = NULL,
    reported_at = NULL,
    leaf_cert_pem = NULL,
    leaf_chain_pem = NULL,
    leaf_serial = NULL,
    cert_not_after = NULL,
    sealed_key = NULL,
    sealed_for = NULL
WHERE singleton = true AND node_id = $1;

-- name: SetNodeRestoreTest :exec
UPDATE node SET restore_test = $2 WHERE id = $1;
