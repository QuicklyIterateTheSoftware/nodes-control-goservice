-- When the agent's own updater asked last, also while the runners update (nodes-85). It is only shown. It is no column of agent_update, whose rows decide
-- about the offers: a node without a runner has none there. The service before this one leaves this table alone. No row: it has not asked since this table is there.
CREATE TABLE agent_updater_question (
  node_id  uuid PRIMARY KEY REFERENCES node (id) ON DELETE CASCADE,
  asked_at timestamptz NOT NULL
);
