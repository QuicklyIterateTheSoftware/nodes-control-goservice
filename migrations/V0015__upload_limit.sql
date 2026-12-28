-- What the nodes behind one internet address may send together into a shared network (nodes-47). A task from before this knows none of it.
ALTER TABLE node_share
  ADD COLUMN upload_mbit  integer CHECK (upload_mbit > 0), -- null: no limit
  ADD COLUMN upload_until timestamptz;                     -- when it ends by itself. Null: not
