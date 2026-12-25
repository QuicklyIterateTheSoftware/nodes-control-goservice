-- The key that signs the download keys of join tokens (nodes-3, qits-5197), one row, made at the first use. The public
-- ingress lets /join/sh and /join/nodes-agent through only with a download key it verifies with the public half.
CREATE TABLE download_key (
  one        boolean PRIMARY KEY DEFAULT true CHECK (one),
  seed       bytea NOT NULL CHECK (octet_length(seed) = 32), -- the private key, Ed25519
  created_at timestamptz NOT NULL
);

-- The download key of a join token: its key id, and its expiry, which is the token's. Null for tokens of before.
ALTER TABLE join_token
  ADD COLUMN key_id text CHECK (length(key_id) = 22),
  ADD COLUMN key_expires_at timestamptz;

-- The download keys that end before their expiry: at once when their token is replaced or taken back or its node is
-- removed, and 15 minutes after the token is used. The public ingress hears of each one, and refuses it until its
-- expiry. A row is deleted after it.
CREATE TABLE ended_download_key (
  key_id  text PRIMARY KEY CHECK (length(key_id) = 22),
  ends_at timestamptz NOT NULL,
  until   timestamptz NOT NULL -- the key's expiry
);
CREATE INDEX ended_download_key_ends_at ON ended_download_key (ends_at);
