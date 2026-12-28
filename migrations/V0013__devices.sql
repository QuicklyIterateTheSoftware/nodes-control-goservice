-- Phones and WireGuard clients in the network of the nodes, and the node that lets them in (nodes-45).
-- A task from before this runs on beside the new one, and reads and writes none of it: both tables are new.

-- A device is no node: nothing is placed on one, and no list of nodes has it. A row stays for ever, also of a removed one, so
-- that its key and its id never get in again.
CREATE TABLE device (
  id             uuid PRIMARY KEY,
  owner          text NOT NULL,        -- the subject of a person at the idp, or of an agent with admin rights
  name           text NOT NULL,
  public_key     text NOT NULL UNIQUE, -- of its WireGuard. The private one never comes here
  address        inet NOT NULL,        -- of a removed device: the one it had, which another one can have now
  managed        boolean NOT NULL,     -- it keeps its config current itself
  created_at     timestamptz NOT NULL,
  created_by     text NOT NULL,
  last_seen_at   timestamptz,          -- as the agent of the entrance last said
  removed_at     timestamptz,
  removed_by     text,
  removed_reason text CHECK (removed_reason IN ('removed', 'user-deleted')),
  removal_told   boolean NOT NULL DEFAULT false, -- DeviceRemoved is published
  CHECK ((removed_at IS NULL) = (removed_by IS NULL) AND (removed_at IS NULL) = (removed_reason IS NULL))
);
CREATE UNIQUE INDEX device_address ON device (address) WHERE removed_at IS NULL;
CREATE UNIQUE INDEX device_name ON device (owner, name) WHERE removed_at IS NULL;

-- The one node that devices call. No row: the entrance is off.
CREATE TABLE device_entrance (
  one     boolean PRIMARY KEY DEFAULT true CHECK (one),
  node_id uuid NOT NULL REFERENCES node (id) ON DELETE CASCADE,
  set_at  timestamptz NOT NULL,
  set_by  text NOT NULL
);
