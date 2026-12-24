-- The key that signs what the agents are told (qits-5016), one row, made at the first use. The agents have its public
-- half from their join. README.md, "The service's key", says how to change it.
CREATE TABLE service_key (
  one        boolean PRIMARY KEY DEFAULT true CHECK (one),
  seed       bytea NOT NULL CHECK (octet_length(seed) = 32), -- the private key, Ed25519
  created_at timestamptz NOT NULL
);
