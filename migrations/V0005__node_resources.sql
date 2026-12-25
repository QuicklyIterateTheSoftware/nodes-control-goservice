-- What the agent of each node last measured of its machine (nodes-8): only the newest, which each call replaces.
CREATE TABLE node_resources (
  node_id                   uuid PRIMARY KEY REFERENCES node (id) ON DELETE CASCADE,
  received_at               timestamptz NOT NULL, -- by the clock of the service
  memory_total_bytes        bigint NOT NULL CHECK (memory_total_bytes >= 0),
  memory_available_bytes    bigint NOT NULL CHECK (memory_available_bytes >= 0),
  memory_used_bytes         bigint NOT NULL CHECK (memory_used_bytes >= 0),
  cpu_cores                 integer NOT NULL CHECK (cpu_cores >= 1),
  cpu_busy_percent          double precision CHECK (cpu_busy_percent BETWEEN 0 AND 100), -- null until the agent has two samples
  file_systems              jsonb NOT NULL,       -- [{mountPoint, sizeBytes, usedBytes, availableBytes}], as the agent sent them
  unmeasurable_mount_points text[] NOT NULL       -- file systems that another mount covers, where the agent runs
);
