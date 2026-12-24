# Contract of the `nodes` project: control service and agent

Version 2, 2026-12-24 (qits-5011). It replaces the version with a gateway and a door.
The control service's `docs/openapi.yml` holds the same operations. When the two differ, tell the
author of qits-5011: one of them is wrong.

**A gateway is a node with a recorded public address.** At first every pair of nodes goes through a gateway.
**Direct connections** between two nodes are defined by people and agents (section 8), and take their
traffic off the gateways. There can be several gateways, and none is special or
active. This is not the single gateway of version 1: a gateway is an ordinary node with its own key, and has
no identity of its own kind, no door and no fixed address.

**Not decided yet,** as it is being tested: how an agent notices that a direct connection does not work, or
works again, and which gateway it takes when there are several. The rule itself is in section 8.3.

## 1. Who talks to whom

| From | To | Address | Proof of who asks |
|---|---|---|---|
| joining machine | control service | `POST /join` | a join token |
| agent | control service | `/nodes/api/agent/...` | a token that the agent signs (section 4) |
| qits-dns | control service | `http://<env>-nodes-control:8080/nodes/api/names` | none |

- Every node runs the same agent, a gateway too. None has to exist for a node to join.
- The control service, a gateway and the platform host need not be the same machine, and none of them
  has to keep its address. The control service moves no packet.
- The agent gets the control service's URL with its join and stores it as a **name**. It resolves the
  name for each new connection and checks the certificate against it. This must work while the tunnel is
  down: neither the connection nor the DNS question may depend on the tunnel.
- `/join` and `/nodes/api/agent` are meant for the public host. Until qits-5016 they are reachable from the
  private network only.

| What | Value |
|---|---|
| Network | `100.97.0.0/24` |
| Node addresses | `100.97.0.1` to `100.97.0.254`, lowest free first. No address has a special meaning |
| MTU of the tunnel | `1380` |

## 2. Rules for every JSON document here

- UTF-8, `application/json`. Times are RFC 3339 in UTC. Addresses are literals without a zone or a
  prefix length. Keys are
  public keys: 44 characters, standard base64 of 32 bytes.
- **Unknown fields are ignored** by every reader. New fields come
  without a new `version`. **One exception, for safety:** an entry of `allowedPorts` with a field or a
  value that the agent does not know is skipped, so that port stays closed. A later field may narrow
  an entry (for example to some sources), and an old agent must not open more than was meant.
- **Unknown values:** an entry of `peers` with an unknown `role`, or of `endpoints` with an unknown
  `kind`, is skipped. In a request to the control service an unknown value is a `400`. The rest of the list is used.
- **`version`** is `1`. A reader that finds another number refuses the document and keeps its last
  one. It changes only when an old reader would do something wrong.
- A document that is not valid JSON, lacks a required field, or breaks a limit is refused as a whole,
  and the reader keeps its last one.
- An error is `{"code": "<word>", "message": "<text for people>"}`. Decide by status and `code`,
  never by `message`. An unknown `code` counts as its status alone. The `401` and
  `403` of the operations with roles have no body.
- No document holds a private key. A join token stands in two places only: the answer that makes it and
  the join request. Neither may be logged, by anybody.

## 3. The peer list

The answer to a join, and what each agent reads.

```json
{
  "version": 1,
  "revision": 42,
  "network": { "cidr": "100.97.0.0/24", "mtu": 1380 },
  "self": {
    "id": "0198c0de-0000-7000-8000-000000000002",
    "name": "ws-proof",
    "address": "100.97.0.3",
    "publicKey": "bm9kZS1rZXktb2Ytd3MtcHJvb2YtMDAwMDAwMDAwMDA=",
    "role": "node",
    "endpoints": [],
    "allowedPorts": [ { "protocol": "tcp", "port": 22 } ],
    "memoryLimitMb": 128
  },
  "peers": [
    {
      "id": "0198c0de-0000-7000-8000-000000000001",
      "name": "ubuntu-16gb-fsn1-1",
      "address": "100.97.0.1",
      "publicKey": "bm9kZS1rZXktb2YtcWl0cy1sYXB0b3AtMDAwMDAwMDA=",
      "role": "gateway",
      "endpoints": [
        { "kind": "public", "address": "203.0.113.7", "port": 27812,
          "host": "public.ubuntu-16gb-fsn1-1.nodes.example.org" }
      ],
      "revision": 40
    },
    {
      "id": "0198c0de-0000-7000-8000-000000000003",
      "name": "nas",
      "address": "100.97.0.2",
      "publicKey": "bm9kZS1rZXktb2YtbmFzLTAwMDAwMDAwMDAwMDAwMDA=",
      "role": "node",
      "endpoints": [],
      "direct": { "caller": "0198c0de-0000-7000-8000-000000000002", "address": "192.168.1.5", "port": 27812 },
      "revision": 42
    }
  ]
}
```

| Field | Type | Meaning and limits |
|---|---|---|
| `version` | integer | `1` |
| `revision` | integer, 0 to 2^53 - 1 | Changes with every change of the network. **Compare for equality only.** It rises, but after a restored database it can be lower |
| `network.cidr` | string | IPv4 network |
| `network.mtu` | integer, 1280 to 1500 | |
| `self` | object | The node that asks. An agent refuses a list whose `self.publicKey` is not its own |
| `self.id`, `peers[].id` | string, 1 to 64 characters | The UUID of the node's target in qits-system. It stays after a rename |
| `self.name`, `peers[].name` | string or null, at most 63 characters | A DNS label. `null` when the target's name is none, or is in use. For people and logs; nothing may depend on it |
| `self.address`, `peers[].address` | string | IPv4 address inside `network.cidr`. Unique in the list |
| `self.publicKey`, `peers[].publicKey` | string, 44 characters | WireGuard. Unique in the list |
| `self.role`, `peers[].role` | string | `gateway` or `node`. A gateway is a node with a recorded public address (section 6) |
| `self.endpoints`, `peers[].endpoints` | array, 0 to 8 | Where every node can dial it. Only a gateway has any: its public addresses. They have one port, and its agent listens on it. What an agent reports (section 4.5) is never here |
| `endpoints[].kind` | string | `public` |
| `endpoints[].address` | string | IPv4 or IPv6 literal |
| `endpoints[].port` | integer, 1 to 65535 | UDP |
| `endpoints[].host` | string, optional, at most 253 characters | A full name for the same endpoint. Used when `address` stopped answering |
| `self.allowedPorts` | array, 0 to 64 | What other nodes may open on this node. Empty: only ping and answers to own connections. Only in `self`: a node does not learn the ports of the others |
| `allowedPorts[].protocol` | string | `tcp` or `udp` |
| `allowedPorts[].port` | integer, 1 to 65535 | |
| `self.memoryLimitMb` | integer, 64 to 4096 | The memory in MiB that the node's agent may use, 128 unless an admin chose another. Only in `self`. The agent (qits-5013) sizes its packet buffers from it and has its service manager enforce it. A smaller value may cost throughput, never correctness. A change is a change of the list. An agent that does not know the field ignores it; one that finds it missing uses 128 |
| `peers` | array, 0 to 253 | Every other joined node, sorted by address |
| `peers[].direct` | object, optional | The direct connection that is defined with this peer (section 8). Without the field there is none |
| `direct.caller` | string | The id of the node that dials: `self.id` or the peer's |
| `direct.address` | string | IPv4 or IPv6 literal. Where the caller dials the other one |
| `direct.port` | integer, 1 to 65535 | UDP |
| `peers[].revision` | integer | The `revision` at which this entry last changed. Compare for equality only |

- **A list is always whole.** A peer that is missing is removed, also when `peers` is empty.
- The whole document is at most 1 MiB. A reader refuses a larger one.

## 4. The calls of an agent

### 4.1 The signed token

At its join the agent makes an Ed25519 key pair beside its WireGuard key and sends the public half as
`signingKey`. Both private keys stay on the machine. Every call then has this header, with a **new**
token:

    Nodes-Agent-Token: <JWT>

Not `Authorization`: the platform's own sign-in check reads that one, and refuses what is not from its idp.

| Part | Value |
|---|---|
| header `alg` | `EdDSA`, no other |
| `sub` | the node's id, `self.id`, in lower case |
| `aud` | `nodes-control.<domain>`. A name, not an address: it stays when the service moves |
| `iat`, `exp` | both required. `exp` is at most 120 s after `iat`; use 60 s |
| `jti` | 16 to 64 characters of `A-Z a-z 0-9 _ -`, random, new for each call |

- The clock of the node may be wrong by 60 s in either direction.
- **A token works once.** A call that is repeated needs a new one. Used ones are remembered until they
  expire, also over a restart of the control service.
- The key is the one of the node's last join. A node that is removed, or that another machine has joined
  as, is refused from the next call on, and a call that is waiting ends with that refusal.
- The whole token is at most 1024 characters. It is a secret while it is unused: neither side logs it.

| Status | Code | The agent |
|---|---|---|
| `401` | `agent-refused` | keeps its list and its tunnels, says in its status that it has to join again, asks again every 60 s |
| `401` | `clock-skew` | takes the difference to `serverTime` in the answer (RFC 3339) into account for its tokens, and tries again at once, one time |
| `401` | `token-replayed` | signs a new token |
| `429` | `rate-limited` | waits for the seconds in `Retry-After` |

`clock-skew` comes only when the signature is right, so `agent-refused` says nothing about a node to
others.

### 4.2 `GET /nodes/api/agent/peers`

The list of section 3. Two optional headers:

- `If-None-Match: <the ETag of the last answer>`. The `ETag` is a hash of the document.
- `Prefer: wait=<seconds>`, 0 to 50. With `If-None-Match`, the answer waits that long for a change. A
  larger number counts as 50. Without `If-None-Match` it answers at once.

| Status | Meaning | The agent |
|---|---|---|
| `200` | the list, with its `ETag` | checks it, stores it on disk, applies the differences without a restart |
| `304` | nothing changed, no body | nothing |
| `400` `invalid-request` | a header has the wrong form | |
| `401`, `429` | section 4.1 | |

The client's timeout is the wait plus 15 s. After an answer the next call may follow at once, except: after
a failure wait 5 s, doubling to 60 s; after a `304` that came earlier than asked for, wait 5 s. The control
service notes the call as the node's last contact.

### 4.3 When the control service is down

Down means no connection, a timeout, a `5xx`, or an answer that section 2 refuses. The agent keeps its
stored list for as long as it takes, also over a restart, and never drops a peer because of a failure. It
starts with its stored list, before it asks anybody.

### 4.4 Limits

| Calls | Limit |
|---|---|
| `POST /join`, all callers together | 5 a second, 20 at once |
| `/nodes/api/agent`, all callers together, before a signature is checked | 50 a second, 300 at once |
| each node | 1 a second, 10 at once |

### 4.5 `PUT /nodes/api/agent/report`

What the agent says of its machine and of its ways to the peers. It is whole each time and replaces the last
one. The body is at most 512 KiB.

```json
{
  "port": 27812,
  "wsl2Nat": false,
  "addresses": [
    { "address": "192.168.1.20", "interface": "enp3s0", "kind": "lan" },
    { "address": "2a01:4f8:c17:1::20", "interface": "enp3s0", "kind": "public" }
  ],
  "paths": [
    { "peer": "0198c0de-0000-7000-8000-000000000001", "way": "gateway",
      "gateway": "0198c0de-0000-7000-8000-000000000001", "since": "2026-12-24T09:00:00Z" },
    { "peer": "0198c0de-0000-7000-8000-000000000003", "way": "gateway",
      "gateway": "0198c0de-0000-7000-8000-000000000001", "since": "2026-12-24T10:30:00Z",
      "problem": "no answer from 192.168.1.5:27812" }
  ]
}
```

| Field | Type | Meaning and limits |
|---|---|---|
| `port` | integer, 1 to 65535 | The UDP port that the agent listens on. A gateway listens on its recorded port. Another node chooses one and keeps it over restarts |
| `wsl2Nat` | boolean | The machine is a WSL2 in its default mode. No other machine can reach its addresses, so it can only call out. They are reported all the same |
| `addresses` | array, 0 to 32 | Each address once. Leave out loopback, link-local, Docker's bridges, tunnels and this network. Loopback, link-local, multicast and this network are refused |
| `addresses[].address` | string | IPv4 or IPv6 literal |
| `addresses[].interface` | string, 1 to 64 printable characters | The name of the network interface |
| `addresses[].kind` | string | `lan`: private (RFC 1918, `fc00::/7`). `public`: as section 6 takes one, others are refused. `other`: any else, for example `100.64.0.0/10` |
| `paths` | array, 0 to 253 | One entry for each peer of the list. An entry to or through a node that is not in the network is ignored |
| `paths[].peer` | string | The peer's `id` |
| `paths[].way` | string | `direct`: by the defined direct connection, whoever called. `gateway`: through a gateway; also when that gateway is the peer or this node itself. `none`: they do not reach each other |
| `paths[].gateway` | string | The gateway's `id`. Required with way `gateway`, refused with another |
| `paths[].since` | string | Since when the packets go this way |
| `paths[].problem` | string, optional, 1 to 200 printable characters | Why the defined direct connection is not in use, for people. Left out when none is defined or it is in use. That the called side cannot dial back is **no** problem |

- **When:** after the start, after each join, on every change, and every 10 minutes without one. Changes
  within 5 s go together.
- A report alone changes no peer list, except that a new `port` moves the direct connections that dial it.
- A join and a removal forget the report. An old machine's addresses are not the new one's.

| Status | Meaning |
|---|---|
| `204` | taken over |
| `400` `invalid-request` | a field breaks its limits. The last report stays. The agent logs the message and does not repeat the same report |
| `401`, `429` | section 4.1 |

While the control service is down the agent keeps only the newest report, and sends it with the pauses of
section 4.2.

## 5. Joining: `POST /join`

Without a sign-in. The body is at most 4 KiB. No name: it is the target's.

```json
{ "token": "qits_node_8J2v...43 characters...",
  "publicKey": "bm9kZS1rZXktb2Ytd3MtcHJvb2YtMDAwMDAwMDAwMDA=",
  "signingKey": "ZWQyNTUxOS1rZXktb2Ytd3MtcHJvb2YtMDAwMDAwMDA=" }
```

| Field | Type | Limits |
|---|---|---|
| `token` | string | `qits_node_` and 43 characters of `A-Z a-z 0-9 _ -` |
| `publicKey` | string | 44 characters, the WireGuard public key |
| `signingKey` | string | 44 characters, the Ed25519 public key (section 4.1) |

| Status | Meaning | The token |
|---|---|---|
| `200` | the peer list of section 3 for this node | is used |
| `400` `invalid-request` | the body is no JSON object, or a key is none | unchanged |
| `403` `token-refused` | used, expired, unknown, replaced or malformed: always the same answer | - |
| `409` `key-in-use` | one of the keys belongs to another node: make new keys | unchanged |
| `429` `rate-limited` | try again after `Retry-After` | unchanged |
| `503` `unavailable` | the control service cannot work now, for example without its database: try again | unchanged |
| `503` `network-full` | no free address | unchanged |

- **The first node** joins an empty network like every other. Its `peers` is empty, and no gateway has
  to exist. It becomes a gateway when its public address is recorded, before or after the join.
- **One active node per target.** A join replaces both keys of an earlier one and keeps its address, name,
  allowed ports, public addresses, role and, unless the token names another, its memory limit. The machine
  with the old keys loses its tunnels.
- **A repeated join does no harm.** The same token with the same two keys gets the current list again,
  until the token expires or the node's keys change. So an agent whose answer was lost sends the same
  request again.

A token is made for one target by an admin: `POST /nodes/api/join-tokens`
`{"target": "<name or id>", "ttlMinutes": 60, "memoryLimitMb": 128}`. `ttlMinutes` is optional, 5 to 1440,
default 60. `memoryLimitMb` is optional, 64 to 4096: the node gets it when it joins with this token. Without
it the node keeps its value, which is 128 at first. An admin changes it later with
`PUT /nodes/api/nodes/<name or id>/memory-limit` `{"memoryLimitMb": 256}`. The answer has the token once.
A new token for the same target replaces the earlier one.

## 6. Public addresses: what makes a gateway

Recorded by an admin, never observed. `PUT /nodes/api/nodes/<name or id>/public-addresses` replaces the
node's whole list, 0 to 8 entries. A joined node with an entry is a gateway.

```json
{ "addresses": [ { "address": "203.0.113.7", "port": 27812 } ] }
```

| Field | Type | Limits |
|---|---|---|
| `address` | string | a public IPv4 or IPv6 literal, once in the list. Private, shared (`100.64.0.0/10`), loopback, link-local and multicast addresses are refused |
| `port` | integer | 1 to 65535, the UDP port that the node's agent listens on. The same in every entry |

- The entries are the node's `endpoints`. A change reaches the agents like every other.
- At most 46 nodes have public addresses (`409` `too-many-gateways`), because of the limit in section 7.
- **Only this makes a gateway.** An address of kind `public` that an agent reports does not.
- They can be recorded before the node joins. They stay when it is removed.
- They have no purpose and no protocol. The public ingress is reached at the same addresses by the name
  `public.<node>`, and its port is its own matter.

## 7. The name source

`GET /nodes/api/names?project=nodes`, in the format of `docs/name-sources.md` of
qits-deployments-goservice, without a credential, on the private network. The wrapper lists the deployer
first, so a deployed service wins over a node of the same name.

```json
{ "project": "nodes", "names": [
  { "name": "ubuntu-16gb-fsn1-1", "exposure": "private", "target": { "addresses": ["100.97.0.4"] } },
  { "name": "public.ubuntu-16gb-fsn1-1", "exposure": "public", "target": { "addresses": ["203.0.113.7"] } } ] }
```

- `<node>` when the node has joined and has a name. `public.<node>` when it has a name and a recorded
  public address, joined or not.
- The list is always whole and has at most 300 names, the limit of qits-dns.
- `400` `invalid-request`, `404` `unknown-project`, `503` `unavailable`, with the error format of
  section 2. After each of them qits-dns keeps the names it has, and so it does while the control service
  is down.
- qits-dns reads every 3 minutes. No event tells it earlier.

## 8. Direct connections

"Node A calls node B at address X." Defined through the page, the CLI or the API, never by the service alone.

### 8.1 The rules

- **One direction is enough.** Only one of the two has to be able to call the other. Once the connection is up,
  traffic flows both ways. Example: a WSL2 node calls a container on the NAS, which cannot call back. That the
  other direction fails is normal: no error, no warning, and the connection is up.
- **At most one for each pair.** Defining one in the other direction replaces it.
- **It gives no rights.** `allowedPorts` stay as they are.
- **The port** is the one that the called node reports, and moves with it, unless one was given: a container
  may publish another.
- When the called node stops reporting the address, the entry stays and is marked `no-longer-reported`. Nothing
  is deleted.
- It outlives a removal and a new join of either node, and goes with the node's target.

### 8.2 The API

| Call | Result |
|---|---|
| `GET /nodes/api/direct-connections` | all of them, oldest first |
| `PUT /nodes/api/direct-connections/<caller>/<callee>` `{"address": "192.168.1.5", "port": 27812}` | `200` with the connection. `port` is optional |
| `DELETE /nodes/api/direct-connections/<one>/<other>` | `204`, in either order. `404` `no-direct-connection` |
| `GET /nodes/api/nodes/<node>/paths` | which way the node's packets take to each peer, from section 4.5 |

Nodes are given by name or id. All of it is for `qits:admin`, `qits:admin-agent`, `qits:desk-admin`,
`qits:desk` and `qits:agent`. The last two may only use an address that the callee reports now, else `409`
`address-not-reported`. Any address that section 4.5 takes is open to the admin roles.

A connection has `caller` and `callee` (`id`, `target`), `address`, `port` (as given, or `null`), `dialledPort`
(in use; `null` while the callee has reported none, and then no peer list has the connection), `addressState`
(`reported`, `no-longer-reported`, or `free` for one that was not reported when it was defined), `definedBy` and
`definedAt`.

### 8.3 What the agents do

- Both ends get it as `direct` in their entry of the other. The caller dials `address` and `port`. The other
  one waits for the call and must not take it for a fault that it cannot dial back.
- **Falling back is the agent's rule:** while a defined direct connection does not work, the pair's packets go
  through a gateway, and as soon as it works they go direct again. Nobody is asked, and nothing is deleted.
- How an agent notices either is open, see the top.
