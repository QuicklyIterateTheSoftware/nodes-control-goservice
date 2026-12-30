-- Immutable rendered join scripts per invitation (nodes-159): the invitation line carries the script's SHA-256 and
-- fetches /join/sh/<sha256>, so an open invitation keeps working across a nodes-control release that changes join.sh or
-- the agent binary. Unreferenced rows are pruned by KeepCleaningUp once past a grace window.

CREATE TABLE join_script (
  sha256 text PRIMARY KEY CHECK (sha256 ~ '^[0-9a-f]{64}$'),
  agent_version text NOT NULL,
  script text NOT NULL,
  created_at timestamptz NOT NULL
);

ALTER TABLE join_token ADD COLUMN script_sha256 text REFERENCES join_script(sha256) ON DELETE SET NULL;
