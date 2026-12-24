# Contract of the `nodes` project: control service, gateway, agent

Version 1, written with qits-5011, 2026-12-24, clarified for the gateway (qits-5012) the same day. Reasons: refinement of qits-4986 (D1 to D14).
The control service's `docs/openapi.yml` holds the same operations. When the two differ, tell the
author of qits-5011: one of them is wrong.

## 1. Who talks to whom

| From | To | Address | Proof of who asks |
|---|---|---|---|
| gateway | control service | `https://nodes.<domain>` | the gateway's own idp client, bearer |
| agent | gateway door | `http://100.97.0.1` (port 80), inside the tunnel only | the WireGuard key of the tunnel |
| gateway door, for an agent | control service | `https://nodes.<domain>/nodes/api/agent/...` | the gateway's bearer and `X-Qits-Node-Key` |
| joining machine | control service | `POST /join` | a join token |
| qits-dns | control service | `http://<env>-nodes-control:8080/nodes/api/names` | none |

Applications: `nodes-control` and `nodes-gateway` in the project `nodes`. Repositories:
`nodes-control-goservice` and `nodes-gateway-goservice`.

Fixed numbers:

| What | Value |
|---|---|
| Network | `100.97.0.0/24` |
| Gateway address | `100.97.0.1` |
| Node addresses | `100.97.0.2` to `100.97.0.254`, lowest free first |
| Gateway UDP port | `27812` |
| Reserved for the agents (qits-4987) | `27813/udp` |
| MTU of the tunnel | `1380` |
| Keepalive | the agent sends one every 25 s to the relay. The gateway sets none, except for saved peers at start until their first handshake |
| WireGuard AllowedIPs at the gateway | `<node address>/32` for each node, nothing else |
| WireGuard AllowedIPs at the agent for the relay | the whole network, `100.97.0.0/24` |

## 2. Rules for every JSON document here

- UTF-8, `application/json`. Times are RFC 3339 in UTC. Addresses are literals without a zone or a
  prefix length. Keys are WireGuard public keys: 44 characters, standard base64 of 32 bytes.
- **Unknown fields are ignored** by every reader: control service, gateway, agent. New fields come
  without a new `version`. **One exception, for safety:** an entry of `allowedPorts` with a field or a
  value that the agent does not know is skipped, so that port stays closed. A later field may narrow
  an entry (for example to some sources), and an old agent must not open more than was meant.
- **Unknown values:** an entry of `peers` with an unknown `role`, or of `endpoints` with an unknown
  `kind`, is skipped. The rest of the list is used.
- **`version`** is `1`. A reader that finds another number refuses the document and keeps its last
  one. It changes only when an old reader would do something wrong.
- A document that is not valid JSON, lacks a required field, or breaks a limit is refused as a whole,
  and the reader keeps its last one.
- An error is `{"code": "<word>", "message": "<text for people>"}`. Decide by status and `code`,
  never by `message`. An unknown `code` counts as its status alone. A `401`, and a `403` for a missing
  role, can have no body.
- No document holds a private key. A join token stands in two places only: the answer that makes it and
  the join request. Neither may be logged, by anybody.

## 3. The peer list

The same document for the gateway, for each agent, and as the answer to a join.

```json
{
  "version": 1,
  "revision": 42,
  "network": { "cidr": "100.97.0.0/24", "relayAddress": "100.97.0.1", "mtu": 1380 },
  "self": {
    "id": "0198c0de-0000-7000-8000-000000000002",
    "name": "ws-proof",
    "address": "100.97.0.3",
    "publicKey": "bm9kZS1rZXktb2Ytd3MtcHJvb2YtMDAwMDAwMDAwMDA=",
    "allowedPorts": [ { "protocol": "tcp", "port": 22 } ],
    "memoryLimitMb": 128
  },
  "peers": [
    {
      "id": "relay",
      "name": null,
      "address": "100.97.0.1",
      "publicKey": "Z2F0ZXdheS1rZXktMDAwMDAwMDAwMDAwMDAwMDAwMDA=",
      "role": "relay",
      "endpoints": [
        { "kind": "public", "address": "203.0.113.7", "port": 27812,
          "host": "public.ubuntu-16gb-fsn1-1.nodes.example.org" }
      ],
      "revision": 12
    },
    {
      "id": "0198c0de-0000-7000-8000-000000000001",
      "name": "qits-laptop",
      "address": "100.97.0.2",
      "publicKey": "bm9kZS1rZXktb2YtcWl0cy1sYXB0b3AtMDAwMDAwMDA=",
      "role": "node",
      "endpoints": [],
      "revision": 40
    }
  ]
}
```

| Field | Type | Meaning and limits |
|---|---|---|
| `version` | integer | `1` |
| `revision` | integer, 0 to 2^53 - 1 | Changes with every change of the network. **Compare for equality only.** It rises, but after a restored database it can be lower |
| `network.cidr` | string | IPv4 network |
| `network.relayAddress` | string | IPv4 address of the gateway in it |
| `network.mtu` | integer, 1280 to 1500 | |
| `self` | object or null | The node that asks. `null` in the gateway's list. An agent refuses a list whose `self` is null or whose `self.publicKey` is not its own |
| `self.id`, `peers[].id` | string, 1 to 64 characters | A node's id is the UUID of its target in qits-system, and stays after a rename. The relay's is `relay` |
| `self.name`, `peers[].name` | string or null, at most 63 characters | A DNS label. `null` for the relay and for a node whose target's name is none, or is in use. For people and logs; nothing may depend on it |
| `self.address`, `peers[].address` | string | IPv4 address inside `network.cidr`. Unique in the list |
| `self.publicKey`, `peers[].publicKey` | string, 44 characters | Unique in the list |
| `self.allowedPorts` | array, 0 to 64 | What other nodes may open on this node. Empty: only ping and answers to own connections. Only in `self`: a node does not learn the ports of the others |
| `allowedPorts[].protocol` | string | `tcp` or `udp` |
| `allowedPorts[].port` | integer, 1 to 65535 | |
| `self.memoryLimitMb` | integer, 64 to 4096 | The memory in MiB that the node's agent may use, 128 unless an admin chose another. Only in `self`. The agent (qits-5013) sizes its packet buffers from it and has its service manager enforce it. A smaller value may cost throughput, never correctness. A change is a change of the list. An agent that does not know the field ignores it; one that finds it missing uses 128 |
| `peers` | array, 0 to 254 | Sorted by address. Each joined node, without the one that asks. An agent's list also has the relay, first |
| `peers[].role` | string | `relay` or `node` |
| `peers[].endpoints` | array, 0 to 8 | Where the peer can be dialled, best first. In qits-4986 only the relay has any. **An agent never dials a node that has none**: it reaches it through the relay |
| `endpoints[].kind` | string | `public` or `lan`. `lan` comes with qits-4987 |
| `endpoints[].address` | string | IPv4 or IPv6 literal |
| `endpoints[].port` | integer, 1 to 65535 | UDP |
| `endpoints[].host` | string, optional, at most 253 characters | A full name for the same endpoint. The agent uses it only when `address` stopped answering |
| `peers[].revision` | integer | The `revision` at which this entry last changed. Compare for equality only |

- **A list is always whole.** A peer that is missing is removed, also when `peers` is empty.
- The whole document is at most 1 MiB. A reader refuses a larger one.
- Endpoints of a node (qits-4987): the agent will report its own ones through the door
  (`PUT /agent/endpoints`, not built yet), and they appear in its entry above with `kind` `lan`. The
  gateway needs no change for that, and must not use the endpoints of nodes itself: it answers where
  the last valid packet of a node came from, as WireGuard does.

### How it is read, and how a change arrives

`GET` with two optional headers. Both work the same at the control service and at the door:

- `If-None-Match: <the ETag of the last answer>`. The `ETag` is a hash of the document.
- `Prefer: wait=<seconds>`, 0 to 50. With `If-None-Match`, the answer waits that long for a change. A
  larger number counts as 50. Without `If-None-Match` it answers at once.

| Status | Meaning |
|---|---|
| `200` | the list, with its `ETag` |
| `304` | nothing changed, no body |
| `400` `invalid-request` | a header has the wrong form |
| `404` `unknown-node` | only for an agent: the control service has no joined node with this key |

Client timeout: the wait plus 15 s. After any answer the next call may follow at once, except: after a
failure wait 5 s, doubling to 60 s; after a `304` that came earlier than asked for, wait 5 s.

## 4. Gateway and control service

Every call has `Authorization: Bearer <token>` of the gateway's own idp client (client credentials,
audience `qits-platform`; `resources: idp:client`). The control service takes these operations **only**
from the subject `<env>-nodes-gateway` with the roles `qits:system` and `clients/<env>-nodes-gateway`
and without an `act` claim: another service, an admin and an agent get `403` `not-the-gateway`. The
bearer goes to exactly `https://nodes.<domain>`, never after a redirect.

### 4.1 The gateway's key: `GET` and `PUT /nodes/api/gateway/identity`

`PUT` with `{"publicKey": "<44 characters>"}`, at every start and every 5 minutes. The body is at most
4 KiB.

| Status | Meaning |
|---|---|
| `200` | `{"publicKey": "...", "reportedAt": "2026-12-24T10:00:00Z"}`: stored, or the same as before |
| `400` `invalid-request` | no public key |
| `409` `another-key` | another key is stored. Every agent knows that one, so the gateway must not start with a new key |
| `409` `key-in-use` | the key belongs to a node. The gateway treats it like `another-key` |

On a `409` the gateway stops only if its key was never accepted before. Otherwise it logs an error and
keeps running, so that a fault in the control service's database cuts no working tunnel.

`GET` answers `200` with the same body, or `404` `unknown-gateway` when none is stored.

A gateway without a key in its state asks `GET` first:

- `404` with exactly the code `unknown-gateway`: the first start. It makes a key.
- `200`: its state is lost. It refuses to start and names the stored public key. An admin either
  restores the state, or deletes the stored key (`DELETE /nodes/api/gateway/identity`); then every node
  has to join again.
- anything else: it asks again and makes no key.

The gateway's UDP endpoint is **not** reported. It is the recorded public address with the purpose
`relay` (section 7).

### 4.2 The gateway's peers: `GET /nodes/api/gateway/peers`

The peer list of section 3 with `self: null` and without the relay. The gateway long-polls it, and
applies each difference to one peer, so that no other tunnel notices. It stores the last list with the
last known endpoints of the peers.

`network` states what the control service gives the agents. A gateway whose own setting differs logs an
error and keeps its setting.

### 4.3 When the control service is down

Down means: no connection, a timeout, a `5xx`, a `401`, a `403`, or an answer that section 2 refuses.

- The gateway keeps its stored list for as long as it takes, also over a restart. It never drops a peer
  because of a failure.
- It is ready with a stored list. With none, on its first start, it is ready with an empty one.
- The door answers from its store (section 5).

When the gateway is down, the control service does not notice and needs nothing from it.

## 5. The door for agents on `100.97.0.1`

HTTP/1.1 on port 80, only on the tunnel's own network stack, never on a port of the container. No TLS:
WireGuard encrypts it. The door knows no operation; it passes on.

    <method> http://100.97.0.1/agent/<rest>[?query]
      -> <method> https://nodes.<domain>/nodes/api/agent/<rest>[?query]

**Which node asks.** The source address of the connection belongs to exactly one key, which WireGuard
has checked. The gateway sends that key as `X-Qits-Node-Key: <public key>`. It takes it from the peer
that its device has for the source address, never from the request. This header is the only statement
about the node, and the control service trusts it only from the gateway's bearer.

**What is passed on.** This matters because the call carries the gateway's own bearer:

- `<rest>` must match `[a-z0-9][a-z0-9-]*(/[a-z0-9][a-z0-9-]*)*` as it was sent, undecoded. Anything
  else, such as `%`, `..`, `//` or a `/` at the end, is `404` at the door. So an agent cannot leave
  `/nodes/api/agent/`.
- A query is at most 256 characters of `[A-Za-z0-9._~=&-]`; otherwise the door answers `400`
  `invalid-request`.
- Methods `GET`, `PUT`, `POST`, `DELETE`; others `405`. Body at most 64 KiB, else `413`.
- Request headers passed on: `Accept`, `Content-Type`, `If-None-Match`, `Prefer`. **Every other header
  of the agent is dropped**, `Authorization` and every `X-Qits-*` among them.
- Status, body (at most 1 MiB) and these headers come back: `Content-Type`, `ETag`, `Retry-After`,
  `Cache-Control`. Redirects are not followed; a `3xx` other than `304` counts as down,
  and so does a `200` whose body is no JSON. Neither is stored.
- Limits per node: 4 calls at a time, else `429`.

**What it stores.** The last `200` of each `GET`, with its body bytes, its `ETag` and its time, on disk,
per **key and path with query**. At most 16 answers per key. When a key leaves the gateway's list, its
answers are deleted.

**When the control service is down** (as in 4.3), for a `GET`:

| Stored? | The door answers |
|---|---|
| yes, and `If-None-Match` equals the stored `ETag` | `304`, after the wait that `Prefer` asks for, or as soon as the control service is back |
| yes | `200` with the stored bytes and `ETag` |
| no | `503` `control-unavailable`, `Retry-After: 10` |

An answer from the store has the header `X-Nodes-Stored: <time of the stored answer>`. Another method
gets the `503`. A `304`, `400`, `404`, `409` or `413` of the control service is an answer, not a failure:
it is passed on and changes nothing in the store.

### 5.1 The one operation today: `GET /agent/peers`

The peer list of section 3 for the node that asks. The control service notes the time as the node's last
contact, so an agent asks at least once a minute, which the long poll does by itself.

| The agent gets | It does |
|---|---|
| `200` | checks the list (sections 2 and 3), stores it on disk, applies the differences without a restart |
| `304` | nothing |
| `404` `unknown-node` | keeps its list, says in its status that it has to join again, asks again every 60 s |
| anything else, or nothing | keeps its list, asks again as in section 3 |

An agent starts with its stored list, before it asks anybody.

## 6. Joining: `POST /join`

On the control service's own host, without a sign-in. It is reachable from the private network only
until qits-5016 declares it public; its path on the public host will be the same.

```json
{ "token": "qits_node_8J2v...43 characters...", "publicKey": "bm9kZS1rZXktb2Ytd3MtcHJvb2YtMDAwMDAwMDAwMDA=" }
```

| Field | Type | Limits |
|---|---|---|
| `token` | string | `qits_node_` and 43 characters of `A-Z a-z 0-9 _ -` |
| `publicKey` | string | 44 characters. The private key never leaves the machine |

No name: it is the target's. The body is at most 4 KiB.

| Status | Meaning | The token |
|---|---|---|
| `200` | the peer list of section 3 for this node, with `self` and the relay | is used |
| `400` `invalid-request` | the body is no JSON object, or `publicKey` is no key | unchanged |
| `403` `token-refused` | used, expired, unknown, replaced or malformed: always the same answer | - |
| `409` `key-in-use` | the key belongs to another node or to the gateway: make a new key | unchanged |
| `503` `not-ready` | the gateway has not reported its key, or its public address is not recorded | unchanged |
| `503` `unavailable` | the control service cannot work now, for example without its database: try again | unchanged |
| `503` `network-full` | no free address | unchanged |

- **One active node per target.** A join replaces the key of an earlier one and keeps its address, name,
  allowed ports, public addresses and, unless the token names another, its memory limit. The machine with the old key loses its tunnel.
- **A repeated join does no harm.** The same token with the same key gets the current list again, until the
  token expires or the node's key changes. So an agent whose answer was lost sends the same request again.
- The gateway knows the new key a moment later (its long poll). The agent repeats its handshake until
  then; WireGuard does that by itself every 5 s.

A token is made for one target by an admin: `POST /nodes/api/join-tokens`
`{"target": "<name or id>", "ttlMinutes": 60, "memoryLimitMb": 128}`. `ttlMinutes` is optional, 5 to 1440,
default 60. `memoryLimitMb` is optional, 64 to 4096: the node gets it when it joins with this token. Without
it the node keeps its value, which is 128 at first. An admin changes it later with
`PUT /nodes/api/nodes/<name or id>/memory-limit` `{"memoryLimitMb": 256}`. The answer has the token once. A new token
for the same target replaces the earlier one.

## 7. Public addresses

Recorded by an admin, never observed. `PUT /nodes/api/nodes/<name or id>/public-addresses` replaces the
node's whole list, 0 to 8 entries:

```json
{ "addresses": [ { "address": "203.0.113.7", "protocol": "udp", "port": 27812, "purpose": "relay" } ] }
```

| Field | Type | Limits |
|---|---|---|
| `address` | string | a public IPv4 or IPv6 literal. Private, shared (`100.64.0.0/10`), loopback, link-local and multicast addresses are refused |
| `protocol` | string | `tcp` or `udp` |
| `port` | integer | 1 to 65535 |
| `purpose` | string | `relay`: the UDP endpoint of the gateway, on at most one node. `ingress`: the public ingress on this node |

- They can be recorded before the node joins. The platform host joins last, but the others need the
  relay's address first.
- The `relay` entries become the `endpoints` of the relay in every agent's list. A change reaches the
  agents like every other change; an agent that lost the relay uses `host`.
- An old agent needs nothing when a purpose is added.

## 8. The name source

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
