-- Whether a join token is for a machine outside (nodes-31): the service is connected to the public ingress only while such
-- an invitation is open. Null is one of a version before this, which did not say; it counts as outside until it ends.

ALTER TABLE join_token ADD COLUMN outside boolean;
