-- Automatic enrollment of joining nodes in shared networks, and admin opt-outs (nodes-56).
-- Kept separate from share_use so older tasks during start-first updates only ever see active uses.
CREATE TABLE share_use_auto (
  node_id      uuid NOT NULL REFERENCES node (id) ON DELETE CASCADE,
  sharer_id    uuid NOT NULL REFERENCES node_share (node_id) ON DELETE CASCADE,
  kind         text NOT NULL CHECK (kind IN ('pending', 'trial', 'failed', 'off')),
  trial_id     uuid,
  seconds      integer,
  requested_at timestamptz,
  requested_by text,
  said_state   text,
  said_problem text,
  said_at      timestamptz,
  PRIMARY KEY (node_id, sharer_id)
);
