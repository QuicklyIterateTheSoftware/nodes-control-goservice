-- The memory limit that Docker has for a service, out of its inspect document (nodes-75): the only place that says it of a service that was taken over and never defined.
-- A task from before this runs on beside the new one: it writes a document without these columns, and memory_of then names another one, so that the document is asked for again.
ALTER TABLE service_inspect
  ADD COLUMN memory_bytes bigint, -- 0: no limit. Null: the document does not say it
  ADD COLUMN memory_of    text;   -- the hash of the document that it was read from

-- What a generation that got healthy ran with, written when the next one takes its place: a service may always go back to that. Null: it never got healthy, or it is from before this.
ALTER TABLE service_result
  ADD COLUMN ran_replicas     integer,
  ADD COLUMN ran_memory_bytes bigint; -- of one task. 0: no limit
