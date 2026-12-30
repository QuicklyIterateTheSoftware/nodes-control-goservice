-- Public-endpoint node type (nodes-156 / qits-5995): machines that run standalone public-ingress
-- without WireGuard, Docker, swarm, or the node agent.

ALTER TABLE node
  ADD COLUMN kind text NOT NULL DEFAULT 'node' CHECK (kind IN ('node', 'public-endpoint'));

ALTER TABLE node
  ADD CONSTRAINT node_public_endpoint_columns CHECK (
    kind <> 'public-endpoint' OR (
      address IS NULL AND
      public_key IS NULL AND
      signing_key IS NULL AND
      joined_at IS NULL AND
      last_contact_at IS NULL AND
      reported_at IS NULL AND
      proxy_problem IS NULL AND
      usable_memory_mb IS NULL AND
      swarm_subnet IS NULL AND
      proxy = false AND
      wsl2_nat = false AND
      allotments_apply = false
    )
  );

ALTER TABLE public_address ALTER COLUMN port DROP NOT NULL;

CREATE TABLE public_endpoint (
  node_id           uuid PRIMARY KEY REFERENCES node (id) ON DELETE CASCADE,
  management_port   integer NOT NULL DEFAULT 8443 CHECK (management_port BETWEEN 1 AND 65535),
  cert_fingerprint  text CHECK (cert_fingerprint ~ '^[0-9a-f]{64}$'),
  pinned_at         timestamptz,
  enroll_token_hash bytea UNIQUE,
  enroll_expires_at timestamptz,
  enroll_created_by text,
  key_id            text,
  key_expires_at    timestamptz,
  outside           boolean NOT NULL DEFAULT true,
  pinned_version    text,
  script_sha256     text REFERENCES join_script (sha256) ON DELETE SET NULL,
  CHECK ((cert_fingerprint IS NULL) = (pinned_at IS NULL)),
  CHECK ((enroll_token_hash IS NULL) = (enroll_expires_at IS NULL)),
  CHECK ((key_id IS NULL) = (key_expires_at IS NULL))
);
