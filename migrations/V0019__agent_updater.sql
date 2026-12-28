-- The agent of a node can update itself (nodes-17). Only one of the two gets offers: the runner of qits-system, or the agent's own updater. The columns of
-- before are about that one: asked_at, installed and the offer. The service before this one writes them without knowing the new ones, and only for the runner.
ALTER TABLE agent_update
  ADD COLUMN updater        text NOT NULL DEFAULT 'runner' CHECK (updater IN ('runner', 'agent')),
  ADD COLUMN other_asked_at timestamptz,  -- the last question of the other one of the two
  ADD COLUMN alone_since    timestamptz,  -- since when only the other one asks, without a pause; null when the updater asked last
  ADD COLUMN own_offered_at timestamptz,  -- the offered_at that the agent's own updater was given. Another one than offered_at: the offer is the runner's
  ADD COLUMN failed_build   text,         -- the build whose failure was told last. It stays when the offer is gone
  ADD COLUMN failed_at      timestamptz;
