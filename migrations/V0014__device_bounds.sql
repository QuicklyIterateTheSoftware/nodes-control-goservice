-- What the check of the devices found missing (nodes-45).
-- A task from before this runs on beside the new one, and reads and writes none of it: both tables are new.

-- Who was deleted at qits-idp. A sign-in of theirs can live on for some minutes, and must not add a device that nobody removes.
CREATE TABLE deleted_person (
  id uuid PRIMARY KEY, -- the subject at the idp
  at timestamptz NOT NULL
);

-- Why the entrance for devices is off although nobody switched it off. No row: somebody did, or it is on.
CREATE TABLE device_entrance_lost (
  one    boolean PRIMARY KEY DEFAULT true CHECK (one),
  target text NOT NULL, -- the name of the node that was the entrance
  reason text NOT NULL CHECK (reason IN ('removed', 'new-keys', 'deleted')),
  at     timestamptz NOT NULL
);

-- Removed devices stay for ever, so nothing may read all of them.
CREATE INDEX device_owner ON device (owner, created_at);
CREATE INDEX device_untold ON device (removed_at, id) WHERE removed_at IS NOT NULL AND NOT removal_told;
