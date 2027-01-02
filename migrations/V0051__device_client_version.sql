-- Track reported clientVersion and clientVersionUpdatedAt on personal devices (nodes-177).
-- Both columns are nullable with NULL defaults so an older binary executing explicit-column
-- INSERT INTO device (...) during a rolling upgrade or rollback succeeds with (NULL, NULL).

ALTER TABLE device
  ADD COLUMN client_version text CHECK (client_version IS NULL OR client_version ~ '^[0-9A-Za-z][0-9A-Za-z._+-]{0,63}$'),
  ADD COLUMN client_version_updated_at timestamptz,
  ADD CONSTRAINT device_client_version_pair CHECK ((client_version IS NULL) = (client_version_updated_at IS NULL));
