-- Backup store host and off-host restore-test node eligibility (nodes-168 / qits-6063).

ALTER TABLE node
  ADD COLUMN restore_test boolean NOT NULL DEFAULT false;

ALTER TABLE node
  ADD CONSTRAINT node_public_endpoint_restore_test CHECK (
    kind <> 'public-endpoint' OR restore_test = false
  );

CREATE TABLE backup_store (
  singleton      boolean PRIMARY KEY DEFAULT true CHECK (singleton),
  node_id        uuid NOT NULL UNIQUE REFERENCES node (id) ON DELETE CASCADE,
  leaf_cert_pem  text,
  leaf_chain_pem text,
  leaf_serial    text,
  cert_not_after timestamptz,
  sealed_key     bytea,
  sealed_for     text,
  state          text NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'running', 'stopped', 'error')),
  problem        text,
  reported_at    timestamptz,
  configured_at  timestamptz NOT NULL,
  configured_by  text NOT NULL,
  CHECK ((sealed_key IS NULL) = (sealed_for IS NULL)),
  CHECK ((leaf_cert_pem IS NULL) = (cert_not_after IS NULL))
);
