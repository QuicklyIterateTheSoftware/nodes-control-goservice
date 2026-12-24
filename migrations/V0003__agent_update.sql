-- The updates of the agent, one node after the other (qits-5018). A row for each node whose runner asked.
CREATE TABLE agent_update (
  node_id         uuid PRIMARY KEY REFERENCES node (id) ON DELETE CASCADE,
  asked_at        timestamptz NOT NULL,           -- the last question of the node's runner
  installed       text NOT NULL,                  -- the build that the runner found on the machine then
  platform_host   boolean NOT NULL,               -- the runner says it is the platform's own machine
  wanted_build    text NOT NULL,                  -- the newest build then
  wanted_at       timestamptz NOT NULL,           -- since when the runner asks for that one
  -- What it was last told to install. As long as it has not come back with it, no other node is told to.
  offered_build   text,
  offered_version text,
  offered_at      timestamptz,                    -- names the offer: another one when an admin says to try again
  problem         text,                           -- why the runner could not carry out that offer
  silent          boolean NOT NULL DEFAULT false, -- its agent did not call before either, so nobody waits for its report
  skipped_at      timestamptz,                    -- when an admin let the others go on without it
  CHECK ((offered_build IS NULL) = (offered_version IS NULL) AND (offered_build IS NULL) = (offered_at IS NULL))
);
