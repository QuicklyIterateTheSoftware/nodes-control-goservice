-- Explicit client identifier on personal devices and per-(owner, name, client) uniqueness (nodes-176).
-- Keeps DEFAULT 'wireguard' so an older binary inserting explicit columns during a rolling upgrade or rollback succeeds.

ALTER TABLE device
  ADD COLUMN client text NOT NULL DEFAULT 'wireguard' CHECK (client ~ '^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$');

UPDATE device SET client = 'qits-app' WHERE managed = true;

DROP INDEX device_name;
CREATE UNIQUE INDEX device_name ON device (owner, name, client) WHERE removed_at IS NULL;
