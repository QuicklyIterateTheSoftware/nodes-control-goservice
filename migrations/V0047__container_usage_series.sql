-- 5 s usage series of managed containers, kept for 24 h after end so consumers such as qits-release
-- can read and snapshot them across restarts (qits-5973). No foreign key to container: giving up a
-- container deletes its row there while its series stays readable.
CREATE TABLE container_usage_series (
  container_id      uuid PRIMARY KEY,
  owner_service     text,
  node              text NOT NULL,
  cores             integer,
  node_memory_bytes bigint,
  disk_measured     boolean NOT NULL,
  every_seconds     integer NOT NULL DEFAULT 5 CHECK (every_seconds >= 1),
  points            jsonb NOT NULL DEFAULT '[]'::jsonb,
  started_at        timestamptz NOT NULL,
  updated_at        timestamptz NOT NULL,
  ended_at          timestamptz
);

CREATE INDEX container_usage_series_prune ON container_usage_series (coalesce(ended_at, updated_at));
