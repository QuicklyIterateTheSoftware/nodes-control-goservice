-- The nodes of the network (qits-5011).

-- One row. Every write locks it first, so writes go one after the other: no two nodes can get one
-- address, and a join token is spent once.
CREATE TABLE network (
  one      boolean PRIMARY KEY DEFAULT true CHECK (one),
  revision bigint NOT NULL                 -- rises with every change that a peer list or a name shows
);
INSERT INTO network (revision) VALUES (0);

-- Every target of qits-system, joined or not.
CREATE TABLE node (
  id              uuid PRIMARY KEY,        -- the target's id
  target_name     text NOT NULL,           -- as qits-system last said it
  name            text UNIQUE,             -- target_name, when it can be a DNS name here
  name_problem    text CHECK (name_problem IN ('not-a-dns-label', 'in-use')),
  address         inet UNIQUE,
  public_key      text UNIQUE,             -- of its WireGuard tunnels
  signing_key     text UNIQUE,             -- Ed25519, of its agent's calls
  joined_at       timestamptz,
  last_contact_at timestamptz,             -- the last call of its agent
  memory_limit_mb integer NOT NULL DEFAULT 128 CHECK (memory_limit_mb BETWEEN 64 AND 4096), -- for its agent
  revision        bigint NOT NULL,         -- the revision at which its entry last changed
  -- What its agent last reported: its version, the UDP port it listens on, and whether it is a WSL2 behind its host's NAT.
  reported_at     timestamptz,
  agent_version   text,
  listen_port     integer CHECK (listen_port BETWEEN 1 AND 65535),
  wsl2_nat        boolean NOT NULL DEFAULT false,
  CHECK ((name IS NULL) = (name_problem IS NOT NULL)),
  CHECK ((address IS NULL) = (public_key IS NULL) AND (address IS NULL) = (joined_at IS NULL)
    AND (address IS NULL) = (signing_key IS NULL)),
  CHECK ((reported_at IS NULL) = (listen_port IS NULL) AND (reported_at IS NULL) = (agent_version IS NULL))
);
CREATE INDEX node_target_name ON node (target_name);

-- A node's join token. A new one replaces it. Only the sha256 of the token is kept.
CREATE TABLE join_token (
  node_id    uuid PRIMARY KEY REFERENCES node (id) ON DELETE CASCADE,
  token_hash bytea NOT NULL UNIQUE,
  created_by text NOT NULL,
  memory_limit_mb integer CHECK (memory_limit_mb BETWEEN 64 AND 4096), -- for the node when it joins; null keeps the node's
  expires_at timestamptz NOT NULL,
  used_at    timestamptz
);

-- Where a node can be dialled from the internet, with UDP. What an admin recorded, never what somebody
-- observed. A node that has joined and has one is a gateway.
CREATE TABLE public_address (
  node_id uuid NOT NULL REFERENCES node (id) ON DELETE CASCADE,
  address inet NOT NULL,
  port    integer NOT NULL CHECK (port BETWEEN 1 AND 65535),
  PRIMARY KEY (node_id, address)
);

-- What other nodes may open on a node. No row: only ping.
CREATE TABLE allowed_port (
  node_id  uuid NOT NULL REFERENCES node (id) ON DELETE CASCADE,
  protocol text NOT NULL CHECK (protocol IN ('tcp', 'udp')),
  port     integer NOT NULL CHECK (port BETWEEN 1 AND 65535),
  PRIMARY KEY (node_id, protocol, port)
);

-- The signed tokens of agents that were used and have not expired: each works once.
CREATE TABLE agent_token (
  node_id    uuid NOT NULL REFERENCES node (id) ON DELETE CASCADE,
  token_id   text NOT NULL,
  expires_at timestamptz NOT NULL,
  PRIMARY KEY (node_id, token_id)
);
CREATE INDEX agent_token_expires ON agent_token (expires_at);

-- The addresses of a node's machine, as its agent last reported them.
CREATE TABLE reported_address (
  node_id   uuid NOT NULL REFERENCES node (id) ON DELETE CASCADE,
  address   inet NOT NULL,
  interface text NOT NULL,
  kind      text NOT NULL CHECK (kind IN ('lan', 'public', 'other')),
  PRIMARY KEY (node_id, address)
);

-- Which way a node's packets to a peer take, as its agent last reported it.
CREATE TABLE path (
  node_id    uuid NOT NULL REFERENCES node (id) ON DELETE CASCADE,
  peer_id    uuid NOT NULL REFERENCES node (id) ON DELETE CASCADE,
  way        text NOT NULL CHECK (way IN ('direct', 'gateway', 'none')),
  gateway_id uuid REFERENCES node (id) ON DELETE CASCADE,
  since      timestamptz NOT NULL,
  problem    text,                         -- why a direct connection that is defined is not in use
  seen_at    inet,                         -- the outside address the peer has, as this node sees it
  PRIMARY KEY (node_id, peer_id),
  CHECK ((way = 'gateway') = (gateway_id IS NOT NULL))
);

-- The direct connections that somebody defined: the caller dials the callee there. It gives no rights.
CREATE TABLE direct_connection (
  caller_id    uuid NOT NULL REFERENCES node (id) ON DELETE CASCADE,
  callee_id    uuid NOT NULL REFERENCES node (id) ON DELETE CASCADE,
  address      inet NOT NULL,
  port         integer CHECK (port BETWEEN 1 AND 65535), -- null: the one the callee reports
  was_reported boolean NOT NULL,           -- whether the callee reported the address when this was defined
  defined_by   text NOT NULL,
  defined_at   timestamptz NOT NULL,
  PRIMARY KEY (caller_id, callee_id),
  CHECK (caller_id <> callee_id)
);
CREATE UNIQUE INDEX direct_connection_pair ON direct_connection (least(caller_id, callee_id), greatest(caller_id, callee_id));

-- What a node's agent measured when it asked a peer at an address it reports, outside the tunnels.
CREATE TABLE test (
  node_id           uuid NOT NULL REFERENCES node (id) ON DELETE CASCADE,
  peer_id           uuid NOT NULL REFERENCES node (id) ON DELETE CASCADE,
  address           inet NOT NULL,
  port              integer NOT NULL CHECK (port BETWEEN 1 AND 65535),
  round_trip_micros integer CHECK (round_trip_micros > 0), -- null: no answer
  tested_at         timestamptz NOT NULL,
  PRIMARY KEY (node_id, peer_id, address)
);

-- Direct connections that a test showed to work. One is made only by accepting it.
CREATE TABLE suggestion (
  id                uuid PRIMARY KEY,
  caller_id         uuid NOT NULL REFERENCES node (id) ON DELETE CASCADE,
  callee_id         uuid NOT NULL REFERENCES node (id) ON DELETE CASCADE,
  address           inet NOT NULL,
  port              integer NOT NULL CHECK (port BETWEEN 1 AND 65535),
  round_trip_micros integer NOT NULL,
  tested_at         timestamptz NOT NULL,
  created_at        timestamptz NOT NULL,
  state             text NOT NULL DEFAULT 'open' CHECK (state IN ('open', 'accepted', 'dismissed')),
  decided_by        text,
  decided_at        timestamptz,
  settled           inet[] NOT NULL DEFAULT '{}', -- what both nodes reported at the decision: it holds for these addresses
  CHECK ((state = 'open') = (decided_at IS NULL) AND (state = 'open') = (decided_by IS NULL))
);
CREATE UNIQUE INDEX suggestion_open ON suggestion (least(caller_id, callee_id), greatest(caller_id, callee_id)) WHERE state = 'open';

-- When a suggestion of a pair at an address was announced last, for a day: a link that comes and goes is told
-- once. one_id is the lower id.
CREATE TABLE announcement (
  one_id       uuid NOT NULL REFERENCES node (id) ON DELETE CASCADE,
  other_id     uuid NOT NULL REFERENCES node (id) ON DELETE CASCADE,
  address      inet NOT NULL,
  announced_at timestamptz NOT NULL,
  PRIMARY KEY (one_id, other_id, address)
);
