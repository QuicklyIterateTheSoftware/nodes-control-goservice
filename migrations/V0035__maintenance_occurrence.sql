-- When somebody ended an occurrence of a recurring window before its time (qits-5915). It is about the occurrence that held then, and about no later one, so it need not
-- be cleared. A task from before this does not read it: to that one the occurrence holds until its planned end.
ALTER TABLE maintenance_schedule ADD COLUMN ended_at timestamptz;
