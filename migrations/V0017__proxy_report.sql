-- What the agent of a node last said of its proxy (qits-5485). Null: it has none, or its agent is from before this. Empty: it serves. Else why not.
ALTER TABLE node ADD COLUMN proxy_problem text;
