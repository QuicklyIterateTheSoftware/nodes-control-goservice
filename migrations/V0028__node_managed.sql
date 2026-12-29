-- What each node's agent manages of the platform in Docker: images, volumes, configs and secrets (nodes-20).
-- A standalone table so tasks from before this release keep running beside it during start-first updates and rollbacks.

CREATE TABLE node_managed (
  node_id     uuid PRIMARY KEY REFERENCES node (id) ON DELETE CASCADE,
  images      jsonb NOT NULL DEFAULT '[]',
  volumes     jsonb NOT NULL DEFAULT '[]',
  configs     jsonb NOT NULL DEFAULT '[]',
  secrets     jsonb NOT NULL DEFAULT '[]',
  reported_at timestamptz NOT NULL
);
