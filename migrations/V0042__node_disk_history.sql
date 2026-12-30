-- nodes-142: 10-day 5-minute low-water-mark history of every node's free disk backing /var/lib/docker.
--
-- One row per node and five minutes: at is the start of the interval, lowest_free_bytes and
-- total_bytes are those of the report with the least free bytes in it. An interval in which the
-- node sent nothing has no row. The service deletes rows after 10 days; a deleted node takes its
-- rows with it.
CREATE TABLE node_disk_history (
    node_id           uuid        NOT NULL REFERENCES node (id) ON DELETE CASCADE,
    at                timestamptz NOT NULL,
    lowest_free_bytes bigint      NOT NULL CHECK (lowest_free_bytes >= 0),
    total_bytes       bigint      NOT NULL CHECK (total_bytes > 0),
    PRIMARY KEY (node_id, at)
);
