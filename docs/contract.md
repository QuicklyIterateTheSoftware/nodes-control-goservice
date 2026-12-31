# Contract of the `nodes` project: control service and agent

Version 2, 2026-12-26 (qits-5011, nodes-13, nodes-14). It replaces the version with a gateway and a door. New since 2026-12-24:
sections 14 and 15, the containers, sections 16 and 17, the swarm services, gateways that nobody has to record (section 6), and since
2026-12-27 section 18, the subnets and the switch of a node to a swarm (nodes-12), and section 20, what the agent cleans up (nodes-16).
Since 2026-12-28 section 21, the devices of people (nodes-45), and section 23, the mirror of a node (nodes-18).
The control service's `docs/openapi.yml` holds the same operations. When the two differ, tell the
author of qits-5011: one of them is wrong.

**A gateway is a node that the others can dial from the internet:** it reports a public IPv4 address, or an admin has recorded
an address for it (section 6). At first every pair of nodes goes through a gateway.
**Direct connections** between two nodes are defined by people and agents (section 8), and take their
traffic off the gateways. The service tests which would work and suggests them (section 9). There can be
several gateways, and none is special or active. This is not the single gateway of version 1: a gateway is an
ordinary node with its own key, and has no identity of its own kind, no door and no fixed address.

How the agents build and choose the paths between them is in section 10. The control service has no part in it.

## 1. Who talks to whom

| From | To | Address | Proof of who asks |
|---|---|---|---|
| joining machine | control service | `POST /join` | a join token |
| new machine | control service | `GET /join/sh/<sha256>` (and `GET /join/sh`), the script that joins it, and `GET /join/nodes-agent/<version>/<platform>` (and `GET /join/nodes-agent/<platform>`), the agent that the script downloads (`linux-amd64`, `linux-arm64`) | nothing in the private network. At the public address of section 1 the public ingress asks for the download key of a join token (section 5) |
| agent | control service | `/nodes/api/agent/...` | a token that the agent signs (section 4) |
| second process of the agent, which has the containers and the swarm services | control service | `/nodes/api/agent/containers...`, `/nodes/api/agent/container-usage`, `/nodes/api/agent/container-logs/...` (section 15), `/nodes/api/agent/service-comparisons/...` and `/nodes/api/agent/services/...` (section 17) | the same |
| consumer of containers, for example qits-workspaces | control service | `/nodes/api/containers...` and `/nodes/api/orphans...` (section 14) | a token with one of the platform's roles |
| consumer of swarm services, for example qits-deployments | control service | `/nodes/api/services...`, `/nodes/api/swarms...` (section 16) and `/nodes/api/orphans...` | a token with one of the platform's roles |
| person, or a service for them, for example qits-idp | control service | `/nodes/api/devices...`, and `GET /nodes/api/device-entrance` (section 21) | a person's token, whatever its roles; or one with an admin role |
| qits-dns | control service | `http://<env>-nodes-control:8080/nodes/api/names` | none |
| qits-maintenance | control service | `GET /nodes/api/pins`: the agent versions in use, in the form of `GET /system/api/pins` of qits-system | a token with one of the platform's roles |
| a service that uses the mirror of a node, or cleans up the registry | control service | `GET /nodes/api/mirrors`, `GET /nodes/api/nodes/<node>/mirror` and `GET /nodes/api/pins/images` (section 23) | a token with one of the platform's roles |
| runner of qits-system on a node | control service | `POST /nodes/api/nodes/<own target's id>/agent-update` (section 12), and the download above | its token of the platform, with the role `qits:target-runner` |

- Every node runs the same agent, a gateway too. None has to exist for a node to join.
- The agent has two processes. The first one makes the network and is what sections 3 to 13 mean by "the agent". The second
  one, `nodes-agent docker`, runs containers with the machine's Docker, and on the acting manager of a swarm its services. The first does not need the second.
- The control service, a gateway and the platform host need not be the same machine, and none of them
  has to keep its address. The control service moves no packet.
- The agent stores the control service's URL as a **name**, `https://nodes.<domain>`. It resolves the
  name for each new connection and checks the certificate against it. Neither the DNS question nor the first try may
  depend on the tunnels of this network: only when that fails does the agent go through another node (section 13).
  **They may use a shared network** (section 19): its routes and the tunnels start from what is on the machine's disk, and never ask the service.
- **`POST /join` is public too**, at `https://nodes.public.<domain>`, through the public ingress, and so are
  `GET /join/sh`, `GET /join/sh/<sha256>`, `GET /join/nodes-agent/<platform>` and `GET /join/nodes-agent/<version>/<platform>`,
  but only with a download key (section 5), which the ingress checks
  and takes off. Nothing else is there, everything else is a `404`. **They are open only while an invitation with `outside`
  is** (section 5), or 15 minutes after its token was used. At other times the ingress answers `401`, `404` or `503`, and nothing
  reaches the control service. A machine that joined there stores `https://nodes.<domain>`. A join goes only to the
  address that it was started with.

| What | Value |
|---|---|
| Network | `100.97.0.0/24` |
| Node addresses | `100.97.0.1` to `100.97.0.254`, lowest free first. No address has a special meaning |
| MTU of the tunnel | `1280` for all nodes. Section 10.2 has the sizes |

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
- An error is `{"code": "<word>", "message": "<text for people>"}`. Two codes have a field more: `clock-skew` (`serverTime`) and `subnet-conflict` (`conflicts`, section 18.4). Decide by status and `code`,
  never by `message`. An unknown `code` counts as its status alone. The `401` and
  `403` of the operations with roles come from the platform's sign-in check: decide by the status alone. **One exception:** the request
  for a container has a `403` of its own too, with the code `directory-refused` (section 14.1). The one of the sign-in check has another body.
  So have the calls about devices: `people-only`, `owner-refused` and `other-device` (section 21.2).
- No document holds a private key. A join token stands in two places only: the answer that makes it and
  the join request. Neither may be logged, by anybody.
- The secrets of a container stand readable in one place only: the request for it (section 14.6). Nobody may log that either.

## 3. The peer list

The answer to a join, and what each agent reads.

```json
{
  "version": 1,
  "revision": 42,
  "network": { "cidr": "100.97.0.0/24", "mtu": 1280 },
  "self": {
    "id": "0198c0de-0000-7000-8000-000000000002",
    "name": "node-c",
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
      "name": "node-d",
      "address": "100.97.0.1",
      "publicKey": "bm9kZS1rZXktb2YtcWl0cy1sYXB0b3AtMDAwMDAwMDA=",
      "role": "gateway",
      "endpoints": [
        { "kind": "public", "address": "203.0.113.7", "port": 27812,
          "host": "public.node-d.nodes.example.org" }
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
    },
    {
      "id": "0198c0de-0000-7000-8000-000000000004",
      "name": "box",
      "address": "100.97.0.4",
      "publicKey": "bm9kZS1rZXktb2YtYm94LTAwMDAwMDAwMDAwMDAwMDA=",
      "role": "node",
      "endpoints": [],
      "test": { "addresses": ["192.168.1.6"], "port": 27812 },
      "revision": 41
    }
  ]
}
```

| Field | Type | Meaning and limits |
|---|---|---|
| `version` | integer | `1` |
| `revision` | integer, 0 to 2^53 - 1 | Changes with every change of the network. **Compare for equality only.** It rises, but after a restored database it can be lower |
| `network.cidr` | string | IPv4 network, always a `/24`: agents derive addresses from the last number of a node's address (section 10.2) |
| `network.mtu` | integer, 1280 to 1500 | Always 1280 today. Agents use the smaller of this and 1280 |
| `self` | object | The node that asks. An agent refuses a list whose `self.publicKey` is not its own |
| `self.id`, `peers[].id` | string, 1 to 64 characters | The UUID of the node. It stays after a rename. For a node that came with a target of qits-system it is the target's |
| `self.name`, `peers[].name` | string or null, at most 63 characters | A DNS label. `null` when the name that its target gave it is none, or is in use. For people and logs; nothing may depend on it |
| `self.address`, `peers[].address` | string | IPv4 address inside `network.cidr`. Unique in the list |
| `self.publicKey`, `peers[].publicKey` | string, 44 characters | WireGuard. Unique in the list |
| `self.role`, `peers[].role` | string | `gateway` or `node`. Section 6 says what makes a gateway |
| `self.endpoints`, `peers[].endpoints` | array, 0 to 8 | Where every node can dial it. Only a gateway has any: its public addresses, recorded or detected (section 6). They have one port, and its agent listens on it. No other address that an agent reports (section 4.5) is here |
| `endpoints[].kind` | string | `public` |
| `endpoints[].address` | string | IPv4 or IPv6 literal |
| `endpoints[].port` | integer, 1 to 65535 | UDP |
| `endpoints[].host` | string, optional, at most 253 characters | A full name for the same endpoint. Used when `address` stopped answering |
| `self.allowedPorts` | array, 0 to 64 | What other nodes may open on this node. Empty: only ping, answers to own connections, and the agent's own port of section 13. Only in `self`: a node does not learn the ports of the others |
| `allowedPorts[].protocol` | string | `tcp` or `udp` |
| `allowedPorts[].port` | integer, 1 to 65535 | |
| `self.memoryLimitMb` | integer, 64 to 4096 | The memory in MiB that the node's agent may use, 128 unless an admin chose another. Only in `self`. The agent (qits-5013) sizes its packet buffers from it and has its service manager enforce it. A smaller value may cost throughput, never correctness. A change is a change of the list. An agent that does not know the field ignores it; one that finds it missing uses 128 |
| `self.proxy` | boolean, optional | The agent is to serve the proxy for the programs of its machine (section 22). Left out: it is not |
| `self.shares`, `self.uses`, `peers[].shares` | array, optional | Shared networks, section 19.3 |
| `peers` | array, 0 to 253 | Every other joined node, sorted by address |
| `peers[].direct` | object, optional | The direct connection that is defined with this peer (section 8). Without the field there is none |
| `direct.caller` | string | The id of the node that dials: `self.id` or the peer's |
| `direct.address` | string | IPv4 or IPv6 literal. Where the caller dials the other one |
| `direct.port` | integer, 1 to 65535 | UDP |
| `peers[].test` | object, optional | Ask this peer whether it answers (section 9.2). Without the field nothing is to be tested. Never together with `direct` |
| `test.addresses` | array, 1 to 8 | IPv4 or IPv6 literals, all of them reported by the peer |
| `test.port` | integer, 1 to 65535 | UDP, the port that the peer reports |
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

**A refused agent keeps its tunnels.** The refusal can come from a database that was restored to a time before
the join, and that must not stop a network that works. It takes nothing from a removal: every other node drops
the removed one from its own list, so nobody answers it any more.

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
| `304` | nothing changed, no body. The `ETag` is the one asked with | nothing. With another `ETag` than its own it takes the answer for none: somebody between has changed the question |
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
| `POST /join`, all calls together that are refused as `token-refused` | 5 a second, 20 at once. Beyond it they get `429`. A join with a good token is not counted, so strangers cannot keep a machine from joining |
| `GET /join/nodes-agent/<platform>` (private address only), all callers together | 1 a second, 10 at once |
| `POST /join` at the public address, everything of one client | the ingress's own: 50 a second, 100 at once, and 4 that run at the same time, of 16 of all clients. A body up to 8 KiB has to arrive within 10 s (`408`), and takes none of these places before. Beyond it `429` or `503`, without a `code` |
| `/nodes/api/agent`, each node: all calls with its signature, also those refused as `clock-skew` or `token-replayed`. Without those of the next row | 1 a second, 10 at once |
| `/nodes/api/agent/containers...`, `/nodes/api/agent/container-usage`, `/nodes/api/agent/container-logs/...` and `/nodes/api/agent/service-comparisons/...`, each node, counted in the same way | 20 a second, 60 at once: each change of a container is up to three of them, and is told at once (section 15.2). So neither process of a node takes calls from the other |
| `/nodes/api/agent`, all calls together that are refused as `agent-refused` | 50 a second, 300 at once. Beyond it they get `429`. Calls with a good signature are not counted here, so strangers cannot hide from an agent what is wrong with its token |

### 4.5 `PUT /nodes/api/agent/report`

What the agent says of its machine and of its ways to the peers. It is whole each time and replaces the last
one. The body is at most 512 KiB.

```json
{
  "agentVersion": "2026.1224.93000",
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
  ],
  "tests": [
    { "peer": "0198c0de-0000-7000-8000-000000000004", "address": "192.168.1.6", "port": 27812,
      "roundTripMicros": 850, "testedAt": "2026-12-24T10:00:00Z" }
  ]
}
```

| Field | Type | Meaning and limits |
|---|---|---|
| `agentVersion` | string, 3 to 16 characters | The agent's own version: that of its release, `<year>.<month and day>.<time>` without leading zeros, or `dev` for a developer's build. Anything else is refused. The control service lists the versions in use at `GET /nodes/api/pins`, so that it is tested against the pacts of each |
| `port` | integer, 1 to 65535 | The UDP port that the agent listens on. A gateway listens on the port of its `endpoints`: the recorded one, or for a detected gateway the one that it reports itself. Another node chooses one and keeps it over restarts |
| `wsl2Nat` | boolean | The machine is a WSL2 in its default mode. No other machine can reach its addresses, so it can only call out. They are reported all the same |
| `addresses` | array, 0 to 32 | Each address once. Leave out loopback, link-local, Docker's bridges, tunnels, this network, and IPv6 addresses that change by themselves (privacy extensions): each new one makes new tests. Loopback, link-local, multicast and this network are refused |
| `addresses[].address` | string | IPv4 or IPv6 literal |
| `addresses[].interface` | string, 1 to 64 printable characters | The name of the network interface |
| `addresses[].kind` | string | `lan`: private (RFC 1918, `fc00::/7`). `public`: as section 6 takes one, others are refused. `other`: any else, for example `100.64.0.0/10` |
| `paths` | array, 0 to 253 | One entry for each peer of the list. An entry to or through a node that is not in the network is ignored |
| `paths[].peer` | string | The peer's `id` |
| `paths[].way` | string | `direct`: by the defined direct connection, whoever called. `gateway`: through a gateway; also when that gateway is the peer or this node itself. `none`: they do not reach each other |
| `paths[].gateway` | string | The gateway's `id`. Required with way `gateway`, refused with another |
| `paths[].since` | string | Since when the packets go this way. Its year is 2000 to 2100, in UTC |
| `paths[].problem` | string, optional, 1 to 200 printable characters | What is wrong with the way, for people: why the defined direct connection is not in use, or that the way loses large packets (section 10.4). Left out otherwise. That the called side cannot dial back is **no** problem |
| `paths[].seenAt` | string, optional | From a gateway: the address that the peer's packets come from, without the port. Only of a peer that calls it at its public address; left out for a direct connection and for a path through another gateway. Used only from a gateway, and only when it is a public address |
| `tests` | array, 0 to 2048, optional | The last result of every test that the list asks for (section 9.2), each peer and address once. Without the field it is empty. A result that was not asked for is ignored |
| `shares`, `uses` | arrays, optional | How shared networks do, section 19.4 |
| `proxy` | object, optional | `{"problem": null}` while the proxy of section 22 serves, else why it does not. Left out while that is off |
| `tests[].peer`, `.address`, `.port` | | As in the peer list |
| `tests[].roundTripMicros` | integer, 1 to 2^31 - 1, optional | How long the answer took. **Left out when none came,** which is no error |
| `tests[].testedAt` | string | When. Its year is 2000 to 2100, in UTC, and it is at most 60 s ahead of the control service's clock. After a correction of its clock (`clock-skew`) the agent sets later times to the present |

- **A clock before 2000** has not been set yet: the agent sends the present, as it knows it from `serverTime`, in place
  of a `since` or `testedAt` before 2000.
- **When:** after the start, after each join, on every change, and every 10 minutes without one. Changes
  within 5 s go together.
- A report changes the peer lists only where it changes a `direct`, a `test`, or the public addresses of a detected gateway (section 6).
- A join and a removal forget the report. An old machine's addresses are not the new one's.

| Status | Meaning |
|---|---|
| `204` | taken over |
| `400` `invalid-request` | a field breaks its limits. The last report stays. The agent logs the message and does not repeat the same report |
| `401`, `429` | section 4.1 |

While the control service is down the agent keeps only the newest report, and sends it with the pauses of
section 4.2.

### 4.6 `PUT /nodes/api/agent/resources`

What the agent measures of its machine, from Linux itself (nodes-8). It needs neither Docker nor the control service,
and goes on while the service is down. Only the current values are kept, in memory; each call has all of them and
replaces the last ones.

```json
{
  "memory": { "totalBytes": 16694411264, "availableBytes": 11251363840, "usedBytes": 5443047424 },
  "cpu": { "cores": 4, "busyPercent": 12.5 },
  "load": {
    "seconds": 30,
    "average": { "oneMinute": 3.42, "cpus": 4, "of": "machine" },
    "busy": { "percent": 14.1, "cpus": 4, "of": "machine" },
    "waiting": { "cpuPercent": 2.3, "ioPercent": 41.7, "allIoPercent": 28.9, "of": "machine" }
  },
  "fileSystems": [
    { "mountPoint": "/", "sizeBytes": 250375106560, "usedBytes": 98784247808, "availableBytes": 138826170368 },
    { "mountPoint": "/boot/efi", "sizeBytes": 535805952, "usedBytes": 6418432, "availableBytes": 529387520 }
  ],
  "unmeasurableMountPoints": ["/home"]
}
```

| Field | Type | Meaning and limits |
|---|---|---|
| `memory.totalBytes` | integer, 0 or more | `MemTotal` of `/proc/meminfo` |
| `memory.availableBytes` | integer, 0 or more | `MemAvailable` (`MemFree` on a kernel before 3.14) |
| `memory.usedBytes` | integer, 0 or more | total less available |
| `cpu.cores` | integer, 1 or more | The `cpuN` lines of `/proc/stat`: what `nproc` shows without limits |
| `cpu.busyPercent` | number 0 to 100, or `null` | 100 × (Δtotal − Δidle − Δiowait) / Δtotal of the `cpu` line between the last two samples, about 5 s apart, with one decimal. `null` until there are two |
| `load` | object, `null` or left out | How much the machine has to do (nodes-71), below. An agent of before leaves it out |
| `fileSystems` | array, 0 to 64 | The writable file systems on block devices, as `df` counts them. Each mount point once |
| `fileSystems[].mountPoint` | string | Absolute, at most 4096 bytes |
| `fileSystems[].sizeBytes` | integer, 0 or more | blocks × fragment size of `statfs` |
| `fileSystems[].usedBytes` | integer, 0 or more | (blocks − free) × fragment size |
| `fileSystems[].availableBytes` | integer, 0 or more | blocks available to anybody but root × fragment size |
| `unmeasurableMountPoints` | array of strings, 0 to 64 | Such file systems that the agent cannot measure: another mount covers them where it runs, as systemd's `ProtectHome=yes` covers `/home`, or `statfs` failed. Each once, absolute, at most 4096 bytes. `[]` when there are none |

**The load** is a report for a service that chooses a node. nodes-control itself places by memory only. What a machine
cannot tell is `null`, never 0.

| Field of `load` | Type | Meaning and limits |
|---|---|---|
| `seconds` | integer 1 to 3600, or `null` | Over how long `busy` and `waiting` are averaged: about 30, less right after the start of the agent. `null` with the first sample, and then both are `null` |
| `average` | object or `null` | Linux's load average, by `sysinfo(2)` |
| `average.oneMinute` | number, 0 or more | That of the last minute. It counts what waits for a disk like what waits for a processor |
| `average.cpus` | integer, 1 or more, or `null` | The processors that it is spread over: the columns of `/proc/interrupts`, or, where that cannot be read, `cpu.cores` on a machine and `/sys/devices/system/cpu/present` in a container. In a container it can be more than `cpu.cores` |
| `busy` | object or `null` | As `cpu.busyPercent`, over `seconds`: `percent`, 0 to 100, of `cpus` processors. Waiting for a disk is not busy |
| `waiting` | object or `null` | The pressure stall information of the kernel, worked out of its totals (`total=`) |
| `waiting.cpuPercent` | number 0 to 100, or `null` | The share of the time in which something waited for a processor (`some` of `cpu.pressure`) |
| `waiting.ioPercent` | number 0 to 100, or `null` | In which something waited for a disk (`some` of `io.pressure`) |
| `waiting.allIoPercent` | number 0 to 100, or `null` | In which everything that had work waited for a disk (`full` of `io.pressure`): nothing went on. A part of `ioPercent` |
| `of`, of each of the three | `machine`, `container`, `host`, `unknown` | Whose figure it is |

**Whose figure it is.** The agent looks at the topmost cgroup that it sees, `/sys/fs/cgroup`: only the real root of cgroup v2 has
no `cgroup.events`. There all three are of the `machine`; that of a WSL2 is its virtual machine, without what Windows does.
Elsewhere the agent is in a container, such as an LXC:

- `average` is of the `host`. The kernel has only one, of everything that it runs. `/proc/loadavg` is not read, as lxcfs can put a
  file over it that has the container's number or the host's, and does not say which.
- `busy` is of the `host`, over the processors that the container may use: with cgroup v2 lxcfs leaves out only the others. So is
  `cpu.busyPercent`.
- `waiting` is of the `container`: the files `cpu.pressure` and `io.pressure` of its own cgroup. Its work waits longer when
  something else on the host takes the processors or the disk, so this sees that too. Without those files it is
  `/proc/pressure`, of the `host`.

Without cgroup v2 it is `unknown`. All figures are of one moment with `memory` and `cpu`, at most about 5 s before the call; so
`receivedAt` and `ageSeconds` hold for them too.

**To choose a node by it:** `busy.percent` from 90 on says that the processors are busy. `average.oneMinute` at or above
`average.cpus` says that as much runs or waits as there are processors; with a low `busy.percent` it is most likely a disk. A high
`waiting.ioPercent` says that it is one. A `null` is not known, and not idle.

**Which file systems.** Those of `/proc/self/mountinfo` whose source is a block device (major number not 0, or a source
under `/dev/`) and which are writable by the options of their **super block**, the field after the source. The options of
the mount itself do not count: inside the agent's systemd unit `ProtectSystem=strict` makes every mount read-only. Never
`tmpfs`, `overlay`, `squashfs` or `swap`. Each device once (major:minor), at its shortest mount point that no later mount of
another device covers. When a later line of mountinfo has the same mount point with another device, `statfs` would measure
that cover: such a device counts as unmeasurable, the agent's status lists it as hidden, and the log says so once.
A writable ZFS dataset counts too, as `df` lists it, except those under `/var/lib/docker/` and `/var/lib/containerd/`,
which are layers of containers. When there are more than 64, the agent sends the first 64.

**When:** memory, processors and load about every 5 s, the file systems about every 60 s, and this call every 15 s, by itself
and not with the report. A failure is logged quietly and the next call sends what is current then. 15 s keep it far
below the limit of section 4.4.

| Status | Meaning |
|---|---|
| `204` | taken over, with the time of the control service |
| `400` `invalid-request` | a value breaks its limits. The last values stay |
| `401`, `429` | section 4.1 |

`GET /nodes/api/resources`, for the roles that may read the nodes, has the last values of every node, in the order and
with the nodes of `GET /nodes/api/nodes`: `state` is `current` when they are at most 60 s old by the clock of the
service, `out-of-date` when older, and `missing` when none came since the last join; `ageSeconds` counts whole seconds
since `receivedAt`. `containerMemory` says how the memory is given to containers now (section 14.3). A removal and a join delete the values, and so does the deletion of the node. They are no change of
section 11: its stream does not tell of them.

The service also exports fresh readings (at most 60 s old) as OTel gauges under `_service/nodes-control` (`qits.node.storage.*`, `qits.nodes.storage.*.min`, `qits.node.cpu.*`, `qits.node.io.pressure.full.ratio`, `qits.node.memory.*`), selecting the file system backing `/var/lib/docker` (longest mount-point prefix with `sizeBytes > 0`) and merging Postgres with an in-memory last-seen cache so fresh readings survive database write failures. `.config/qits/observability.yml` warns on `qits.nodes.storage.free.ratio.min` (WARN < 20 %, CRIT < 10 %, 2 m) and `qits.nodes.storage.free.min` (WARN < 25 GiB, CRIT < 12 GiB, 2 m).

`GET /nodes/api/nodes/<name or id>/disk-history` (`?hours=1..240`, default `24`), for the read roles, returns the 5-minute low-water-mark free bytes and total bytes of the file system backing `/var/lib/docker`, oldest first, retained for 10 days (`node_disk_history`, pruned hourly). Intervals with no report have no row; unwritten intervals are buffered in memory up to 24 h on database write errors. Invalid `hours` answers `400` `invalid-request`; an unknown node answers `404` `unknown-node`.

## 5. Joining: `POST /join`

**What `POST /nodes/api/join-tokens` gives is `qits_node_<download key>~<43 characters>.<43 characters>`:** the download
key, a `~`, the secret, a dot, and the control service's public key, base64url. A person copies it as one.

- **The download key** is `qk1.<kid>.<payload>.<signature>`, 135 characters with dots (qits-integrations-golib
  `downloadkey`), signed by the control service as the issuer, and valid until the token expires. The public ingress asks
  for it at `/join/sh` and `/join/nodes-agent` (header `Qits-Key`). Alone it joins nothing. It ends 15 minutes after the
  token is used, and at once when the token is replaced or taken back or its node is removed; the control service tells
  the public ingress, which refuses it from then on.
- **The agent** takes off the download key (everything between `qits_node_` and the first `~`) first, then cuts at the dot,
  keeps the service's key and sends `qits_node_<secret>`, with the header `Qits-Key: <download key>`. A token without the
  service's key is refused by the agent, at both addresses.
- **The service** takes off the same two parts, so it takes `qits_node_<secret>`, with or without either. A token of before,
  `qits_node_<43 characters>.<43 characters>`, has no download key and joins until it expires.

Without a sign-in. The body is at most 4 KiB. No name: the token is for a node that has one.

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
| `429` `rate-limited` | instead of `token-refused`, when there were too many of them: try again after `Retry-After` | - |
| `503` `unavailable` | the control service cannot work now, for example without its database: try again | unchanged |
| `503` `network-full` | no free address | unchanged |

**The answer is signed**, because the public ingress ends the TLS and could give a machine another list. A `200` has the header

    Answer-Signature: <86 characters, base64url without padding>

which is the Ed25519 signature, by the key of the token, over `nodes join` with a newline, the SHA-256 of the exact body of the
request, and that of the exact body of the answer (32 bytes each). The agent takes no list without it, at both addresses.
Refusals are not signed: a hostile ingress can keep a machine from joining in any case.

- **The first node** joins an empty network like every other. Its `peers` is empty, and no gateway has
  to exist. It becomes a gateway with its first report of a public IPv4 address, or when an address is recorded, before or
  after the join (section 6).
- **One machine per node.** A join replaces both keys of an earlier one and keeps its address, name,
  allowed ports, recorded public addresses and, unless the token names another, its memory limit. The machine
  with the old keys loses its tunnels. A gateway that was only detected is an ordinary node until the new agent has reported.
- **A repeated join does no harm.** The same token with the same two keys gets the current list again,
  until the token expires or the node's keys change. So an agent whose answer was lost sends the same
  request again. At the public address that works for 15 minutes after the first join, because it closes then.

A token is made for one node by an admin: `POST /nodes/api/join-tokens`
`{"target": "<name or id>", "create": false, "ttlMinutes": 60, "memoryLimitMb": 128}`. With `"create": true` the node is new and `target` is
its name: node and token are made together, or none of them (section 25). `ttlMinutes` is optional, 5 to 1440,
default 60. `memoryLimitMb` is optional, 64 to 4096: the node gets it when it joins with this token. Without
it the node keeps its value, which is 128 at first. An admin changes it later with
`PUT /nodes/api/nodes/<name or id>/memory-limit` `{"memoryLimitMb": 256}`. The answer has the token once.
A new token for the same node replaces the earlier one.

The answer also has `line`: what a person pastes on the machine, as it is. Only the control service decides what is in
it, so nobody else builds or takes apart such a line. It carries the SHA-256 of the rendered join script stored for the
invitation, verifies the downloaded script before running `sudo`, and wraps the command in a subshell so the temporary
file is always removed without altering the caller's `EXIT` trap:

    (t=$(mktemp); trap 'rm -f "$t"' EXIT; curl --proto '=https' -fsSL https://nodes.<domain>/join/sh/<sha256> -o "$t" && printf '%s  %s\n' '<sha256>' "$t" | sha256sum -c - && sudo env QITS_NODES_TOKEN='<token>' sh "$t")

**For a machine without a way to the private network** the request has `"outside": true` (default `false`). Then the line takes
the script and the agent from the public address of section 1, with the token's download key, and joins there:

    (t=$(mktemp); trap 'rm -f "$t"' EXIT; curl --proto '=https' -fsSL -H 'Qits-Key: <download key>' https://nodes.public.<domain>/join/sh/<sha256> -o "$t" && printf '%s  %s\n' '<sha256>' "$t" | sha256sum -c - && sudo env QITS_NODES_TOKEN='<token>' QITS_NODES_URL='https://nodes.public.<domain>' QITS_NODES_AUDIENCE='nodes-control.<domain>' QITS_NODES_FILES='https://nodes.public.<domain>/join' sh "$t")

The public address has a port only when it is not 443: with the ingress on 8443 it is `https://nodes.public.<domain>:8443`
in the line and its variables. The ingress keeps 8443 open, so lines and agents that name it go on working.

A token of before has no download key, and its line no `-H`. The token itself is the same and works at both addresses. The
control service opens the public address first. It answers once a join without a token reaches it there and the script comes
with a download key, which can take 15 seconds, and `409` `outside-unavailable` when they do not in that time. No token is made
then, and an earlier one still works. The `message` is a sentence for people.

**The public address closes** when no invitation with `outside` is open: within seconds after the last one has expired, was
taken back or replaced by one without `outside`, or its node was removed, and 15 minutes after its token was used, or when the token
expires if that is sooner. A join or a download that is under way then still gets its answer, for up to 5 minutes.

The script and `nodes-agent join` take the token from `QITS_NODES_TOKEN`, and ask for it on the terminal when it is not
there. A token has only the characters `A-Z a-z 0-9 _ - . = + / ~`, so it needs no quoting of its own. The script works as a
plain file from another place too: `internal/server/join.sh` says which variables the line then sets.

## 6. Public addresses: what makes a gateway

A joined node is a gateway when it has a public address, in one of two ways:

- **Detected:** its agent reports an IPv4 address of kind `public` (section 4.5), and the machine is no WSL2 behind its
  host's NAT (`wsl2Nat`). Nobody has to do anything. Its `endpoints` are these addresses, at most 8, with the port that the
  agent reports. They follow each report.
- **Recorded** by an admin. This is for what an agent cannot see: a machine behind a router that passes the port on, or an IPv6
  address. **What is recorded wins:** the node's `endpoints` are then the recorded addresses only.

A public IPv6 address alone makes no gateway, because most home routers let nobody in there.

`PUT /nodes/api/nodes/<name or id>/public-addresses` replaces the node's whole recorded list, 0 to 8 entries. An empty one
leaves what is detected, so a node with a public IPv4 address stays a gateway.

```json
{ "addresses": [ { "address": "203.0.113.7", "port": 27812 } ] }
```

| Field | Type | Limits |
|---|---|---|
| `address` | string | a public IPv4 or IPv6 literal, once in the list. Private, shared (`100.64.0.0/10`), loopback, link-local and multicast addresses are refused |
| `port` | integer | 1 to 65535, the UDP port that the node's agent listens on. The same in every entry |

- A change of either kind reaches the agents like every other.
- **At most 46 nodes are gateways,** because of the limit in section 7. Recorded ones come first, then the detected ones by
  their address in the network. A detected one beyond that is an ordinary node. Recording for a 47th node is refused
  (`409` `too-many-gateways`).
- They can be recorded before the node joins. Recorded ones stay when it is removed; detected ones go with its report.
- **A public address says nothing about a firewall in front of the machine.** Where one keeps UDP out, the paths through this
  gateway do not work, and the agents take another one (section 10). Nothing tests this beforehand.
- They have no purpose and no protocol. The public ingress is reached at the same addresses by the name
  `public.<node>`, and its port is its own matter.

### 6.1 What a node can do: `capabilities`

Every node of `GET /nodes/api/nodes` has them. They come from its reports only; nobody sets them.

| Field | Type | Meaning |
|---|---|---|
| `gateway` | boolean | It reports a public IPv4 address and is no `wsl2Nat`. A node that is a gateway only because of a recorded address has `false`, and so it can be `true` for a node beyond the limit of 46 |
| `docker` | boolean | Its Docker answered at the last report of the second process. `false` also before the first one |
| `dockerSwarm` | string | `none`, `manager` or `worker` |
| `dockerReportedAt` | string or null | When the second process reported last. An old time means that `docker` is old too |
| `kvm` | boolean | The machine has `/dev/kvm`, as the second process last reported it. `false` before the first report; while Docker does not answer it is what was last known |
| `architecture` | string | The architecture of its Docker, such as `amd64`, as the second process last reported it. Empty before the first report |

`health` beside it says why a node gets no new containers now, or is `null`: section 14.14.

`docker: true` is not enough to get a container: section 14.3 has the rest.

## 7. The name source

`GET /nodes/api/names?project=nodes`, in the format of `docs/name-sources.md` of
qits-deployments-goservice, without a credential, on the private network. The wrapper lists the deployer
first, so a deployed service wins over a node of the same name.

```json
{ "project": "nodes", "names": [
  { "name": "node-d", "exposure": "private", "target": { "addresses": ["100.97.0.4"] } },
  { "name": "public.node-d", "exposure": "public", "target": { "addresses": ["203.0.113.7"] } } ] }
```

- `<node>` when the node has joined and has a name. `public.<node>` when it has a name and a recorded
  public address, joined or not, or is a detected gateway.
- The list is always whole and has at most 300 names, the limit of qits-dns.
- `400` `invalid-request`, `404` `unknown-project`, `503` `unavailable`, with the error format of
  section 2. After each of them qits-dns keeps the names it has, and so it does while the control service
  is down.
- qits-dns reads every 3 minutes. No event tells it earlier.

## 8. Direct connections

"Node A calls node B at address X." Defined through the page, the CLI or the API, never by the service alone:
what it suggests (section 9) has to be accepted.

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
`address-not-reported`. Any address that section 4.5 takes is open to the admin roles. A connection that they gave an
address which was not reported at the time has `adminOnly`: `qits:desk` and `qits:agent` could not make it again, so
they may not replace or delete it either (`409` `admin-only`).

A connection has `caller` and `callee` (`id`, `target`), `address`, `port` (as given, or `null`), `dialledPort`
(in use; `null` while the callee has reported none, and then no peer list has the connection), `addressState`
(`reported`, `no-longer-reported`, or `free` for one that was not reported when it was defined), `adminOnly`, `definedBy` and
`definedAt`.

### 8.3 What the agents do

- Both ends get it as `direct` in their entry of the other. The caller dials `address` and `port`. The other
  one waits for the call and must not take it for a fault that it cannot dial back.
- **Falling back is the agent's rule:** while a defined direct connection does not work, the pair's packets go
  through a gateway, and as soon as it works they go direct again. Nobody is asked, and nothing is deleted.
- How an agent notices either is in section 10.4.

## 9. Suggested direct connections

The service asks agents to test each other, and suggests the direct connections that would work. It makes none.

### 9.1 Which pairs

Two nodes without a direct connection, both of which have reported. The caller tests of the other's addresses:

- those of kind `public`, unless the other is a gateway, which every node dials already;
- the rest only when both have **the same outside address**: the one a gateway sees (`paths[].seenAt`), or the
  public one of a gateway, recorded or detected. For IPv6 the same /64 counts. Elsewhere a private address belongs to a stranger;
- at most 4 of kind `public` and 4 others of each node, the lowest first;
- none of a node with `wsl2Nat`: nobody can reach them. It still tests the others.

Two nodes are not at the same outside address when any other gateway sees them at different ones, or when a gateway
sees more than 32 nodes there. So a gateway that is wrong, or lies, is overruled by one that is right. With a single
gateway nothing contradicts it. Then each place that it names can hold 32 nodes, and it can name as many places as it
likes. So in the end it can bring all nodes to ask private addresses of others, in their own networks: each node at
most 31 others at a time, 4 addresses each, within the limits of section 9.2.

Each direction is asked for by itself, as `test` in the caller's entry of the other.

### 9.2 The test

One UDP question and one answer, outside the tunnels, from the caller's WireGuard port to `test.port`, which is the
other's WireGuard port. So a test that passes shows that WireGuard gets through too. Both agents share that port
with WireGuard: its messages begin with the byte 1, 2, 3 or 4, and these with `0xf1`.

Question and answer have 96 bytes each. Numbers are big-endian, ids are the 16 bytes of the UUID.

| Bytes | Content |
|---|---|
| 0 to 7 | `0xf1` and `nodes-q` for a question, `nodes-a` for an answer |
| 8 to 23 | the sender's id |
| 24 to 39 | the receiver's id |
| 40 to 55 | 16 random bytes, new for each question. The answer repeats them |
| 56 to 63 | the time of the question in milliseconds since 1970. The answer repeats it |
| 64 to 95 | HMAC-SHA256 of bytes 0 to 63 |

The key of the HMAC is HKDF-SHA256 (no salt, info `qits nodes test v1`, 32 bytes) of the X25519 secret of the own
WireGuard private key and the peer's `publicKey`. Both sides get the same one, and nobody else can.

**The asking agent**

- asks only the addresses in `test`, and nobody else, with one exception: the caller of a direct connection may ask
  `direct.address` at `direct.port`, to see that the direct address of a gateway works again while its public one is
  in use. That is no result for a report, and it counts in the limits below. No broadcast and no multicast: WSL2 and
  containers do not get them;
- asks at once when a peer, an address or a port is new in a `test`, and otherwise once an hour, with some random
  delay. It keeps the results on disk with its list, so that a restart is no reason to ask again;
- sends **at most 12 questions a minute for one peer,** whatever changes in its list, and at most 60 a minute in all.
  What is over waits. So no node can make others send much to an address of its choice;
- sends up to 3 questions, 1 s apart, and stops at the first answer. The test passed when an answer came within 2 s of
  its question: from the address that was asked, with that question's random bytes and time, and a right HMAC. The
  round trip is that of this question;
- drops the results that are no longer asked for, and sends the rest in its next report.

**The asked agent** answers to the address and port the question came from, when all of this holds, and is silent
otherwise:

- the sender is in its peer list, the receiver is itself, and the HMAC is right;
- the time is at most 120 s away from its own;
- it has not answered these random bytes before (remember them for 5 minutes);
- it has sent this sender at most 5 answers in the last second.

It answers whether or not its own list has a `test` for the sender.

For checking an implementation: with the private keys 32 times `01` (A) and 32 times `02` (B), the key is
`4f4266d92c8088425ceb537cc35cc11c06a730167a567bd859b316d8fa031567`. A question from A, id
`0198c0de-0000-7000-8000-000000000002`, to B, id `0198c0de-0000-7000-8000-000000000003`, with the random bytes 16
times `03` and the time 1767600000000 has the HMAC
`1ff86457be50cc44eabcbfcdaa9157311c7bda680ab2b34a233b678671178cd8`, and its answer
`5abaa60579894db8d3fb492c896d1f068f36a68bf4c45879cdacdb999af0502d`.

### 9.3 A suggestion

- **One direction is enough,** as in section 8.1. As soon as a test passes in either direction, that side is suggested
  as the caller. That the other direction fails is normal, and nobody is told.
- When both pass, there is still one suggestion. A gateway is the called side, as it does not change networks. Else
  the node with the lower id calls. An open suggestion changes its caller accordingly, without a new event.
- With several addresses the fastest is suggested first, and stays while it passes.
- It is **open** until it is `accepted` or `dismissed`. An open one disappears when its test fails, its address is
  no longer reported, or the pair gets a direct connection by hand.
- **Accepting** defines the direct connection, without a port of its own.
- **After a decision** the pair is tested again, and suggested again, only at an address that neither of the two
  reported at the time. This also holds when an accepted connection is deleted later.

| Call | Result |
|---|---|
| `GET /nodes/api/suggestions` | all of them, newest first, the decided ones too |
| `POST /nodes/api/suggestions/<id>/accept` | `200` with the direct connection |
| `POST /nodes/api/suggestions/<id>/dismiss` | `200` with the suggestion |

`404` `unknown-suggestion`, `409` `suggestion-not-open`. The roles are the five of section 8.2.

A suggestion has `id`, `caller` and `callee` (`id`, `target`), `address`, `port`, `roundTripMicros`, `testedAt`,
`state`, `createdAt`, `decidedBy` and `decidedAt`.

### 9.4 The event

`NodeDirectConnectionSuggested`, for a new suggestion, on the platform's event bus. A pair is announced at the same
address at most once in 24 hours, and at most 3 times in 24 hours in all, new addresses included. So a link that comes
and goes, or a node that reports ever new addresses, makes few events, and the list has every suggestion all the same.
qits-events keeps the event for 30 days. All fields are always there:

```json
{ "suggestionId": "6f1c1f0e-6f0a-4a52-9f0e-1f2d3c4b5a69",
  "callerId": "0198c0de-0000-7000-8000-000000000002", "callerName": "node-c",
  "calleeId": "0198c0de-0000-7000-8000-000000000003", "calleeName": "nas",
  "address": "192.168.1.5", "port": 27812, "roundTripMicros": 850 }
```

The names are those of the targets. Read `GET /nodes/api/suggestions` before you act on the event. When
`suggestionId` is no longer there, look for an open suggestion of the same two nodes, in either direction: the pair
may have a new one that is not announced again. Without one there is nothing to do.

## 10. The paths between agents

Rules between agents (qits-5013). The control service neither knows nor checks them; it only shows what the agents
report of their paths.

**One UDP port and one WireGuard key per node.** Everything below runs inside the agent. The machine sees one
interface with `100.97.0.<n>/24` and one UDP port.

### 10.1 Which path

The first that works is used, by each side for itself:

1. **Outside:** the defined direct connection, or, when one of the two is a gateway, its public address.
2. **Through a gateway:** the first three gateways by address, without the two nodes themselves.

In a report (section 4.5) the direct connection is way `direct`. The public address of a gateway is way `gateway`
with that gateway's id, and a path through a gateway is way `gateway` with the id of the one in between.

### 10.2 Through a gateway

The two nodes have a WireGuard session of their own, so the gateway sees only encrypted packets. In the network of
gateway `100.97.0.<g>`, node `100.97.0.<n>` has the address `100.98.<g>.<n>`, UDP port 27812. These addresses exist
only inside the tunnel to that gateway and on no machine, so no agent reports them. A gateway passes on only IPv4/UDP
to that port, between such addresses of joined nodes, with a WireGuard message inside.

**Who may send from which address.** Every tunnel accepts only its peer's own addresses as a source:

- from a peer, on any path: its own `100.97.0.<n>`, and nothing else of `100.97.0.0/24`;
- a gateway, from node `100.97.0.<n>`: also `100.98.<g>.<n>`, with its own `<g>` and that node's `<n>`. So no node can
  send in the name of another;
- a node, from gateway `100.97.0.<g>`: also `100.98.<g>.<any>`, but only WireGuard messages to its own
  `100.98.<g>.<n>`. Whose they are is proved by the session inside.

What has another source is dropped.

**Sizes:**

| Packet | Bytes |
|---|---|
| between two nodes, the MTU of the interface | 1280 |
| the same in the tunnel to a gateway: 32 WireGuard, 8 UDP, 20 IPv4 more. This is the MTU of that tunnel | 1340 |
| the same on the wire, over IPv4 or IPv6 | 1400 or 1420 |

The tunnel to a gateway must have exactly 1340: WireGuard fills its content up to a multiple of 16 bytes, but never
beyond the MTU. So also lines with less than 1500 bytes fit, such as PPPoE, DS-Lite and most mobile networks. Outer
IPv4 packets go without "do not fragment", so that a router can split them where even less fits. Over IPv6 no router
does that; there the questions of section 10.4 find such a path.

### 10.3 Who calls

The caller sends the first handshake, and the keepalive every 25 s.

| Path | Caller |
|---|---|
| direct | `direct.caller` |
| node and gateway | the node |
| two gateways, and every path through a gateway | the lower address. The other one starts by itself only after 2 s of silence, as two calls at once delay each other by 5 s or more |

### 10.4 Is a path alive?

Each side asks on every path, inside its tunnel, with an IPv4 packet of protocol 253:

| Bytes of the content | |
|---|---|
| 0 | `q` for a question, `a` for an answer |
| 1 to 4 | a number, big-endian |
| 5 and more | any padding, up to 1280 bytes for the whole IPv4 packet |

The other side answers on the same path with the same number and the same length. The agents handle these packets
themselves: `allowedPorts` do not apply, and no machine sees them.

- **While a path has not proved itself, every second question is 1280 bytes long,** the IPv4 header included. So a path
  that loses large packets never gets ten answers in a row and is never preferred. It is used only when no other path
  answers, and `problem` in the report then says so.
- Every 500 ms while the pair had traffic in the last 30 s, otherwise every 5 s.
- Three questions without an answer: dead. Ten answers in a row: the path has proved itself, and a dead one has to do
  it again. When the path in use is dead and no other has proved itself, one answer is enough.
- When no other path answers, a trickle of packets, about 1 Mbit/s, still goes over the dead one while its WireGuard session
  is alive, up to 3 minutes: a full line loses questions or delays the answers for longer than they count, and still
  carries a part of the packets. Not all of them, or the node that fills the line would keep it full.
- The called side of a direct connection asks only after it has heard the caller.
- While its path is dead, the caller starts a new handshake every 5 s, and tries the peer's next address (`direct`,
  then `endpoints`, then `host`).

A pair without traffic costs about 100 bytes a second for each path and side.

## 11. The stream of changed nodes

`GET /nodes/api/live?of=nodes` tells a page that shows the nodes when to read them again. The agents do not need it. Nothing goes on the platform's
event bus: the event `NodesChanged` is not sent any more (nodes-104).

```
data:{"kind":"ready"}

data:{"kind":"nodes","ids":["0198c0de-0000-7000-8000-000000000002","0198c0de-0000-7000-8000-000000000003"]}
```

- **Read everything at each `ready`**, and again after each `nodes`: `GET /nodes/api/nodes` and what else you show. Nothing says what changed. There is no state before `ready`, and what changed while you were away is not told later.
- A change of one node can show at others: a removed one is missing in their paths.
- A node can be named for a change that was undone since, and more than once. A slow reader gets the ids of several tellings in one frame.
- During a deployment two tasks serve streams. What the other one told is seen within 5 s, and then `ids` has **every** node. A deleted node is not among them, so read the list again, not only the named nodes.
- Nothing about containers, swarm services or free memory comes here, and no `nodes` comes without `of`. Another value of `of` is a `400` with `invalid-request`.
- The roles are those of `GET /nodes/api/nodes`. `ping`, the end of the stream and `503` are as in section 14.10. A control service from before nodes-104 ignores `of` and sends the stream of section 14.10, which
  never says `nodes`: a frame of the kind `node`, `container` or `service` means that there is no such stream there.

**What counts as a change of a node:**

- It is new, has another name, or was deleted by an admin (section 25). The deletion of a target is no change.
- A join token is made or taken back. Its end by time is not told: the node has `joinTokenExpiresAt`.
- A machine has joined, also in place of another one, or the node is out of the network.
- Its settings were written: allowed ports, public addresses, memory limit, proxy, the subnet for its swarm, what it shares or uses, its being the entrance for devices. Or its switch to a swarm was requested (section 18).
- Its agent reports another version, port, address or `wsl2Nat`; or its second process reports for the first time, or that Docker answers or does not, or another role in a swarm; or other subnets, that some cannot be read, or the
  range of its swarm (told of each node in it); or its switch to a swarm goes on or ends (section 18); or the mirror of the node has another manager or address, or serves more or less than before (section 23).
- Its agent reports another way, gateway, problem or outside address of a path. A new `since` alone is not told.
- A direct connection was defined, replaced or ended. Both nodes are named.
- A suggestion is new, gone or decided, or has another caller or address. Both nodes are named. New measurements alone are not told.
- A maintenance window was set, ended, added or removed, or a maintenance starts or ends (section 14.13).

`lastContactAt`, `reportedAt` and `dockerReportedAt` change all the time and are not told. **Containers are not told either:** read
them again (section 14), or follow the stream of section 14.10.

**How often.** The first change after a quiet time is told at once. After that:

- there is **at most one telling in 5 seconds** for the whole network, whatever happens;
- while only agents report something, such as a path that flaps, there is **at most one in 60 seconds**. The progress of a switch to a swarm is an exception: somebody
  waits for it, and it is told within 5 seconds.

What happens in between is collected and told together at the end of that time. So the last frame always comes after
the last change, and a reader that reads again after each one ends with the present state.

### 11.2 What happens to a node

Five events (nodes-144), for whoever has to know at once: the desk in qits-projects is told of each. qits-events keeps them for 30 days. All fields are always there, and every event has `nodeId` and `nodeName`, the name of the target.

| Event | When | More fields |
|---|---|---|
| `NodeLost` | no process of the node's agent has called for 5 minutes | `lastContactAt` (to 30 s), `maintenance` |
| `NodeBack` | it calls again, after a `NodeLost` | `lostSince`, which is the `lastContactAt` of that, `backAt`, `maintenance` |
| `NodeMaintenanceStarted` | a maintenance of section 14.13 starts, by hand or by the clock | `startedAt`, `until`, `reason`, `containers`, `startedBy` |
| `NodeMaintenanceEnded` | it ends | `endedAt`, `endedBy` |
| `NodeContainerOomKilled` | a container was killed because it needed more memory than it may have, or a process in it | `containerId`, `reference`, `serviceId`, `serviceName`, `consumer`, `memoryMb`, `runs`, `killedAt` |

```json
{ "nodeId": "0198c0de-0000-7000-8000-000000000002", "nodeName": "laptop", "lastContactAt": "2026-12-30T17:02:10Z",
  "maintenance": { "since": "2026-12-30T17:00:00Z", "until": "2026-12-30T21:00:00Z", "reason": "kernel upgrade" } }
```

**A lost node is no alarm by itself.** It is switched off or asleep, as a laptop often is, or cut off, or broken: from here all of that looks the same. `maintenance` is what holds at that time, or `null`. While one holds, the loss is expected.

- **Not lost:** a node that misses calls for less than 5 minutes, and one that was told to install an agent in the last 15 minutes.
- **A fault of this side loses nobody.** After a start of this service, and after 2 minutes in which it could not look or in which no node called at all, every node has 5 minutes again. So when really all nodes are gone, or the only one, nothing is told.
- **Which nodes were away before the release with these events** was never told. Their `NodeBack` comes all the same.

**Maintenance.** Windows that overlap or follow one another are one maintenance, with one start and one end. A change of its end is not told: read `until` again. `until` is `null` when somebody has to end it. `startedBy` is `null` for a recurring window, and `endedBy` when the time ran out.

**Killed for memory.** A container has `containerId`, and its `reference` and `memoryMb` when it is one of section 14. A swarm service has `serviceId` and `serviceName`, or neither when its manager has not told of it yet. `runs` says that
the container runs on, as only a process in it was killed. For one container or service at most one event comes in 10 minutes, and for all swarm tasks of a node without a known service together also one. **A kill can be missed:** Docker forgets it when it starts the container again, and says of a container only whether, not how often. What is neither a container nor a service of this service is not seen.

**Once as a rule.** Each event is written together with what it tells, and published from there until it is taken. A second try has the same event id, so qits-events has it once. During a deployment a task of a release from before these events can take the start or the end of a maintenance, and tells nobody.

## 12. Updates of the agent

Two can do it: the runner of qits-system, which is on every target, and the agent itself with a third process, its **updater**
(section 12.1). Only the control service hands out offers, and to one of the two. Neither installs an agent where there is none, or
starts one that somebody stopped. Until 12.1 this section is about the runner. The order and the stop are the same for both, and 12.2 says who gets the offers.

**The build.** A release names itself in `nodes-agent version`, and what it was made of in the text
`nodes-agent-build:<64 hexadecimal digits>` inside the program. That build is the same in every release that does not
change the agent, so nothing restarts for one. A program without that text counts by its own SHA-256.

**Which release.** The control service offers the agent that was built with it, in the newest release that has it, and no
other. So a later release changes no agent before its own control service runs: not while its deployment is held, and not
when it fails. The one exception is a revert after a rollback of the control service, see below. "The new build" below is that of the running service. When it cannot find this agent in the store, or
has not looked yet, the question gets `503`, and `GET /nodes/api/agent-rollout` says `unavailable`.

**After the control service was put back** to an earlier release, a node with the agent of the later one keeps it. Its runner
gets `wait` with that reason, nobody waits for the node, and the rollout shows it as `current`. Such an agent goes back only
with a later release, whose number is higher and whose agent is the earlier one. A runner that still waits for the report of the later agent
gets `current` without `confirmed` until that one has reported, and so puts it back when it does not.

**The limits of a rollback of the control service** (nodes-78). Read them before you roll it back, and before you release while it is rolled back:

- **A held release can then reach the nodes.** The service knows the build of its own agent, but not which release it is itself. So it also offers a later
  release with that same build, as a revert is, although the deployment of that release is held, and also when it was published before the rollback. The nodes with
  the later agent then get the earlier one, one after the other. **Until the nodes may change, publish no revert.**
- **What heals it: release the later version anew.** To start its service again is not enough: the revert has the higher number, so the nodes that got it keep the
  earlier agent and show `current`. The new release has a higher number still, and reaches all nodes once a service with its agent runs.
- **The release that is put back to must itself know what to say to a runner that still waits for the report:** 2026.1229.25310 or later. One before it answers `wait`, which
  ends the watch: a new agent that has no contact stays, and shows `current`. **So do not roll back while `qits nodes update show` has a node at `installing`.** The agent's own
  updater (12.1) does not ask the service whether to put an agent back.
- **A service that does not find its own agent in the store answers the runner `503`,** as after a rollback by several releases, when the store has only later ones. Until the runner gets
  an answer again, it puts back no agent for missing contact. One that does not stay up it still puts back.

**The question.** Every 5 minutes: `POST /nodes/api/nodes/<id of its own target>/agent-update`

```json
{ "platform": "linux-amd64", "installed": "<build>", "platformHost": false,
  "failed": { "offeredAt": "2026-12-24T09:00:00Z", "reason": "it did not stay up and was put back" } }
```

`failed` is `null`, or the offer that the runner could not carry out, for as long as it gets no other one.

| `state` | The runner |
|---|---|
| `current` | does nothing. After an update it asks until `confirmed`, which is when the new agent has reported and no problem was |
| `wait` | asks again later. `reason` says for whom it waits |
| `install` | downloads the program, compares its SHA-256 with `sha256`, installs it, and puts the old one back when it does not stay up. It does nothing when it has failed with this same `offeredAt` |

With `expectReport` the old agent called the control service lately. When the new one is not `confirmed` within 2 minutes in
which **the runner itself reached the control service all the time**, the old one is put back as well. While the service
does not answer the runner, nothing is put back for that reason.

**The proof.** The runner tells of the new build (`installed`) only when systemd has not restarted the new agent within 90
seconds of its start (`NRestarts`). Otherwise it puts the old program back together with its unit. So the watchdog of the
agent, which ends one that hangs after 30 seconds, counts as well, but only while the node has routes to a shared network. While the runner swaps the files,
`/usr/local/bin/nodes-agent.swap` marks it; `nodes-agent uninstall` removes that file too.

**The order.** One node after the other, with a canary guard and older-version-first catch-up (nodes-155):

- **Canary guard:** a gateway is not offered the newest build until at least one ordinary (non-personal) node is `current` on it, or no ordinary node is eligible/asking. The platform host is not offered the newest build until at least one non-platform-host (non-personal) node is `current` on it, or no non-platform-host node is eligible/asking.
- **Catch-up order:** active non-skipped, non-personal nodes whose canary guard is satisfied come first, sorted by `(deferred, agentVersion ascending, rank ascending, address ascending)`, where rank is ordinary (0), gateway (1), platform host (2). Gateways waiting on canary come next, then the platform host waiting on canary, then skipped nodes (by `skippedAt`, then address), then personal computers (by address). When all nodes share the same version, the order is ordinary nodes, then gateways, then the platform host, by address. When releases arrive quickly, once a lower-rank node proves the newest build, a node on a strictly older `agentVersion` (including the platform host) updates ahead of nodes already on a newer version.
- **`behindSince`:** the service records when a node first asks while behind the offered build (`agent_update_behind`) and keeps that timestamp across subsequent releases until the node becomes `current` (or rejoins / is removed). `GET /nodes/api/agent-rollout` and `qits nodes update show` expose it as `behindSince`.

A node that was told to install holds up all others until its agent has reported the new version, also one before it that was away until then (unless it yields while waiting for release steps, see 12.1). Nobody waits for a node whose runner has not asked for 15 minutes, unless it was told to install. A node that has joined gets its first offer when its agent has reported, or after 15 minutes: it may have the agent of a later release, which stays.

**The first failure stops it for all.** `GET /nodes/api/agent-rollout` says which node, since when, which build and why. It
goes on as below, and not by a report of the agent: when the old program could not be put back, the new one may start again
and again and report each time.

- when an admin says to try again: `POST /nodes/api/agent-rollout/retry`. The node gets a new offer, the others still wait. When the new build is
  installed there already, this says that it works;
- when an admin skips the node: the same call with `{ "skip": true }`;
- by itself, once the service of a release with another build runs;
- when the node is removed from the network.

**A skipped node** holds up nobody for this build, and `GET /nodes/api/agent-rollout` shows it as `skipped`. It comes after
all others: when its runner asks and nobody else is to update or is at it, it gets a new offer by itself, and from then on
the others wait for it as for any node. So a laptop that was switched off updates when it is back, and a node that fails
each time stops only what comes after all the others. Of several skipped nodes, the one that was skipped last comes last.

**The second process** (`nodes-agent docker`) is the same program. It looks every minute whether another file is in the place of
its own, ends then, and systemd starts the new one. Its containers run on meanwhile. Since qits-5373 the runner of qits-system installs and
updates its systemd unit `nodes-agent-docker.service` too, but only within an update offer (the `install` state). Where the unit
is missing, it is installed and started. Where it runs, it is replaced and restarted. Where somebody stopped it, only the file
is replaced and it is not started. If it does not stay up, the VPN keeps the new version and the second unit is taken off again
or the old one put back. What was there before is kept beside it as `nodes-agent-docker.service.old` or
`nodes-agent-docker.service.absent`, and `nodes-agent uninstall` removes both. When the agent is put back, the second unit goes
back to how it was.

**The state stays.** An old program that is put back finds the state file of the new one. So each release writes a state
that the oldest supported release reads (`internal/agent/oldstate_test.go`).

### 12.1 The agent's own updater

`nodes-agent-update.service` runs `nodes-agent update` from a file of its own, the **keeper**: a copy of the last program that has proven
itself (`internal/agent/update`). The start of the network process installs it where it is missing or does not work. It is there from the first release that has it, and does
nothing until the control service offers it something. By default that service offers new builds to the updaters, and with `QITS_NODES_AGENT_UPDATES=runner` to the runners (12.2).

**The question.** Every 5 minutes, signed as in 4.1: `POST /nodes/api/agent/update`

```json
{ "platform": "linux-amd64", "installed": "<build>", "proven": true,
  "failed": { "offeredAt": "2026-12-29T09:00:00Z", "reason": "it had no contact with the control service within 3 minutes; the old one was put back, and works" } }
```

The answer has the fields that the runner gets. The updater reads `state`, `reason` and, with `install`, `version`, `build`, `sha256` and
`offeredAt`, which must all be there. The program comes from `GET /join/nodes-agent/<platform>`, over the same connection.

- `failed` is told again with each question until there is an offer with another `offeredAt`. The same offer is not tried again after it.
- Any other `state`, a refusal or an answer that cannot be read changes nothing. After a 404, another refusal or such an answer the pauses grow to 30 minutes.
- It asks nothing during an update, which takes up to 7 minutes, and not while the agent is stopped, or while a program that somebody else installed has not
  proven itself.
- `proven` is `true` when no update is going on and the installed program is the keeper: only then `installed` is a build that stays.
- A new program asks once itself before it is kept (`update --check`), with `installed` as its own build and `proven` `false`: `failed` can still follow. So the
  service offers nothing in the answer, goes on to no other node, and notes only that the updater is there. The answer is `wait`.
- An offer whose update was cut off, or where the old program had no contact afterwards either, is tried again up to 3 times without a word to the service. An offer also waits up to 2 hours while a release step or image build runs on the node, asking every 5 minutes meanwhile with `waiting` (`reason` and `since`). So the service calls an update failed after 15 minutes without a question, or after 3 hours with them (`atMost`).
- **Waiting for release steps.** Before downloading and again under the lock before exchanging the binary, the updater checks whether a release step or image build is running on the node (`internal/agent/steps`, the same read-only `docker top` look as the node mirror). On a node where `docker.service` is not `active`, `/var/run/docker.sock` is not touched. While busy — including when Docker is active but does not answer — the updater records `waitSince` in `state.json`, polls every 15 seconds, and asks `POST /nodes/api/agent/update` every 5 minutes carrying `waiting` (`reason`, `since`), which `GET /nodes/api/agent-rollout` (`qits nodes update show`) exposes on the installing node. If another non-personal, non-skipped, non-deferred node is behind, asking, and eligible right now (respecting the canary guard), the control service withdraws the waiting node's offer, defers it for 15 minutes (or until offered again), clears its wait state, and answers `wait` so the other node can proceed without waiting for the release steps to finish. If no other eligible node can proceed (for example all others are `current`, or the waiting node is the only eligible canary), the waiting node keeps its offer and its 2-hour cap unchanged. Once idle, or after 2 hours (`waitSince` survives updater restarts), it proceeds with a warning. `--try`, rollback (`back`/`restore`), and cut-off recovery (`resume`) never wait.

**The proof.** The new version stays when at one moment within 3 minutes all of this is true: systemd has not restarted a process for 90 seconds, the status of
both processes names the new version, is fresh and was written after these 90 seconds (so one that hangs is seen, without a watchdog), their last contact with the control service is at least 60 seconds after the start, and another node is reached.
What did not work before is not asked for. A process that ends by itself is acted on at once. Otherwise the old version comes back,
**without a question to anybody**, and is watched in the same way: only when that one does better has the offer failed. While systemd has not started the network process yet, as at a slow start of the machine, the time does not begin: nobody has
stopped it.

**A late Docker.** systemd starts the process for containers only after Docker. While that start still waits (`Job` of its unit), the updater takes no offer, as nobody could say later whether
that process had worked. After half an hour it takes the offer all the same, and does not ask for that process: a Docker that never comes holds up no update. A unit that is not there, disabled or masked waits
for nothing. When the machine starts during a proof, the network alone has to work within the 3 minutes, and the process for containers gets 3 minutes of its own from its start, for which the updater waits half an hour as well.
After 15 minutes without a question the service shows the update as failed, until the next question.

**The trial of the new updater** comes last, before the new program is kept. systemd runs it once from `/var/lib/nodes-agent-update/new` as `update --try`, in
`nodes-agent-update-trial.service`: that is the unit that the new program prints, without its `After=` and `Before=`, as `Type=oneshot` with at most 30 seconds. It does all that a
round does except to ask, and changes nothing. When it fails three times, the old version comes back, and the offer has failed. A program whose trial fails writes why into `/var/lib/nodes-agent-update/trial`,
in one line, for the reason that people see; without that file the reason is what `systemctl` says. When the trial could not be started, or the new program could not be copied, as without space on the disk, the old version comes
back too, but that is not the fault of the new one: the offer is tried again, and only the third time is told as failed.

**An updater that does not work is replaced** by `join`, by `install` and at each start of the network process, with the program that does this. That program has to pass the same trial
first; else nothing changes. An updater works when `/var/lib/nodes-agent-update/life.json` names the SHA-256 of its program (`keeper`) and of its unit (`unit`) as they are now, and has fewer than 5 `starts`: those since it
last ran for an hour, or ended because it had to. The updater writes that file at its start. One that works is left alone, and one that is disabled or masked, too, whatever its state.
**The address of the control service** is in `/etc/nodes-agent/control.json`, which the updater only reads. On a node from before that file the start of the network process writes it, before the trial.
The one that comes takes the last offer over from the journal, and that it has failed: so that offer is not installed once more.

**During a proof the new version cannot replace the updater**, which is there to put the old one back. The start of the network process runs with the installed program, so it leaves the updater alone while
`/usr/local/bin/nodes-agent.back` is there and neither that file nor the keeper is the installed program. `install` with the installed program does the same. Only another program that a person installs may replace an updater that does not work.
**When the updater itself fails during a proof:** systemd starts it again and again, and it goes on from its journal; after three cuts it puts the old version back. When its program is damaged or gone, the next start of the network process
copies it from `nodes-agent.back`, which is the same program, and it goes on. (Where `old` in the journal names another SHA-256, that copy is the damaged one, and nothing is copied.) Until then the new version runs without a proof. Not mended by itself: a damaged unit, one that somebody has removed, or a new version that does not even
get to its start line at the same time. Then a person has to `install` a good one.

**The lock** is an flock on `/var/lib/nodes-agent-update/lock`, for everybody who changes the programs or the units: the updater, `join`, `install` and `uninstall`. Old and new programs share it, so it
never moves. The file and its directory belong to root alone (`0600`, `0700`), as whoever can open a file can lock it. It is not in `/run`: the updater sees that read-only. It ends with
its holder. `uninstall` removes it last, so whoever gets it looks whether the file is still that one. Nobody waits longer than two minutes. **Putting the old version back waits one minute, once, and then goes
on without the lock.**

**What an old keeper needs of every new program**, and so never changes: `version`, `unit`, `unit docker`, `unit update`, `update --check` with exit code 0, `update --try` as above with exit code 0, exit code 2 for a command that is not known, the build
mark, and in both files `status.json` the fields `version`, `service` (`ok`), `lastContact`, `writtenAt` and `paths[].way`. And what every new program needs of an old
updater: the place of the lock, and `life.json`.

### 12.2 Who gets the offers

`QITS_NODES_AGENT_UPDATES` says who is to update the agents: `agent`, the default, or `runner`. The way back to the runners is the revert
of the release that made `agent` the default: neither of the two changes the agent, so no node restarts it for them. For each node the service notes which of the two does it
now, and **only that one gets offers**. The other one gets `wait` (the runner `current`, when it has the newest build). It changes hands

- with a question of the one that does it now, when the other one is wanted. Whoever asks is at no update, and is told to wait in the same moment. A runner
  that waits for the report of the new agent keeps it until then. An updater gets it only when it has asked within 15 minutes, so a node without one stays with its runner;
- with a question of the other one, when it is wanted and no offer is open. A runner that has installed its last offer and has asked within 15 minutes is waited
  for: it may not know yet that the new agent has reported;
- when only the other one has asked for an hour without a pause of 15 minutes, as when somebody has switched the updater off. No update takes that long.

An offer that failed, or that is open after that hour, does not go to the other one: it stops the update as before, and `qits nodes update retry` gives the
new one an offer of its own. With `runner`, a node whose runner is there works exactly as before, whatever its updater asks. A node without a runner gets nothing then.

**Who it is, and whether the updater runs,** is in `GET /nodes/api/agent-rollout` and `qits nodes update show`, for each node: `updatedBy` is the one that updates it now, and
`updaterAskedAt` is when its own updater last asked, also with `runner` and without a release to offer. Every question of an updater counts for that, also one that is not `proven`.
It is kept apart from what decides about the offers (table `agent_updater_question`), and decides nothing. A new `join` forgets it.

- `platformHost` is only ever said by the runner, and stays when the updater takes over.
- Without a release to offer the updater gets `wait`, not `503`: after a refusal it would ask only every 30 minutes.
- A node whose agent is there and whose updater has not asked is waited for 35 minutes, for the same reason.
- When the build changes while an updater may be at the one before, no other node begins until it has asked again, for 15 minutes at most.
  When its machine was off meanwhile, these 15 minutes begin with the first question after that, whoever of the two asks.

**The computers of people** come after all nodes that are present, and wait while one of them updates or has stopped the update. They wait for no other
computer, and nobody waits for them. A failure there is shown as `skipped`, never as `stoppedBy`, and says nothing of the state of the whole. The same build is
offered there again after 24 hours, also when the service has offered another one meanwhile.

**The answers to an old updater.** A computer can have been off for a year, and has no runner. So this call, its answer and the download keep
working for the oldest agent that has an updater (`internal/server/oldestupdater_test.go`, `cmd/nodes-agent/oldestupdater_test.go`).

## 13. The way to the control service through another node

For a node that has no way of its own to the private network. The control service has no part in it: it sees a connection
that comes from the machine in between.

**Every agent listens on TCP port 27813** of its own address `100.97.0.<n>`, on the interface `nodes0` only. It passes each
connection on to port 443 of `nodes.<domain>` and copies the bytes both ways. There is no protocol of its own: the caller starts with the
TLS to `nodes.<domain>` and checks the certificate. So the one in between sees no list, no token and no report.

**This holds only while no other service shares the address of `nodes.<domain>`.** The one in between passes bytes on and reads
no host name, so with a shared address every joined machine would reach all services behind it.

| | |
|---|---|
| Who may | nodes of the list. The port is open for them without an entry in `allowedPorts`, and only while the agent listens |
| Where to | the addresses of `nodes.<domain>` by the DNS of the machine in between, or the last ones that worked. **Never an address in `100.97.0.0/24`, a loopback, link-local, multicast or unspecified one, and never through a third node**, so there are no loops |
| Limits | 2 connections of one node, 16 in all. Beyond them, and when the service is not reached within 8 s, it closes the connection without a word |
| Unused | closed after 3 minutes without a byte |

**The caller's order,** for each new connection: the private address, then the node that the last complete answer came through, then
gateways, then other nodes that it has a path to. One that led to no answer goes to the end. The next one starts 2 s after the last, or at once when that failed. At most five nodes
in 14 s; the next connection tries others. The first one with the right certificate is used.

**While its calls go through another node,** the caller asks the private address `HEAD /` every minute. After any answer, its next calls use a
new connection, so they go straight again.

- **A node that comes back** after the platform has moved gets the new list through any node of its old list that is still
  where it was and reaches the service. Where no node is reached, the status says to join again with a new token.
- **After a join** the gateways hear of the new node within about a second, and the new node reaches one about 5 s later,
  when WireGuard repeats its first call.
- A firewall of the machine sees these connections at `nodes0`. For ufw:
  `sudo ufw allow in on nodes0 to any port 27813 proto tcp`.
- **At least one node needs a way of its own** to the private network. Today that is the old tunnel; a way without it is
  qits-4988. An agent from before 2026-12-24's version of this contract passes nothing on.

## 14. Containers: what a consumer calls

A consumer requests a container. The control service chooses the node, unless the request names one. The second process of that node's
agent runs it with the machine's own Docker. The calls are in `docs/openapi.yml` under "Containers", with every field and limit.

| Call | What it does |
|---|---|
| `PUT /nodes/api/containers/<id>` | requests a container, or changes the request |
| `GET /nodes/api/containers/<id>` | shows it, with Docker's inspect document |
| `GET /nodes/api/containers?node=&consumer=` | shows all, or those of a node or a consumer, without inspect documents |
| `POST /nodes/api/containers/<id>/stop`, `/start` | stops it, starts it again |
| `PUT /nodes/api/containers/<id>/memory` `{"memoryMb": 4096}` | changes its memory without a restart |
| `GET /nodes/api/containers/<id>/logs?cursor=&limit=` | a page of its logs |
| `GET /nodes/api/containers/<id>/usage?from=&to=` | 5 s usage series of the container and its node (up to 200 points, kept 24 h after end; owning service or admin) |
| `GET /nodes/api/allotments?node=&service=` | shows what each service may use on each node, and what it can still get: section 14.11 |
| `GET /nodes/api/live` | a stream that tells each change at once: section 14.10 |
| `GET /nodes/api/nodes/<name or id>/maintenance` | shows the maintenance windows of a node: section 14.13 |
| `DELETE /nodes/api/containers/<id>/volumes/<name>` | removes one of its volumes |
| `DELETE /nodes/api/containers/<id>` | gives it up |
| `GET /nodes/api/orphans`, `DELETE /nodes/api/orphans/<node>/<kind>/<id>` | section 14.7 |

Reading is for `qits:admin`, `qits:admin-agent`, `qits:desk-admin`, `qits:desk` and `qits:agent`. Everything else is for the
first three only: who may request a container can mount the shared volumes of every node. Directories of a node are for services only,
and each gets only those of its own project (section 14.7). Every consumer sees the containers of all others. `consumer` is a word in
the request, not a check. Only the stream of section 14.10 gives a service no containers but its own.

### 14.1 Requesting one

```json
{ "consumer": "qits-workspaces", "reference": "workspace 17", "memoryMb": 2048,
  "image": "registry.example.org/workspace:1",
  "environment": { "LOG_LEVEL": "info" }, "secrets": { "TOKEN": "..." },
  "restart": { "policy": "on-failure", "maximumRetries": 3 },
  "volumes": [ { "name": "work", "path": "/workspace" } ] }
```

- **The caller chooses the id,** a new random UUID, and stores it before the call. When the answer is lost, it makes the same call
  again. So there are never two containers for one wish.
- **`201`: it has a node.** It does not run yet: the node pulls the image and starts it. Listen to
  the stream of section 14.10, or ask `GET`, until `state` is `running`, or `failed`, or `exited`.
- **The same request again** changes nothing and answers `200`, while the container runs or is on its way. Once it was
  stopped or has ended, the same request starts it again.
- **Another request** for the same id is a new **generation**: a new container in the place of the old one, on the same node and
  with the same volumes. The old one runs on while the new image is pulled, and ends before the new one is made. They never
  run at the same time. `generation` rises by one each time.
- A new `registryLogin` alone is no other request. Another `memoryMb` alone is one, with a new container: to keep the running one,
  use the call for the memory. After that call, both the old and the new number count as the same request.
- **An image that the node has already is not pulled again.** So use a new tag, or a digest, for a new image.
- A request has at most 128 KiB.

| Status | Code | Meaning |
|---|---|---|
| `400` | `invalid-request` | the message names the field, and never shows the value of a secret |
| `403` | `directory-refused` | the request has a directory that is not of the caller's project, or the caller's token names no project: section 14.7. Without this code it is the sign-in check: the caller has none of the roles |
| `404` | `unknown-container`, `unknown-node`, `unknown-volume` | there is none. A container is also unknown when it was given up and is gone |
| `409` | `no-space` | no node has the memory: section 14.3. Wait for it with `freeMemoryNeededMb` (section 14.10), or ask for less |
| `409` | `too-large` | the requests for containers on the node are together larger than 3 MiB of JSON. **It has nothing to do with memory, and nothing tells when it is over:** make the request smaller, or give containers up there |
| `409` | `node-unfit` | the node that the request names, or the one that the container is on, cannot take it now. The message says why. It also comes when the request has something that the node's agent does not know yet: section 14.12 |
| `409` | `ended` | a container with this id was given up. Take a new id |
| `409` | `secrets-lost` | only from `start`: section 14.6. Request it again, with its secrets |
| `409` | `volume-in-use` | the request mounts the volume and `wanted` is not `stopped`: call `stop` first, also when the container has ended by itself |
| `503` | `node-away` | only from `logs`: the node cannot be asked now |
| `504` | `no-answer` | only from `logs`: the node has not answered within 20 s |

### 14.2 What a container shows

`wanted` is what was asked for: `running`, `stopped` or `ended`. `state` is what is:

| `state` | Meaning |
|---|---|
| `waiting` | the node has not taken this generation over yet |
| `pulling` | the node gets the image. `pull` has the progress |
| `starting` | it is made or started |
| `running` | it runs. `health` is what the health check of the image says |
| `restarting` | it has ended, and Docker starts it again by the restart policy |
| `stopping` | it was told to stop, and has not ended yet |
| `stopped` | it was stopped, or stopped before it was ever made |
| `exited` | it ended by itself, and the restart policy does not start it again. `exitCode` and `outOfMemory` say how |
| `failed` | it could not be pulled, made or started. `problem` says why. **This is not tried again by itself**, except that a pull is tried three times when the network fails |
| `gone` | it was there and is not any more: somebody removed it with Docker. It is not made again by itself |
| `ending` | it was given up, and its node has not confirmed the end |
| `node-away` | nothing is known of it now. `lastState` is the state of before, and `stateSince` when the second process called last |

- **`waiting` and `node-away` are not the same.** `waiting` normally takes a second or so: the node is there. `node-away` lasts as long as
  the node is away.
- **`node-away` does not mean that the container has stopped.** It means that the node's second process has not called for
  60 s, or that the node's resources (section 4.6) are older than that. The container most probably runs (section 14.8). Do not
  request another one in its place, unless two of them do no harm.
- After `exited`, `failed` or `gone`, call `start`: it makes a new generation of the same request, with the same volumes.
- **When a new generation fails, the one before does not come back.** It is stopped, and it stays until the next generation, for
  whoever looks at the machine.
- `reportedAt` says how old all this is. `startedAt`, `exitCode`, `problem` and the like are always those of the present
  generation, and `null` until the node has reported it.
- **`memoryMb` is the wanted limit, and `memoryInForce` the one that is set on the machine**, with the number of the change that set it. Section 14.4 has the rule.
- **`memoryWaits` is why the limit in force is still larger than the wanted one,** for a page: `reason` is one sentence, and `countedMb` the limit that counts for the node meanwhile. `null` when nothing waits (section 14.4).
- `inspect` is Docker's own document. It is there soon after `running`, and `null` before. Its form is Docker's, not this contract's.
  A very large one is shortened; the field `qits.nodes.cut` in it says so.

### 14.3 Which node gets it

**The only limit is memory.** `memoryMb` is the most that the container may use, with what is in its `tmpfs`. Swap comes on top, only with `swapMb`, and does not count here (section 14.9). There is no limit of processors.

- **Fit** is a node that has joined, whose second process called in the last 60 s, whose resources are at most 60 s old, whose
  Docker answers, and that has `/dev/kvm` when the request asks for it. Its agent also has to know what the request has: section 14.12. A node in maintenance is never fit: section 14.13. Neither is one whose health check fails: section 14.14.
- **Free** is the usable memory of the node, less the limits of all containers there, less what everything else on the machine uses.
  - **Usable** is what an admin set for the node, else its `memory.totalBytes` (section 4.6) less 2 GiB, which the machine keeps for itself. A setting above
    the total has no effect.
  - **A limit** counts whole, from the answer to the request on until the node says that the container has ended, whatever the container uses. A larger `memoryMb` counts from
    its answer on. **With a lower one the larger limit counts until the lower one is in force** (section 14.4), also while nobody knows which one is, as after a start of the agent. A raise that is taken back before it was in force counts until the agent has read that, and says which limit is in force. The same holds for a new generation with less, while the old
    container still runs. An agent from before nodes-68 never says what is in force: there the lower one counts from its answer on.
  - **Everything else** is the machine itself, Swarm's tasks, and containers that are not from here. It is measured: `memory` of section 15.2. For an agent that does not send that, it is
    `memory.usedBytes` of section 4.6 less the `memoryUsedBytes` of its containers, which are not of the same moment.
- `GET /nodes/api/resources` has all of it as `containerMemory`: `usableBytes`, `limitsBytes`, `othersBytes` and `freeBytes`, which is never below 0.
- **The setting** is for a machine that reports more memory than it has, or that has to keep more for itself: `PUT /nodes/api/nodes/<name or id>/usable-memory`
  `{"usableMemoryMb": 40960}`, and `DELETE` for none, for the admin roles. It counts from then on for new containers, starts and more memory. **It stops nothing that runs**, also when less than
  is given away is left. It stays when the node is removed, as it is about the machine.
- **The fit node with the most free memory gets it.** A place never moves: each later generation is on the same node.
- **A consumer may choose the node** with `node`, for speed too, for example the one where its data is. Only that node is looked at then.
  Without `node` the placement is automatic, which is the default.

**`no-space`, "no space available",** means that no fit node has so much free memory. The message says how much the best one has,
and when the setting for the usable memory of a node is the reason: without it, the container would have got its place there.
With 0 MiB there is perhaps no fit node at all: look at `GET /nodes/api/nodes`. Nothing is queued and nothing is stored: the
caller tries again, once a node has what `freeMemoryNeededMb` of the refusal says (section 14.10). **When only some nodes can take the container at all,** the refusal names them, and only their memory counts:
the others have no `/dev/kvm`, or their agent does not know `directories` or something of section 14.12. When no node at all can, the answer is `node-unfit`: there is nothing to wait for. **`no-space` also comes when the allotment of the service is the reason**, without that number (section 14.11).

A container that is stopped, has exited or has failed takes no memory, and nobody keeps its place in the memory. So `start` can be
refused with `no-space`. Only one that a maintenance has stopped keeps its memory (section 14.13).

### 14.4 Changing one

- **Stop** works while the node is away too: it stops when the node is back. The stopped container stays, for its logs. It gets
  `stopTimeoutSeconds` (10 by default) to end by itself. A stopped container stays stopped after a reboot.
- **Memory:** more than the node has free is refused with `no-space`, and nothing changes. What the container still has is never refused, however little is free. When Docker does not take a limit, the container runs on with the old one: `problem` says so, and the
  agent tries again every 5 minutes.
- **A lower limit is set only once that kills nothing.** With cgroup v2 Docker does not refuse one that is too low: the kernel kills. So the agent looks first at what the whole container uses. What the kernel cannot take back
  has to fit with 32 MiB to spare (a quarter of the limit when that is less), and file pages that are not on disk yet count as in use. When it does not fit, or cannot be read within 8 s, the larger limit stays, and the agent looks again after 3 s and then
  every 15 s. Between the look and the new limit the container can still grow: the 32 MiB are for that.
- **Meanwhile** `memoryInForce` has the larger limit, which counts for the node, and `memoryWaits` says why. `problem` has the same sentence and is no fault then. `memoryWaits` is there a moment after the call, not in its answer, and
  `null` when nothing waits. There is no end to the wait but the container's own, another limit, or that it fits.
- **More memory never waits for that.** A higher limit ends the wait and a look that is under way.

```json
{ "memoryMb": 128, "memoryChange": 2, "memoryInForce": { "memoryMb": 1408, "change": 1 },
  "memoryWaits": { "countedMb": 1408,
    "reason": "its memory limit goes down to 128 MiB once that kills nothing: 930 MiB are in use that cannot be taken back, and 32 MiB more have to stay free" } }
```

- **When a limit is in force:** each request that sets another limit gives the container the next `memoryChange`, and the answer has it. The limit
  is in force when `memoryInForce` is there and its `change` is that number or a higher one. Compare the number, never `memoryMb` alone: of
  6000, 128 and 6000 the first and the last look the same. The same limit again is no change and gets no new number.
- `memoryInForce` is `null` when the limit is not known: the container does not run in this generation, or the node's agent is from before nodes-68 or cannot tell, as when Docker
  has not answered. That is so for a moment after each start of the agent: it sends every limit again then, as Docker shows a new limit before the machine has it. `change` in it is `null` when the
  agent does not know which change set the limit. Both mean "not in force yet".
- **While the node is away,** a change that needs no more memory than the container has already is taken, and carried out later. One that
  needs more, and the start of one that takes none now, is refused with `node-unfit`. So is a new generation with something that the node's agent does not know (section 14.12).
- **The swap stays as it was asked for:** with `swapMb` 2048, a container of 4096 MiB that gets 6000 may use 6000 MiB and 2048 MiB of swap. Another `swapMb` is a new generation.
  A limit is always set together with that swap, also after a start of the agent. The look before a lower limit does not count on it: what is in use has to fit in the new limit itself, though the kernel could swap a part of it out.
- **What is in a `tmpfs`** cannot be taken back, so a lower limit waits until that fits, too. The limit can become less than the size of the `tmpfs`: then the container is killed for memory before that is full.

### 14.5 Logs

The control service keeps no logs. It asks the node for each page and waits up to 20 s.

- Without `cursor` the page begins with the first line that there is. Ask again with `nextCursor` for the next one, and again later for
  new lines. When it is `null`, ask with the same cursor as before. A cursor is only for giving back: do not read it.
- `limit` is 1 to 1000 lines, 200 without it. A line longer than 16 KiB is cut.
- `problem` says why there are no lines, for example that no container was made yet. The answer is a `200` all the same.
- The lines are those of the newest generation that is on the node. **Nothing is blanked in them:** a container that prints a
  secret shows it to everybody who may read.

### 14.6 Secrets

`secrets` are environment variables like those of `environment`, but nobody can read their values again. `registryLogin`, the
name and password for the image's registry, is just as secret.

- The control service seals both for the chosen node before it stores them, with a key whose private half only that node's
  second process has. **It cannot open them itself.** Its answers have only the names, `secretNames`.
- **In the inspect document** the agent puts `***` in the place of each secret value, before it leaves the machine. It does so
  wherever the value stands, but a value of less than 4 characters only in its own variable. It does the same in the texts of
  `problem`.
- **What is not hidden:** `environment`, `entrypoint` and `command`. Do not put a secret there. On the machine itself root
  and everybody who may use Docker can read all of it.
- **When the node has lost its key**, for example after a new installation, `start` answers `secrets-lost`, and a generation that
  is not made yet fails. The consumer requests the container again, with its secrets. So keep them where they came from.

### 14.7 Volumes, directories, giving up, and orphans

**Its own volumes** (`volumes`) are made with the container and belong to it. They stay for every later generation, also when a request does
not mount them any more (`mounted: false`). They are on the one node, and nobody copies them.

**Shared volumes** (`sharedVolumes`) are volumes of the node by their name in Docker, for caches for example. One that is there is
used as it is, another one is made. They never belong to a container, are never orphans, and nothing here ever
deletes them. Names that begin with `nodes-` are refused, as those are the own volumes. On another node the same name is
another volume.

- `subpath` mounts only one directory of a volume. It has to be there already, and needs Docker 26 or later; else the container is `failed`.
- **Removing one volume** takes everything in it, for ever. `wanted` has to be `stopped`, or the request must not mount it any more. The next generation
  that mounts the name gets an empty one.

**Directories** (`directories`) are directories of the node itself, below `/srv/<project>`:

```json
[{"source": "/srv/qits/workspaces/17", "path": "/workspace", "readOnly": false, "create": false}]
```

- **Which ones:** `source` is `/srv/<project>` or below it, absolute and in its shortest form. `<project>` is the project of the calling
  service, the claim `service_project` of its token. Anything else is refused with `directory-refused`. A person or an admin agent has no such
  claim, so they cannot request a `source` directory themselves. As an exception for backup and single-component restore, `<env>-qits-orchestrator-goservice` may mount `/srv/<project>/<component>/<name>` (or a subdirectory below it, read-only or read-write, as either a managed `name` entry with explicit `project` and `component` or a 3+-segment `source` entry) across all projects; bare `/srv`, `/srv/<project>`, `/srv/<project>/<component>`, and any path outside `/srv/` are refused with `403 directory-refused`. `<env>-qits-orchestrator-goservice` gains no cross-project privileges on `PUT /nodes/api/services`.
- **When it is checked:** on every `PUT`, also one that repeats a request. Not on `start`, which repeats what was allowed already.
- `path` follows the rules of the volumes, and each path is there once over `volumes`, `sharedVolumes` and `directories`.
- **A missing source fails the generation,** and `problem` says so. With `create: true` Docker makes it, owned by root with mode 0755.
- **A source that is a file fails too,** and so does one with a symlink in any part of it.
- **Do not mount a path whose parent another container can write to.** That one could put something else in its place.
  The agent looks for symlinks when it makes or starts a container, not when Docker itself starts one again by the restart policy.
- **Several containers can mount the same directory** at the same time, also of different services of the project.
- **Hard links work only inside one mount.** So mount the common parent of two directories, not each of them.
- **Nothing here ever deletes a directory,** and none is an orphan. Who fills it cleans it up, also after the container was given up.
- On another node the same source is another directory, and nobody copies it. So name the node, or have the data on each.

**Giving up** (`DELETE`) ends the container for good:

- `204`: its node had not heard of it. Everything is gone.
- `202`: it is `ending`. It is stopped and removed as soon as the node can, so later when the node is away. Then the id is unknown.
- **Its volumes stay, as orphans, for a week.** The operator sets how long with `QITS_NODES_ORPHAN_VOLUMES_FOR`. Nobody can mount them again
  by requesting the container again: the id answers `ended` as long as anything of it is known. Until the week is over
  somebody can save the data on the machine.

**An orphan** is a container, a volume or a swarm service (section 16.6) on a node that has a label of this network, and for which there is no request.
`GET /nodes/api/orphans` has them:

| | `deleteAt` | Removed by itself |
|---|---|---|
| the volume of a container that was given up | a week after that | yes, soon after `deleteAt` |
| a volume or a service that the control service does not know, for example after it has lost its database | `null` | **never** |
| a container that it does not know | `null` | only once it is stopped, and only where the agents remove what is unused (section 20). Its volumes stay |

- `DELETE /nodes/api/orphans/<node>/<kind>/<id>`, with the kind `container`, `volume` or `service`, removes one now, for ever, with everything in it. `202`
  means that the node was told; `state` is `removing` until it has done so. A volume that something still uses waits.
- **After a lost database** a consumer requests its containers again, with their old ids. Each goes to the node that still
  has its container or its own volumes, and finds the volumes there again. A stopped container may be gone by then, and is made again.
- What has no label of this network is never listed and never touched.

### 14.8 Without the control service, and after a reboot

- **While the control service is away, everything runs on.** Each node has its last list on disk, and does what that says. New
  requests, stops and logs have to wait, as the calls themselves fail.
- **While the second process is away**, for example during its update, the containers run on too, as they belong to Docker.
- **After a reboot, a crash or a restart of Docker**, every container that ran then is started again, whatever its restart policy says. The node needs the
  control service for that neither. It is the same container, with the same generation and what was written in it.
- One that had ended by itself before stays `exited`, and one that was stopped stays stopped.
- **The restart policy** is for what ends while the machine runs. Docker itself carries it out.
- **A node that is removed, or whose machine is replaced by another join,** keeps its containers in the list, as `node-away` until a second
  process calls as this node. Nothing moves to another node. It cannot be deleted before they are given up (section 25).

### 14.9 Networks, devices, image builds

- **Network:** without `network` a container is in the network `nodes-containers` of its node. From there it reaches the
  outside, but not the other containers in it. `network` names another Docker network, which has to be on the node already.
  `host`, `none` and the network of another container are refused. No port is published, and `allowedPorts` (section 3) have nothing to do with containers.
- **Devices:** `/dev/kvm`, `/dev/fuse` and `/dev/net/tun`, no others. With `/dev/kvm` the container also gets the group that
  the device has on that machine.
- **`imageBuilds: true`** gives what a rootless BuildKit in the container needs: two capabilities (`SETUID`, `SETGID`), a seccomp profile that
  allows user namespaces, and no AppArmor profile. It needs a numeric `user` other than 0 and `dropCapabilities`, and does not
  go with `noNewPrivileges`. Its group is the number of the user. It never makes a container privileged. Leave it out where nothing is built.
- **`processSandbox: true`** goes with `imageBuilds` only, and is for a BuildKit that several builds share: it runs each build step in PID and mount namespaces of its own, so no step sees or ends the processes of
  another one. See below for what it opens.
- **`tmpfs`** are directories in memory, `[{"path": "/go-tmp", "sizeMb": 2048}]`, up to 64:
  - Every user can write there, and **programs in it can be run**, which Docker forbids in `/dev/shm`. Set-user-ID bits and device files do nothing in it.
  - It is empty at each start of the container, also when Docker starts it again by the restart policy. It takes memory only for what is in it, and **that counts as memory of the container**, so a full one can get it killed.
  - `sizeMb` is at most `memoryMb`. Several together may be larger, as long as they are not full at the same time. More than the size gives "no space left on device".
  - `path` follows the rules of the volumes, and each path is there once over all of them. What is in `/proc`, `/sys` or `/dev` is refused; the size of `/dev/shm` is `sharedMemoryMb`.
- **`swapMb`** is how much swap the container may use beside `memoryMb`. Left out or 0 it is none.

**What a node does with `swapMb`.** Whether a machine has swap can change at any time, so this is never a reason to refuse a request or to choose a node, and nothing fails:

| The machine | The container |
|---|---|
| has swap | may use up to `swapMb` of it. The kernel decides when. It is not reserved: when others have used it up, there is none |
| has no swap | runs, and has its memory only, as without `swapMb`. When somebody gives the machine swap, the allowance counts from then on |
| has a kernel that cannot limit swap | runs, and may use **any** swap of the machine, with `swapMb` and without it. Docker sets only the limit of the memory then, and warns in the log of the agent. `memoryInForce` is there all the same: it is about the memory |

**What `processSandbox` opens.** For a new `/proc` in a new PID namespace the kernel wants two things, and these are all that a container with it has beyond `imageBuilds`:

1. **New PID namespaces:** its seccomp profile allows `clone` and `unshare` with `CLONE_NEWPID` too. New network namespaces stay forbidden. A program can hide processes from others in the container this way,
   not from the machine, and gets no right outside of it.
2. **All of `/proc`, as the user sees it:** Docker's masks are gone there, and nothing in it is read-only. The kernel's own checks of the user are what is left:
   - *Any user in it can read* what Docker hides because it is about the whole machine, such as `/proc/interrupts`, `/proc/scsi`, `/proc/acpi`, `/proc/asound` and, in `/proc/keys`, the keys that this user may see.
   - *Its user cannot write* `/proc/sys`, `/proc/sysrq-trigger`, `/proc/irq` or `/proc/bus`, nor read `/proc/kcore`: these belong to root of the machine, and root of a user namespace, as in a build step, is not that.
   - **A program that becomes user 0 of the container itself can take over the machine.** It is root of the machine for these files, also without any capability: it can write `/proc/sys/kernel/core_pattern`, which names a program that
     the kernel then runs as root, or restart the machine with `/proc/sysrq-trigger`. Without `processSandbox` these are read-only. The way there is a program with the set-user-ID bit in the image, or with the capability to change its
     user, which has a hole or lets the user through, such as `sudo` without a password. So **use it only with an image whose set-user-ID programs you know**, and never with one that others choose. What the build steps run is
     not meant: they are in a user namespace, where these bits give nothing outside of it.

The masks in `/sys` stay (`/sys/firmware`, `/sys/devices/virtual/powercap`), but newer versions of Docker also hide `/sys/devices/system/cpu/cpu<n>/thermal_throttle`, which can be read then. It is still far less than
`--privileged`, which gives every capability and every device, no seccomp profile, and a writable `/sys`.

### 14.10 The live stream

`GET /nodes/api/live` answers `text/event-stream` and stays open. First comes everything as it is now, then `ready`, then each change, normally within a few hundred
milliseconds after it happened, and within a second. For the readers of section 14.

```
data:{"kind":"container","id":"<id>","row":{"id":"<id>","state":"running","memoryMb":128,"memoryChange":2,"memoryInForce":{"memoryMb":6000,"change":1}, ...}}

data:{"kind":"node","id":"<node>","row":{"id":"<node>","target":"laptop","freeMemoryMb":7872,"allotmentsApply":false,"services":[]}}

data:{"kind":"service","id":"<id>","row":{"id":"<id>","generation":7,"state":"running","running":1,"result":{"deployment":"<word>","outcome":"healthy","healthySince":"...","failedTasks":[], ...}, ...}}

data:{"kind":"ready"}

data:{"kind":"container","id":"<id>","gone":true}
```

- **`container`** has the fields of section 14.2 but for the pull, the memory that it uses, the volumes and `inspect`: they change all the time or are large.
- **`node`** says how much memory is free there for a new container, as section 14.3 counts it, or `null` when the node takes none now, as in a maintenance: then `maintenance` is there and says until when. **Who was
  refused with `no-space` waits for this**, and asks again. Nothing is kept for it: another one can be faster.
- **`service`** is a swarm service (section 16) and how its deployment goes, from nodes-73 on: `id`, `consumer`, `swarm`, `name`, `application`, `generation`, `wanted`, `state`, `lastState`, `stateSince`, `problem`, `image`,
  `replicas`, `running`, and `result` of the present generation with `healthySince` and `failedTasks`. Each is that of section 16.3. The rest is in `GET /nodes/api/services/<id>`: the tasks, `live`, the
  time of the last report, and the output of a failed task, of which `log` is always `null` here. A row comes only when something in it changed.
  - **Look at `result.deployment` or `generation` first:** a row of the generation before can come after the answer to a request.
  - A result that a newer request overtook is not in a row, which has the newest generation: `GET /nodes/api/services/<id>/results` has it.
  - **A control service from before nodes-73 says nothing of swarm services, and no error.** Go on asking for each one that no frame has named since you connected.
- **What to compare it with:** the refusal has `freeMemoryNeededMb`. Make the same call again once `freeMemoryMb` of a node that counts is not lower. **Which nodes count:**
  - each of `nodes`, when that is there: several nodes can take it, and not all.
  - else only `node`, when that is there.
  - else any node.

  With `nodes`, `node` is the first of them, the one where the memory is most likely to come. So a reader that does not know `nodes` waits for that one, which is right and can take longer, and does not ask again and again because of a node that
  can never take it. **Free memory on a node that does not count means nothing:** a request with `/dev/kvm` never fits on a node without it. A node that is away, or whose Docker does not answer, counts as long as nothing says that it cannot. The list is of the moment of the refusal: a node can join, or its agent can be updated. So ask again every few minutes, too.
- **Never compare it with the wanted limit:** `freeMemoryMb` is free for a new container, and what a container has already is not in it. A container with 2048 that is to get 6000 needs 3952, and a
  node may never have 6000 free. Each refusal has the number as it is then, so take the last one. Look at the last `node` frames too when the refusal comes: there is no new frame for what was free before.
- **Without `freeMemoryNeededMb`** the allotment of the service is the reason, or the turn of another one, and no free memory helps: look at the row of the service in `services` (section 14.11), of the nodes that count.

```json
{ "code": "no-space", "message": "no space available: 6000 MiB were asked for, and the most that a fitting node has free is 3048 MiB",
  "node": "<node>", "freeMemoryNeededMb": 3952 }
```

A new container of 6000 MiB with `/dev/kvm`, which two of four nodes have:

```json
{ "code": "no-space", "message": "no space available: 6000 MiB were asked for, and the most that a fitting node has free is 3048 MiB",
  "node": "<laptop>", "nodes": ["<laptop>", "<workstation>"], "freeMemoryNeededMb": 6000 }
```

- **A service gets the containers and the swarm services that it requested itself**, by the subject of its token, whatever `consumer` says. People and agents get all. Everybody
  gets every node, with what each service has there.
- **A swarm service is that of the first service that defines it or takes it over,** and stays so whoever changes it later. One that a person took over has none until a service defines it: that service hears of it from then on.
- `gone` means that the container or the swarm service is not known any more. One that ended while nobody listened is just missing in the next state.
- Ignore a kind and a field that you do not know. `ping` comes when nothing else has for 25 s.
- **The stream can end at any time**: with the token, with a task of this service, on the way. Connect again: the whole state comes first, so nothing is lost. `503` with `unavailable` means the same.
  During a deployment two tasks serve streams, and each tells what is written through the other.
- The Go module `qits.wohlben.eu/nodes-control-golib` (`golib/` here, package `containers`) does all this: `Follow` connects, connects again, and names the
  containers and swarm services that ended meanwhile; `Container.InForce` is the rule of section 14.4, and `Refusal.MayFit` the one for `no-space`, with `Refusal.Counts` for the nodes.

### 14.10.1 The stream of use: `GET /nodes/api/use/live`

A WebSocket (nodes-153) with what containers and nodes use, about every 5 s, for pages. One connection has all that a page shows. Schema of the rows: `LiveUse` and `LiveNodeUse` in `openapi.yml`.
Browsers send the token as the subprotocols `qits.bearer, <token>`, as for a terminal (section 24).

```
-> {"list":1,"subscribe":[{"kind":"deployment","id":"shop"},{"kind":"workspace","id":"ws-7"},{"kind":"node","id":"laptop"}]}

<- {"kind":"deployment","id":"shop","row":{"kind":"deployment","id":"shop","use":{"running":2,"workingSetBytes":314572800,"cpuCores":0.5, ...},"versions":[...],"containers":[...]}}
<- {"kind":"node","id":"laptop","row":{"name":"laptop","cores":16,"cpuCores":3.2, ...}}
<- {"kind":"ready","list":1}
```

- **The client always sends the whole list**, at most 200 of them and 160 KiB, and again when it shows something else, but not more often than every 200 ms (of what comes faster only the newest counts): on the same connection come the rows of what is new, `gone` for what left the list, and `ready`
  with the number `list` of the message, if it had one: so the client knows which of its lists is complete.
- The kinds are those of section 15 (`deployment`, `workspace`, `release`, `other`, `unknown`) and `node`. After `ready`, what has no row uses nothing that is known. `gone` says the same later.
- **A row is what runs now**, with the figures and the rules of `GET /observability/api/memory/containers`: `null` is not known. `workingSetPeakBytes` is only that of about the last minute. What ended, and the
  highest of a day, is there and not here: read that once when the page opens.
- A container is left out when its node has not been heard of for 5 minutes.
- **Who sees what:** the roles of that read. Who is bound to a project gets deployments and nodes only. For anything else comes `{"kind":"refused","id":"workspace/ws-7", ...}`, and the connection stays. So does
  a kind that this service does not know.
- **Nobody pays while nobody watches.** While a connection asks for something, the wanted list has `watchUntil`, up to 2 minutes ahead, and is renewed while somebody watches. Until then the agents report every 5 s,
  marked with `live`. These reports are for the stream only: nothing of them is stored or passed on. An agent that does not know this goes on with a report each minute, and the stream has that.
- A client that is slow gets the newest row of each and not every one. It holds nobody up.
- **It can end at any time.** Connect again after a pause that grows, and send the list. Until then the plain read is there. Close codes: 1008 for a list that cannot be read, or none within 10 s; 1012 when the service
  ends; 1013 when too many are open. There can be 256, and 16 of one caller, and what is over that gets a `503` instead of the WebSocket; 1000 when the token has expired.
- Nothing of it is in the database. While a deployment replaces this service, a connection to one task does not hear of what an agent tells the other one: for some seconds the figures can stand still.

### 14.11 How much memory a service may use

An admin can give each service an **allotment** on each node: a percentage of its usable memory (section 14.3). It is a maximum and guarantees nothing, and the
percentages of a node may add up to more than 100.

- **It counts only on a node where an admin has switched the allotments on** (`allotmentsApply` of the node). Everywhere else they are shown and decide nothing. Switching them off goes back at once.
  Once they are on for any node, a target that is new has them on from the start: a machine that joins gets no work until somebody says whose.
- **A service** is the subject of its token, for example `dev-qits-release`, not the word `consumer`. A container counts for the service that requested it, also when a person starts it or requests it anew.
  What a person requests counts for no service, only against the memory of the node.
- **What counts** is the memory limits of its containers there, as in section 14.3, and of its swarm services (section 16.10), which are permanent. While a lower limit waits, the larger one counts.
- **A service without an allotment** gets nothing there. With 0 % it gets no permanent container either, but its jobs get what is free.

| | A permanent container | A job (`"job": true` in the request) |
|---|---|---|
| Past the allotment | never: a new one, a start and more memory are refused | yes, while memory is free, but see "taking turns" |
| Example | workspaces, image builders | the containers of a release, those that prepare a workspace |

A request that does not say `job` is for a permanent container. Another `job` for the same id is another request, with a new generation.

- **A lower allotment stops nothing that runs.** It only refuses new memory. A container may always get less memory, and a new generation with as much as before.
- **A job that runs may always grow** while memory is free, whatever its allotment is and whoever waits.
- **Releases always have room only where the permanent services leave it.** Those never pass their percentages, so on a node that builds releases these together have to stay below 100. Nothing checks that.

**Taking turns.** When a service that uses less than its allotment is refused on a node because too little memory is free, it is its turn there. As long as it is, services that have used up theirs get no new job on that node.

- **To keep the turn, ask again within 3 minutes,** with the same container id: every 2 minutes, and at once when the stream says that there is enough. There is no queue: who does not ask loses the turn.
- **The turn ends** when that container gets its memory, on any node, or 3 minutes after it was refused last, or when the service has used up its allotment. Another container of the service does not end it.
- A refusal because of the service's own allotment gives no turn, and neither does a request for more than the usable memory of the node.
- It survives a restart of this service. Two services that are both below their allotment do not wait for each other: the first to ask gets the memory.

**The refusal** is `no-space`, as ever. When the allotment is the reason, the message names it, or whose turn it is, and there is **no `freeMemoryNeededMb`**: free memory alone does not help then:

```
no space available: 6144 MiB were asked for, and the most that a fitting node has free is 1024 MiB for dev-qits-workspaces-goservice. Its allotment on the
node ws-proof is the reason: 55 %, which is 22528 MiB, and its other containers have 21504 MiB of it
```

**What a service may still use** is in `GET /nodes/api/allotments?service=<its subject>`, a row for each node, and in `services` of the `node` rows of the live stream (section 14.10). It is the same row:

```json
{ "node": {"id": "<node>", "target": "ws-proof"}, "service": "dev-qits-workspaces-goservice", "applies": true, "percent": 55, "allottedMb": 22528,
  "usedMb": 21504, "newPermanentMb": 1024, "newJobMb": 15000, "waits": false, "servicesMb": 0, "servicesWithoutLimit": 0 }
```

- **`servicesMb`** is the part of `usedMb` that is of its swarm services. **A new swarm service, or a larger one, can get `allottedMb - usedMb`**, not `newPermanentMb`: what is free on the node is not asked for it.
  One that goes back to what it ran with before, for example from 0 replicas, gets that in any case, so `usedMb` can pass `allottedMb`.
  `servicesWithoutLimit` is how many of them there have no memory limit. They count as 0.

- **`newPermanentMb` and `newJobMb`** are the largest container of each kind that it can get there now. After a refusal without `freeMemoryNeededMb`, ask again when that is enough on a node that counts (`node` and `nodes` of the refusal, section 14.10): for a new container or
  a start the whole limit, and for more memory of a permanent container that runs only what is more than it has: it gets up to `newPermanentMb` more. For a job that runs: up to `freeMemoryMb` more. Both numbers are `null` while the node takes no container.
- **Without a row** a service has neither an allotment nor a container nor a swarm service there. Then it gets nothing where `allotmentsApply`, and `freeMemoryMb` elsewhere.
- While `applies` is `false`, both numbers are the free memory. `allottedMb` and `usedMb` then show what the allotment would do.

| Call, for the admin roles | What it does |
|---|---|
| `PUT /nodes/api/nodes/<name or id>/allotments/<service>` `{"percent": 45}` | sets an allotment |
| `DELETE /nodes/api/nodes/<name or id>/allotments/<service>` | takes it back |
| `PUT /nodes/api/nodes/<name or id>/allotments` `{"state": "on"}` | switches the allotments of the node on, or `off` |

### 14.12 Which agent can what

The agents are updated one after the other. One that does not know a field would run the container without it, and say nothing. So such a request is refused with `409` `node-unfit`, and the message
names what is missing. That holds for `PUT` and for `start`, also while the node is away.

| Field of the request | Ability that the agent has to report (section 15.2) |
|---|---|
| `tmpfs`, unless it is empty | `tmpfs` |
| `swapMb`, unless it is 0 | `swap` |
| `processSandbox: true` | `process-sandbox` |
| `keepOnPullFailure: true` | `keep-on-pull-failure` |
| `directories` | none: `directories` of the report |

- **Without `node`** only a node whose agent knows all of it is chosen. When there are nodes that could take the container but for this, the answer is `node-unfit` too, and not `no-space`: to ask for less would not help. The same holds
  when no node at all has an agent that knows `directories`, or `/dev/kvm`. When only some have, and these lack the memory or are away, it is `no-space`, and names them (section 14.10).
- An agent updates itself, so the same request works soon. A request without these fields needs no ability.

### 14.13 Maintenance

A node can have **maintenance windows**: one by hand, from a time until a time or until somebody ends it, and up to 32 that recur on days of the week. While at least one holds, the node is in maintenance.
A machine that is only switched off needs none: it is away, and gets nothing (section 14.3).

| Call | What it does |
|---|---|
| `GET /nodes/api/nodes/<name or id>/maintenance` | the windows, whether one holds and until when, and the containers that one is about. For every reader of section 14 |
| `PUT` of the same path, `{"startsAt": "2026-12-31T22:00:00Z", "until": "4h", "reason": "kernel upgrade", "containers": "stop"}` | sets the window by hand, in the place of the one before. Every field can be left out |
| `DELETE` of the same path | ends it, also before it has started |
| `GET`, `POST` `.../maintenance/schedules` `{"days": ["SAT", "SUN"], "start": "22:00", "end": "06:00", "zone": "Europe/Berlin", "reason": "backups", "containers": "keep"}` | the recurring ones, and another one |
| `DELETE .../maintenance/schedules/<id>` | removes one. It ends when it holds |
| `DELETE .../maintenance/schedules/<id>/occurrence?startedAt=` | ends one that holds for this time only. It starts again when it would anyway |

The writes are for `qits:admin`, `qits:admin-agent`, `qits:desk-admin` and `qits:system`. `GET /nodes/api/nodes` has `maintenance` of each node: what holds now, or `null`.

**When it holds.**

- `startsAt` and `until` are a time or a duration, such as `2h`, `1d` or `PT90M`. `until` as a duration counts from the start of the window, or from now when it has started. Without `startsAt` it starts now; when the present one
  holds already, its start stays, so the same call makes it longer or shorter. The new window replaces all of the old one: give `reason` and `containers` again.
- A recurring window starts on its `days` (none: every day) at `start` and ends at `end`, in the local time of `zone`, so it keeps its hours over daylight saving time. An `end` at or before `start` is on the next day; an equal one makes a whole day. The day is
  the one on which it starts. A time that the clocks leave out in spring is the moment at which they are put forward, and one that they show twice in autumn is one of the two, always the same in a zone.
- **A recurring window that is ended for this time** ends at that moment as it does by the clock: the containers that it has stopped start again, unless another window still holds. `endedAt` of the schedule is that moment, until the end that was planned, and
  `nextStartsAt` is as ever. The same call again changes nothing until then, and answers `200`. A window that does not hold is refused with `409` and `not-holding`. What takes place is always one occurrence, so of a window of whole days on every day only the rest of this day is ended.
  - **`startedAt` says which occurrence is meant.** The schedule has it: when the occurrence started whose hours are now, or `null`. When another one is on by the time the call arrives, the answer is `409` with `other-occurrence`, and nothing is ended. So always give it for what a
    person has seen: of windows that follow one another without a gap, the next one could else be ended just after it started. Without it, the one that holds is ended. When none is on, it is `not-holding`, with or without it.
- A window by hand starts and ends at most ten years from now. One without `until` lasts until somebody ends it.
- **Windows that overlap or follow one another without a gap are one maintenance**, with one start and one end: `until` is when the last one ends. These are the rules of the windows of targets in qits-system.
- It holds by the clock, from the first moment to the last. Nobody has to call, and this service may be down when it starts or ends.

**While it holds:**

- The node gets no new container, starts no stopped one, and makes none anew with more memory. A new generation of a container that runs, with as much memory as before or less, is taken.
- **A container that runs can still get more memory** with `PUT .../memory`, if the node has it free, so that a release that runs there can finish what it does in its container. What it would request anew there waits.
- **Swarm services are not touched** (sections 16 and 17), nor are the relays, the mirror, the cleanup and the updates of the agent (section 12) of the node. A machine that is switched off in the middle of
  an update of its agent holds up those of the others, in a maintenance as ever: `qits nodes update retry --skip`. Swarm goes on starting tasks there. Who needs them away from the machine drains it in its swarm, `docker node update --availability drain <machine>`, and sets it to
  `active` afterwards. A service that can run on that machine only, for a volume or a constraint, is down for that time, or is scaled to 0 before with `PUT /nodes/api/services/<id>/replicas`.
  It gives its memory back meanwhile, and still comes back to what it was, whatever the others have taken of the allotment (section 16.10).
- **What counts against the allotments stays as it is.** Containers that the maintenance stops keep their place, and swarm services count where their tasks are. A request for a swarm service, and `room` of a comparison
  (section 16.7), do not look at a maintenance.

**The refusal** is `no-space`, also when the request names the node or its container has its place there: it is worth to wait. It has `maintenance`, the nodes that can take it once that has ended, the first to end first:

```json
{ "code": "no-space", "message": "no space available: 3000 MiB were asked for, and the most that a fitting node has free is 400 MiB. The node ws-proof is in maintenance until 18:00Z (kernel upgrade)",
  "freeMemoryNeededMb": 3000, "maintenance": [ { "node": {"id": "<node>", "target": "ws-proof"}, "until": "2026-12-29T18:00:00Z", "reason": "kernel upgrade" } ] }
```

- **When to ask again** is as ever: when `freeMemoryMb` of a node that counts is not lower than `freeMemoryNeededMb` (section 14.10). It is `null` during the maintenance and a number right after it, so a reader that does not know `maintenance` neither asks in vain all the time nor gives up. Without the
  stream, ask at `until`, or every few minutes when that is `null`. It can also end sooner.
- `node`, `nodes` and the missing `freeMemoryNeededMb` of an allotment mean what they always do. When the node can never take it, the answer is `node-unfit`, in a maintenance too.
- `maintenance` has each node in maintenance that can take it at all and whose usable memory is enough. Whether so much is free there is not looked at: before the end that helps nobody.
- **The live stream** has `maintenance` in the row of the node, with `since`, `until`, `reason` and `containers`. When it ends, a row without it comes, with `freeMemoryMb`: normally within a second, and within 5 at most.
- **Turns** (section 14.11) that a service has on the node stay, as long as it asks again within 3 minutes as always. Nobody gets a turn because of a maintenance, and whoever gets its memory on another node gives up the one here.

**A service that chooses the node itself** leaves out a node whose `maintenance` is not `null` in `GET /nodes/api/nodes`, or is there in its row of the live stream. In `GET /nodes/api/allotments`, `newPermanentMb` and `newJobMb` are `null` then, as when the
node is away. **`GET /nodes/api/resources` does not tell:** its `freeBytes` and its load are those of the machine, in a maintenance too. Between the look and the request a window can start, so the refusal decides.

**What becomes of the containers that run** is chosen for each window: `keep`, which is the default, or `stop`.

- **`keep`:** they run on. One that ends by itself does not start again before the end, but for what its restart policy does.
- **`stop`:** every container that runs or is on its way there is stopped, as with a stop of section 14.4, within a second of the start. **That includes the desk and the workspaces when they are on this node.** So look before: `running` of `GET .../maintenance` has exactly those that would be stopped now.
- `stoppedByMaintenance` of a container is `true` then, and `stopped` of `GET .../maintenance` has all of them. **When the maintenance ends, these start again, and no others**, with a new generation, also one that somebody has removed from the machine meanwhile, as with `docker container prune`: the first moment without any window, also when only the first of two windows said `stop`.
- **Their place, volumes and memory stay theirs.** Their limits count for the node meanwhile, so nobody else gets that memory, and nothing is checked when they start.
- **What a person does meanwhile counts:** one that is given up is gone, and one that is stopped, although it is stopped already, stays stopped. It cannot be started before the end. Another memory is taken, and counts.
- One that had ended by itself before its node heard of the stop is not started again, and loses `stoppedByMaintenance` and its memory when the node says so. One that had been stopped before was never touched.
- With another PUT, `keep` instead of `stop` starts nothing before the end, and `stop` instead of `keep` stops at once.
- When this service is down at the start or the end, that is done when it is back. After a window that passed meanwhile nothing is done.
- A node that is away does its part when it is back. When it was away until after the end, it never heard of the stop: its containers run on, with the same generation.
- When the node is removed, its windows stay, as they are about the machine. They go when it is deleted.

### 14.14 A node whose health check fails

A node gets no new container while its agent finds that one could not come up there. **What runs goes on**, nothing is stopped, and a swarm service is never touched. It ends by itself with the first report in
which the check passes. There is nothing to set and nothing to end by hand.

| `check` | It fails | It passes again |
|---|---|---|
| `docker` | Docker does not answer: at once when it refuses the connection, after 3 minutes when it only takes too long | with its first answer |
| `disk` | less than 5 GiB are free for Docker's files, about one large image | from 8 GiB on |
| `start` | Docker could not make or start 3 containers of at least two images within 10 minutes, with none in between that started | when one starts, else 10 minutes after the last failure. If the next one fails too, within 10 more minutes, it is the same again at once |

- **Load is no fault.** What takes too long does not count, nor does a pull that fails, a port in use, or a request that Docker finds wrong or that cannot run as it is, as with too little memory for its start. The agent starts no container to try it out. What nobody can measure passes.
- `GET /nodes/api/nodes` has `health` of each node: `null`, or `{"since": "<time>", "reason": "<the problems in one line>", "problems": [{"check": "disk", "problem": "<for people>"}]}`. The row of the node in the live stream has it too, and is without it when all is well;
  `freeMemoryMb` is `null` meanwhile. **A service that chooses the node itself leaves such a node out**, as one in maintenance. More checks can come, so show `reason` and do not decide by `check`.
- **The refusal** is `node-unfit` with the reason when the request names the node, or for a start or a changed request of a container that has its place there: the one that runs stays as it is. (While Docker is silent, a changed request that needs no more memory is taken and waits, as for a node that is away.) Without a name another
  node gets it. When no node is left, it is `no-space`, whose message names the nodes that are left out for this. An unchanged request, `PUT .../memory`, a stop and giving up work as ever.
- An agent that has just started has the same 3 minutes: until Docker has answered or they are over, it sends no report, and what it said last holds. Of another machine that has joined under the name, nothing holds: the node takes nothing new before the first report.
- An agent from before nodes-145 reports only a Docker that does not answer, and does so with the first answer that is late.

## 15. Containers: what the agent calls

These are the calls of the second process, with the signed token, the refusals and the pauses of section 4. It has the key of
the node from the first one's state, and goes through another node as that does (section 13). Its limit of calls is its own (section 4.4).

| Call | Largest body |
|---|---|
| `GET /nodes/api/agent/containers` | the agent refuses an answer of more than 16 MiB, one from before nodes-14 of more than 4 MiB |
| `PUT /nodes/api/agent/containers` | 16 MiB, and 10000 each of containers, volumes, services, volume names and containers of tasks |
| `PUT /nodes/api/agent/containers/<id>/inspect` | 256 KiB |
| `PUT /nodes/api/agent/container-usage` | 16 MiB, 10000 containers |
| `PUT /nodes/api/agent/services/<id>/inspect` | 512 KiB |
| `PUT /nodes/api/agent/container-logs/<question>` | 1 MiB, 1000 lines |
| `PUT /nodes/api/agent/service-comparisons/<question>` | 1 MiB, 10000 changes |

**`PUT /nodes/api/agent/container-usage`** (nodes-146) is what every container of the machine uses, whoever made it: memory, processor and disk, as
amounts only. Schema: `AgentContainersUsage` in `openapi.yml`.

- The agent reads the cgroup v2 files of each running container every 5 s. It sends all of them once a minute: the last reading, the highest one since the last
  report that arrived, and the kernel's own peak. A container that ended is sent at once, with `endedAt` and its last reading, and again until that arrives.
- Totals (`cpuMs`, `disk`, `kills`, `limitHits`, `outOfMemoryEvents`) only grow while a container runs. So a lost report costs detail and no amount. The
  counters of memory go on when the same container starts again; `peakBytes` begins anew.
- `null` is not known, and never 0. `disk` is `null` on ZFS, which does its work outside of the containers' cgroups. Only whole disks are counted, as for
  the machine: the kernel counts what goes through LVM, dm-crypt or md for that device and for the disk below it.
- The times are by the service's clock: the agent adds the difference that a `clock-skew` told it.
- One entry that cannot be (a label over 255 bytes, a figure below 0, a time more than 5 minutes ahead) is left out, and the service's log says so. The
  others are passed on, and the answer is `204`. Only a body that cannot be read, or one over the limits, is a `400`, and the agent drops that report.
- **`live`** (nodes-153): while the wanted list has a `watchUntil` that is ahead, by the service's clock, each reading is sent as well, with all containers and `"live": true`. The report of each minute is sent as
  always and has the highest reading since the one before it, whatever was sent in between.
- The service keeps none of it but the last reading, in memory, for section 14.10.1. It adds whose each container is, as one pair of kind and id, and passes it on to qits-observability:

| Kind | Id | From |
|---|---|---|
| `deployment` | the application | the label `qits.platform.deployments.app-name` |
| `workspace` | `ws-<number>` | the `reference` of qits-workspaces, also with a word behind it. An agent has no container of its own: it is in that of its workspace, maybe with others |
| `release` | the request's part of the reference `<request>-c<number>` | the `reference` of qits-release. One container serves many steps |
| `other` | consumer and reference, the part of the node (`nodes mirror`), or the swarm service | |
| `unknown` | the container's name | no label says whose it is |

- `503` `unavailable`: qits-observability did not take it, and the agent sends it with the next report. One from before nodes-146 refuses the names; that is no
  error for the agent, and the service tries again after 10 minutes. A control service from before nodes-146 answers `404`: the agent goes on trying once a minute.

### 15.1 The wanted list

`GET /nodes/api/agent/containers` works as `GET /nodes/api/agent/peers` does (section 4.2): `ETag`, `If-None-Match`, and
`Prefer: wait=<seconds>` up to 50. The agent saves each good list before it uses it, and begins with the saved one. An agent refuses a list whose
`network.id` is not its own node, as section 2 says for a document that breaks a rule.

| Field | Meaning |
|---|---|
| `version` | `1` |
| `revision` | rises with each change of this node's list. It is another number than that of the peer list |
| `network` | the node's own Docker network for containers. The agent makes it when it is missing |
| `containers` | each with `id`, `generation`, `wanted`, `memoryMb`, `memoryChange` (the number of the request that set this limit; left out by a control service from before nodes-68), `spec` (the request without its secrets) and the sealed secrets |
| `removals` | orphans to remove: `kind` and `id` |
| `logs` | pages of logs that somebody waits for |
| `newSwarm` | `null`, or `{"id": "<uuid>", "subnet": "172.16.0.0/20", "networkSize": 24}`: the node is to become the only manager of a new swarm (section 18.5). Left out by a control service from before nodes-12, and ignored by an agent from before |
| `cleanup` | what the agent looks for by itself, and whether it removes it (section 20). Left out by a control service from before nodes-16: the agent removes nothing then. An agent from before ignores it |
| `mirror` | the mirror of the node (section 23.2). `null` for a node that was never switched |

```json
{ "remove": false, "unusedForSeconds": 86400,
  "imagePrefixes": ["registry.qits.example.org/qits/"], "registryPrefix": "registry.qits.example.org/",
  "networks": ["example-net"] }
```

| Field of `cleanup` | Meaning |
|---|---|
| `remove` | `true`: the agent removes what is due. `false` or missing: it only looks and reports |
| `unusedForSeconds` | how long something has to be unused before it is due, at least 60 |
| `imagePrefixes` | an image is one of this platform when **all** its names begin with one of these |
| `registryPrefix` | how the names of all images begin that came through the registry of this platform, those of others too |
| `networks` | for the acting manager of a swarm: the names and IDs of the networks that the control service needs, `[]` for none. They are those in the definitions of the services of this swarm (also the version before, and the network of a `resolver`), in the requests of containers on any node of the swarm, of all shares (section 19), and of every container on another node of the swarm. `null`: the node acts for no swarm, or another node of the swarm cannot be asked and this agent is from before nodes-106. Left out: a control service from before nodes-74. **With `null` or without it the agent neither looks for networks nor reports any,** also none that it removed before: a control service from before them refuses a report with a `kind` that it does not know |
| `keepNetworks` | `true` when at least one other node of the swarm cannot be asked what its containers use (not joined here, silent, Docker down, or an agent from before nodes-106): the acting manager stops counting unused time for networks and removes none until all other nodes can be asked. Left out when `false` |
| `run` | `{"id": "<uuid>", "remove": true, "unusedForSeconds": 3600}`: a clean-up that somebody asked for (section 20.5), from 600 to 2592000 seconds. Left out without one, and by a control service from before nodes-109. An agent from before ignores it |

`cleanup` is the same for every node but for `networks`, `keepNetworks` and `run`. Another setting changes the `ETag` and not the `revision`, so each agent gets it with its next call, and does nothing again because of it.

**Directories:** `spec.directories` has `source`, `path`, `readOnly` and `create` for each one, and is `[]` for none. The control service has
checked whose they are. The agent checks again that each source lies in `/srv/<one segment>`. It resolves each source before each create
and each start of the container, and refuses a symlink in any part of it.

**Tmpfs, swap, process sandbox, keep on pull failure:** `spec.tmpfs` (each with `path` and `sizeMb`), `spec.swapMb`, `spec.processSandbox` and `spec.keepOnPullFailure` are left out when the request has none of it, so the list of such a container is the same as before
nodes-70, and so is what the agent sends to Docker. A list only has them for an agent that reported the ability.

**What is not in the list is left alone while it runs.** Only `wanted: ended` and `removals` end something. So an empty list, from a
database that was lost, stops nothing. What is stopped and in no list goes with the cleanup, where that removes (section 20). Volumes that are in no list always stay.

**What it does for a container:**

- `running`: it pulls the image, ends an older generation, makes the container and starts it. Each generation is made **once**. What
  was made, has failed or has ended by itself is noted on disk, so that a restart of the agent repeats nothing. With `spec.keepOnPullFailure`,
  if pulling or reading the image fails while an older generation is still running, the old container stays running and is reported under the new
  generation with `pullFailed: true` and `problem` (and transitions to `failed` if the old container exits).
- When a container ended together with its machine or its Docker, it starts the same one again.
- `stopped`: it stops it, also when Docker has started it again by a restart policy.
- `ended`: it stops and removes it. Its volumes stay.
- Another `memoryMb` of the same generation is set while the container runs, with the swap of `spec.swapMb` beside it, a lower one only once it fits (section 14.4). Until then `limitMb` is the larger one, and `problem` says why.
- **A generation on the machine that is newer than the wanted one is left alone**, with a `problem`: the control service has an older database then.

**Labels** on everything that it makes: `qits.nodes.id` (the container's, the volume's or the network's id), and on containers also `qits.nodes.generation`,
`qits.nodes.consumer` and `qits.nodes.secrets` (the names only), on volumes `qits.nodes.volume` and `qits.nodes.consumer`. A container is called `nodes-<id>`, its volumes
`nodes-<id>-<name>`. **What has no `qits.nodes.id` is never touched,** also when it has a name that is needed: the container fails then. Only unused images of this platform are, which have no label (section 20).

**`watchUntil`** is there while somebody looks at what containers use (section 14.10.1). It changes the revision of nothing, and a list that is new only by it is taken like any other.

### 15.2 The report

`PUT /nodes/api/agent/containers`, whole each time: at the start, at once with each change (up to 10 at once, then 5 a second) after a wanted list with a lower `revision` than the last, and every 30 s. The answer is `200` with
`{"inspect": ["<id>"]}`: the containers whose inspect document is missing or old here.

| Field | Meaning |
|---|---|
| `agentVersion` | as in section 4.5 |
| `sealingKey` | the X25519 public key that secrets for this node are sealed with, base64 |
| `revision` | the **applied revision**, see below |
| `docker` | version, role in a swarm, `/dev/kvm` and architecture. `null` while Docker does not answer |
| `containers`, `volumes` | everything on the machine with the label, also what is in no list. Each id once |
| `limitMb`, `limitChange` of a container | the limit that Docker has confirmed for a running one, and the `memoryChange` that set it. The control service counts the last one that it knows while this is `null` and the container is there. `null` when the agent does not know: also between a call to Docker whose answer was lost and the next one that is answered, and after a start of the agent until Docker has answered a change again. What Docker's inspect document shows is not enough, and neither is that the kernel has the same: an older change can still be under way. While a lower limit waits, the agent sends the limit that Docker shows once more to find out. It is `null` too while a raise is under way that a newer list has taken back: with the applied revision of that list, `limitMb` is all that counts. An agent from before nodes-68 leaves both out. `limitChange` alone is refused |
| `directories` | `true`: the agent can mount directories. An agent from before nodes-32 leaves it out, and its node gets no request with directories |
| `abilities` | names of what the agent can do with containers beyond its first versions: `tmpfs`, `swap`, `process-sandbox`, `keep-on-pull-failure` (section 14.12), `cleanup-run` (section 20.5), and `managed-directories` (managed `/srv/<project>/<component>/<name>` container directories and `cache: true` `CACHEDIR.TAG` marking). At most 100, of up to 64 characters; one that the control service does not know means nothing. An agent from before nodes-70 leaves it out |
| `health` | `[{"check": "disk", "problem": "..."}]`: why this machine takes no new containers now (section 14.14), at most 8. Left out when it does, and by an agent from before nodes-145 |
| `memory` | `{"usedBytes": 5443047424, "ownBytes": 1073741824}`: what is in use on the machine, and what the containers of the wanted list use of it. `null`: not measured yet, or not for 2 minutes. An agent from before nodes-64 leaves it out |
| `subnets` | the subnets that the machine uses, see below. An agent from before nodes-12 leaves it out |
| `cleanup` | what is unused on the machine, and what the agent has removed, see below. An agent from before nodes-16 leaves it out |
| `mirror` | how the mirror of the node does (section 23.2). An agent from before nodes-18 leaves it out |

```json
{ "swarmState": "active",
  "swarmRange": { "subnets": ["10.0.0.0/8"], "networkSize": 24 },
  "networks": [ { "name": "bridge", "driver": "bridge", "scope": "local", "subnets": ["172.17.0.0/16"] } ],
  "localNetworks": [ { "interface": "eth0", "subnet": "192.168.188.0/24" } ],
  "newSwarm": { "id": "<uuid>", "state": "done", "problem": null } }
```

| Field of `subnets` | Meaning |
|---|---|
| `swarmState` | Docker's `LocalNodeState` as it came: `inactive`, `pending`, `active`, `error` or `locked`. `null`: it could not be read, or there is no Docker |
| `swarmRange` | only of a manager, else `null`: up to 16 subnets, and the prefix length of the subnet that each network gets. A Docker that names none has its default, `10.0.0.0/8` and 24, which the agent fills in |
| `networks` | every Docker network, up to 1000 with up to 32 subnets each, `[]` for one without. IPv6 too. `[]` on a machine without Docker. `null`: they could not be read |
| `localNetworks` | the IPv4 networks that the machine itself is in, up to 256. `null`: they could not be read |
| `newSwarm` | the last switch that the agent took up, until another one, with `running`, `done` or `failed` and a `problem`. `null`: none |

```json
{ "lookedAt": "2026-12-27T08:00:00Z",
  "found": [ { "kind": "image", "id": "sha256:<id>", "name": "registry.qits.example.org/qits/example:1", "sizeBytes": 734003200, "ownBytes": 209715200,
               "state": "due", "unusedForSeconds": 90000 } ],
  "others": { "mirrored": { "count": 4, "sizeBytes": 1073741824 }, "foreign": { "count": 2, "sizeBytes": 536870912 } },
  "removals": [ { "id": "<uuid>", "kind": "image", "name": "registry.qits.example.org/qits/example:0", "at": "2026-12-27T07:00:00Z",
                  "freedBytes": 209715200, "problem": null } ] }
```

| Field of `cleanup` | Meaning |
|---|---|
| `lookedAt` | when the agent last looked through everything, by its own clock. `null`: not yet |
| `found` | the images of this platform, the stopped containers that nobody knows and, of the acting manager, the networks that an agent made, each once, by `state`, `name` and `id`. At most 1000: of more, those with the largest `ownBytes`. Section 20 has the states and the sizes |
| `others` | how many other images there are, and their sizes: `mirrored`, whose names all begin with `registryPrefix`, and `foreign`, all the rest. **Only numbers: the name of such an image never leaves the machine.** `null`: not known yet |
| `removals` | what was removed or could not be, at most 200, the newest first. `kind` is `image`, `container` or `network`, and `id` a UUID that the agent makes. A thing that cannot be removed keeps its `id`; `at` and `problem` are those of the last try. Once it is removed, `problem` is `null` |
| `run` | how the run that the wanted list names does (section 20.5): `id`, `state` (`running`, `done` or `stopped`), `lookedAt`, `things` (what was due at its look, at most 1000), `removed`, `freedBytes`, `failed` and `problem`. **Left out unless the list names it,** so a control service from before nodes-109 never gets it |

- **`memory`** is measured every 15 s, both numbers **at one moment**: `usedBytes` is `MemTotal` less `MemAvailable`, read before and after the containers, and `ownBytes` the sum of their usage
  without the file cache and the slabs that the kernel can take back. When a container starts or ends meanwhile, or the memory in use moves by more than 64 MiB, the agent measures again, up to three times. A running container
  that is in no list is not in `ownBytes`. When what the rest of the machine uses has changed by 256 MiB, the report comes at once.
- **`cleanup`** is always there, also when nothing was found, and changes only with a look and with a removal. It is taken over also with `docker: null`. A removal that is
  older than 30 days, or more than 5 minutes ahead of the clock of the control service, is left out.
- **With `docker: null` nothing of the containers and volumes is taken over.** Nobody knows then what is there, so nothing counts as gone. `subnets` is
  taken over also then: the local networks are good. A list that is `null` there leaves the last known one as it is.
- **The applied revision** is that of the last list of which everything that had to go is gone: `ended` containers and `removals`. It does not say that
  every container runs. The control service forgets a thing that was given up only when this revision has the change **and** the
  report does not have the thing any more. A volume that is still in use holds the revision back.
- A revision that is higher than any that the control service has made counts as 0: its database is an older one.
- Every call of this process shows that the node is there, also one that waits.
- `400` means that a field breaks its limits. The agent does not repeat the same report.

### 15.3 Inspect documents and logs

- **Inspect:** the agent sends what the last answer asked for, with the header `Inspect-Hash`: the `inspectHash` of its report. Without the
  header the hash is the SHA-256 of the body. `204`, or `404` `unknown-container` when the control service has no report of that
  container. The secret values are `***` by then. What changes without a change of the container is left out: the log of the
  health checks and the commands that run in it.
- **Logs:** each entry of `logs` has `id`, `container`, `cursor` (or `null`) and `limit`. The agent answers with `lines`, `nextCursor` and `problem`.
  `204`, or `404` `unknown-question` when nobody waits any more, which is normal. It answers up to four at a time.

### 15.4 The sealing key

The second process makes an X25519 key pair at its first start and reports the public half. `sealed` in the wanted list is
an anonymous NaCl box for `sealedFor`, base64, with this JSON inside:

```json
{ "secrets": { "TOKEN": "..." }, "registryLogin": { "username": "...", "password": "..." } }
```

- `registryLogin` can be `null`. `sealed` and `sealedFor` are `null` when the request has neither.
- With another key than `sealedFor` the generation fails, and `start` answers `secrets-lost` (section 14.6).
- A key file that cannot be read stops the process. One that is damaged is replaced, and the log says that containers with
  secrets have to be requested again.

## 16. Swarm services: what a consumer calls

A consumer such as qits-deployments sends the complete definition of a service and names the swarm. One manager of that swarm, the
**acting manager**, creates, updates or removes it. The calls are in `docs/openapi.yml` under "Services", with every field and limit.

| Call | What it does |
|---|---|
| `PUT /nodes/api/services/<id>` | requests a service, or its next version |
| `GET /nodes/api/services/<id>` | shows it, with its tasks, the last result and `docker service inspect` |
| `GET /nodes/api/services?swarm=&consumer=` | shows all, without inspect documents, tasks and logs |
| `GET /nodes/api/services/<id>/results?deployment=` | the results of its last 20 generations, the newest first. The live stream (section 14.10) tells of the present one at once |
| `POST /nodes/api/services/comparison` | says what a definition would change, and changes nothing: section 16.7 |
| `POST /nodes/api/services/<id>/rollback` `{"deployment": "..."}` | puts the version before back: section 16.8 |
| `POST /nodes/api/services/<id>/restart` `{"deployment": "..."}` | replaces its tasks, one after the other |
| `PUT /nodes/api/services/<id>/replicas` `{"replicas": 2, "deployment": "..."}` | scales it, also to 0 |
| `DELETE /nodes/api/services/<id>` | removes it |
| `POST /nodes/api/services/<id>/takeover` | takes over a service that somebody else started: section 16.5 |
| `POST /nodes/api/services/<id>/handback` | leaves it alone again: section 16.5 |
| `GET /nodes/api/swarms` | the swarms: nodes, acting manager, DNS servers, and services that nobody has taken over, with what Swarm has of them (section 16.3) |
| `GET /nodes/api/swarms/<swarm>/volumes?name=` | the nodes of the swarm that have a volume of this name |

The roles are those of section 14: five may read, and only `qits:admin`, `qits:admin-agent` and `qits:desk-admin` may change something.
`<swarm>` is the id that Docker gives the swarm, or the target name of a node that is a manager in it.

### 16.1 Requesting one

```json
{ "consumer": "qits-deployments", "swarm": "node-d", "name": "dev-example", "deployment": "7c1c...", "replicas": 1,
  "image": "registry.example.org/example:1", "memoryMb": 256, "init": true,
  "environment": { "LOG_LEVEL": "info", "VERSION": "abc" }, "secrets": { "TOKEN": "..." },
  "labels": { "app": "example" }, "containerLabels": { "deployment": "7c1c..." },
  "networks": [ { "name": "example-net", "aliases": ["example"], "create": { "encrypted": true, "subnet": "10.231.0.0/20", "labels": {} } } ],
  "dns": { "resolver": { "service": "dev-dns", "network": "example-net" } },
  "health": { "command": "curl -fsS http://localhost:8080/ready || exit 1", "intervalSeconds": 3, "retries": 3, "startPeriodSeconds": 60 },
  "update": { "order": "start-first", "monitorSeconds": 60 }, "stopGraceSeconds": 10,
  "volumes": [ { "name": "example-data", "path": "/data" } ],
  "secretFiles": [ { "secret": "example-tls-1-key", "path": "tls.key", "content": "...", "mode": 288, "labels": {} } ],
  "volatile": { "environment": ["VERSION"], "containerLabels": ["deployment"] } }
```

- **The caller chooses the id,** a new random UUID, and stores it before the call, as with containers. The same request again changes nothing
  and answers `200`, **also after it has failed**: a lost answer never starts a broken version again. Another `registryLogin` alone is
  no other request.
- **The definition is complete.** What it does not state, the service has no longer after the update. That holds for environment, mounts, ports,
  networks, limits and labels alike.
- **`deployment`** is the caller's own word for this version. The result has it. Another `deployment` makes another request, so that is how a
  version is tried again on purpose.
- **A deployment is decided once.** When the definition of this `deployment` has a result other than `pending`, another request with it changes nothing, whatever else it says: no new generation, the stored definition stays,
  and the answer is `200` with the service as it is. So a caller that lost the result, or that builds its definition from what it finds and says it in other words the next time, never starts a version again that was rolled back.
  - **The result** is `result` of the answer while that generation is the present one, and in any case the newest one with the operation `deploy` and no `returnsTo` in `results?deployment=`. Read it there before you ask again.
  - `superseded` is a result too, but it counts only when the deployment has no other one: nobody began that request. Those of a takeover, a restart, a change of `replicas` and a rollback (section 16.8) decide nothing about a definition with the same word.
  - **One exception:** the last deployment that was `healthy` is taken again while the newest definition of the service is `failed`. That is how a consumer puts back what ran, by its own name. If it fails then, that is its result.
    An older one that was `healthy` is not taken again: request its definition with another `deployment`.
    After a rollback that got `healthy` (section 16.8) there can be two: the last one that was requested and was `healthy`, and the one whose definition the rollback put back.
  - The memory of it is that of the results: the last 20 generations of the service, and nothing once the service is removed or handed back.
  - While the result is `pending`, another definition with the same `deployment` is a new request, as with any other: it overtakes one that has not begun, and gets `update-running` after that.
- Each request that changes something, each restart and each change of `replicas` is a new **generation** with one **result**.
- **After a change of `replicas`** both the old and the new number count as the same request, as with the memory of a container.
- **`deployment` of a restart or a change of `replicas`** can be left out. With it, the same call again changes nothing while it is the last one. Without
  it, each restart is a new one, and the present number of `replicas` changes nothing.
- `replicas` has to be there: a request without it is refused, and does not mean 0. Labels that begin with `qits.nodes.` are refused.
- A request has at most 512 KiB.
- `name` is the service's name in Docker and never changes: Docker cannot rename one. It has 1 to 63 letters, digits, `-` and `_`, with a letter or a digit
  at both ends. Docker takes no dot.
- **Networks:** each has to be there, or has `create`: then the agent makes it, an attachable overlay. One that is there is used as it is, so its subnet, encryption and labels are those of the first request.
  A network that an agent made goes by itself once nothing has needed it for a day (section 20.1). One of somebody else never does.
- **`dns`** is `{"servers": [...]}` or a `resolver`: the address of that service in that network, followed by the DNS servers of the acting manager's
  machine. While they cannot be found, an update keeps the servers that the service has. A new service gets none when the resolver is not there, and fails when only the
  machine's servers are missing.
- **`secretFiles`** are Docker secrets, below `/run/secrets/`. The agent makes one that is missing. One that is there under this name is used
  as it is, so new content needs a new name; `labels` are for one that it makes. The agent removes a secret that it made once no service uses it. It is then at least 5 minutes old; and in a swarm of several managers those of the very last service can stay until there is another service.
  **`content` can be left out** for a secret that is there already. When it is not, the version fails with `not-found`, and `problem` names the secret.
- **`volatile`** names variables and container labels that differ in every version and mean nothing to the program. When a new version differs only in
  them, and its image has the same content as the running one, **the tasks run on** and only the labels of the service change. The result is `healthy` with `kept: true`.
- **What means the same to Docker replaces no task.** The numbers of `health` that a service leaves out are Docker's defaults, as are those of its other fields, and the agent
  keeps the specification that the tasks run with when nothing but its wording differs. So a service that was taken over and is defined as it is keeps its tasks: `kept` is `true`.
- **When the registry does not give the image,** as while it is away, also after three tries in 25 s, and the node of the acting manager has an image of this name, the version is made with that one, and the result says
  `imageLocal: true`. An image that the registry says it does not have is still `image-missing`.
- **`directories`** are managed host directories under `/srv/<project>/<component>/<name>`. Cross-project deployers (`<env>-qits-deployments-goservice`) and human admin writers may specify any valid `project` and `component` slugs; ordinary service callers are locked to their token's `service_project` (`403 directory-refused` otherwise) and default `project` to it when omitted. `component` is required whenever `directories` is non-empty. Two active services in the same swarm cannot mount the same resolved directory unless both set `shared: true` (`409 directory-in-use`). `binds` refuse `/srv` and any path with fewer than three segments below `/srv` (`403 directory-refused`).
- **Updates** replace one task after the other and are rolled back by Swarm when the new one does not get healthy.

| Status | Code | Meaning |
|---|---|---|
| `400` | `invalid-request` | the message names the field, and never shows the value of a secret |
| `403` | `directory-refused` | the request names a `project` or `/srv` bind that the caller may not mount, or a `/srv` bind with fewer than three segments below `/srv` |
| `404` | `unknown-service`, `unknown-swarm`, `unknown-node` | there is none. A service is also unknown when it was removed |
| `409` | `update-running` | the generation before has no result yet. One that has not begun is overtaken by a new definition, but not by a restart or a scale. A takeover is never overtaken. Ask again when it has a result |
| `409` | `name-taken`, `name-fixed` | another service here has the name in this swarm; the name or the swarm of a service cannot change. Also `name-fixed`: its takeover failed, so it has no name |
| `409` | `too-large` | the definitions of the services in this swarm are together larger than 12 MiB |
| `409` | `swarm-away` | only for a request with secrets, when no manager of the swarm ever reported a key for them |
| `409` | `no-space` | the allotment of the service that requests it has no room for it: section 16.10 |
| `409` | `no-memory-limit` | the service has no `memoryMb` and needs one there: section 16.10. To wait does not help |
| `409` | `directory-in-use` | another active service in this swarm mounts the same `/srv/<project>/<component>/<name>` directory without both setting `shared: true` |
| `409` | `agent-too-old` | the acting manager's agent lacks `service-directories` |
| `409` | `ended` | the service is being removed or handed back. After a removal take a new id |

`400` is also the answer when `node` is known and not in the swarm. `DELETE` and `handback` answer `202` while the manager has not confirmed it, and `204` when
no manager had heard of the service yet: it is unknown at once then.

### 16.2 The result

`result` belongs to one generation, and stays what it is once it is not `pending`:

| `outcome` | Meaning |
|---|---|
| `pending` | not begun, or not decided yet |
| `healthy` | all tasks run this version, and are healthy where it has a health check. `kept` says that they are the old ones |
| `rolled-back` | Swarm has put the version before back. That one runs, and has for `update.monitorSeconds` |
| `failed` | it was not applied, or did not get healthy in time. `problem` says why. What there is of it stays |
| `superseded` | the next request came before this one was begun |

- **`reason`** is for programs: `image-missing`, `registry-refused`, `pull-failed`, `secrets-lost`, `not-found`, `refused` (by Docker), `unhealthy`, `timeout`, or null.
- **`healthySince`** is since when all tasks run this version and are healthy, also while the outcome is `pending` because Swarm still watches them for `update.monitorSeconds`. A consumer that waits only
  for the program to serve need not wait for `healthy`. It can become null again: a version that fails while it is watched is rolled back. It is null after `rolled-back` and `failed`.
- **`returnsTo`** is the generation whose definition this one put back: section 16.8.
- **`failedTasks`** has up to 3, the newest first: node, state, error, exit code, and `log`, the end of its output, up to 6 KiB.
- **A version is tried once.** After `rolled-back` or `failed` nothing is tried again until somebody sends another request.
- It is stored here, so a consumer that was restarted still finds it. `timeoutSeconds` (180) is the time for one task. Each further replica adds the time that its health
  check may take. When Swarm is rolling back at that moment, the agent waits as long once more.
- **What Swarm says of its rollback is not the result.** It pauses it at the first task of the old version that fails, and still starts tasks again. And it can say `rollback_completed` while a task of the old
  version is only starting, or never starts. So the agent goes on watching for the same time. The result is `rolled-back` once all tasks of the old version have run for `update.monitorSeconds`: at once when they ran
  all along. When the time is over without that, it is `failed` with the reason `unhealthy`, and `problem` says that the old version did not come back either, with the state and the error of
  its task. When Swarm itself is not done with its rollback by then, the reason is `timeout`. An old version that runs at the end of that time, but not for long enough yet, gets up to
  `update.monitorSeconds` more, once, and 10 seconds on top while Swarm still watches it (`rollback_started`). Until then it is `pending`. One that does not run gets no more time.
  `failedTasks` are those of the new version with their logs, also when Swarm has forgotten them, or a log cannot be read any more, by the time of the result; only an agent that was restarted in
  between has no more than what Swarm still has.

### 16.3 What a service shows

`wanted` is `running`, `ended` or `released`. `state` is what is:

| `state` | Meaning |
|---|---|
| `waiting` | the acting manager has not taken this generation over yet |
| `pulling` | it gets the image |
| `updating`, `rolling-back` | Swarm replaces the tasks, or puts the old version back |
| `running` | as many tasks run as are wanted. After a rollback too: look at `result` |
| `degraded` | fewer do |
| `stopped` | 0 are wanted |
| `gone` | there is none in Swarm |
| `ending` | it is removed or handed back, and the manager has not confirmed it |
| `swarm-away` | no manager has called for 60 s. `lastState` is the state of before. The service most probably runs |

- **`tasks`:** those that are wanted and the last ones that failed or ended with exit code 0 (`complete`), at most 5 of these together: node, state, error, image, container, and from the agent of the task's node health,
  exit code and whether the memory ran out. There is no `docker inspect` of a task's container here.
- **`inspect`** is `docker service inspect`. The values of `secrets` are `***`, also for an orphan, as a label has their names. Of a service without
  that label, such as one just taken over, **every** value of the environment is `***`.

**`live` is what Swarm has of a service now,** also in `GET /nodes/api/services`, and for each of `unmanaged` in `GET /nodes/api/swarms`:

```json
{ "labels": { "qits.platform.deployments.application": "<env>:example" }, "image": "registry.qits.example.org/qits/example:1@sha256:<digest>", "replicas": 1,
  "ports": [ { "published": 443, "target": 8443, "protocol": "tcp", "mode": "host" } ],
  "networks": [ { "name": "example-net", "address": "10.0.3.2" } ], "dns": ["10.231.0.5"], "updatedAt": "2026-12-28T10:00:00.123456Z" }
```

- **It is of no generation.** While an update runs it is the new version, after a rollback the old one with its labels, and it is there before a new request is taken up. `image` beside it is that of the definition.
- `labels` are only those that begin with `qits.platform.deployments.`. **There is no environment in it, not even a name, no command and no other label.** `mounts` lists the volume and bind mounts (`type`, `source`, `target`, `readOnly`) reported by agents with `service-directories` (omitted by older agents). `directories` on `Service` exposes the resolved managed directories of the last definition.
- `replicas` is null for a global service. `published` is null when Docker chose the port and does not say it. The `name` of a network is null when it could not be read: the service has it all the same.
  `address` is the virtual address of the service there, null when it has none or not yet.
- **`live: null` means not known,** never that there is nothing: the agent is from before nodes-74, or it is more than 16 KiB of JSON, of which nothing is cut. A service is never left out for that.
- A change in Docker is there within 5 s.
- **`liveAt` of the swarm says how old it is:** when the acting manager last reported what Swarm has, by the clock of the control service. While Swarm does not answer or the node is away, the last facts stay and
  `liveAt` stands still. `away` does not say it: an agent calls also while its Swarm is silent. Null: never, or an agent from before.
- **`changedAt` of each of `nodes`** in `GET /nodes/api/swarms` is Docker's `UpdatedAt`: when anything of that machine changed, as when it was away and is there again. So the end of a task by a restart of its machine
  is told apart from a crash. Null: not known.

### 16.4 Where it runs

Swarm places the tasks. **A service with a volume, a bind mount, or a managed directory stays on one node,** by a placement constraint that the agent adds: the node that it is pinned to already,
or the one where it runs, or `node` of the request, or the only one that has all its volumes, or, when no node has one, the acting manager's. When several have
them and nothing decides, it fails and says so. Swarm does not look at the memory. What the allotments of the nodes say to it is in section 16.10.

**When a service disappears** that was `healthy` in its last definition, the agent creates it again. One whose last definition failed stays `gone`. What
somebody changes with Docker by hand stays until the next generation.

### 16.5 One writer: taking over and handing back

**The agent touches only what has the label `qits.nodes.id`.** So nothing changes for the services of others until somebody takes them over, one by one:

- `GET /nodes/api/swarms` has them in `unmanaged`: those with the label `qits.platform.deployments.application`, with its value, their name and image, and `live` (section 16.3).
- `takeover` with `{"consumer", "swarm", "application"}` and a new id (the same call again changes nothing): the agent adds its labels to the service, in an update that changes nothing else and
  restarts nothing. It waits for an update that is running, and shows the service as it is meanwhile, with the reason in `problem`. The result is `healthy` then, and `name` is the service's.
- **From then on only this service here changes it.** A definition comes with the first `PUT`, with the same `name`. Restart and scale need none.
- **A takeover that failed** is not tried again. Hand it back, and take the service over with a new id.
- `handback` takes the labels off again, which restarts nothing either, and the service is unknown here. While Swarm updates the service it waits: the state is `ending`, and `problem` says what it waits for. An
  update whose new task cannot start never ends, and with it this waiting: give the service the old image as below, and the handback goes on.
- **The way back by hand, without this service here, is `docker service update --image <old image> <name>`.** `docker service rollback` is not: it goes back by one update, and right after a takeover that is the
  one that brought the labels of this service here. So it takes only them away, and the image stays.
- **Somebody else can still change it in Docker.** When its image is not the one that the agent gave it, `problem` says so, with both images. `image` in the answer stays that of the definition. Nothing is
  changed back by itself: the next definition does that. When it happens while a new version comes, that one is `failed` with `refused`.
- A request for a name that a service without the label has is `failed` with `refused`: take it over first.

### 16.6 When something is away

- **While the control service is away, the services run on.** A generation that has begun is finished, and its result reported later. So the control
  service updates itself this way.
- **The acting manager stays the same** while it calls. When it has been away for 4 minutes and another manager of the swarm is there, that one takes over. A manager that has not heard
  from the control service for 2 minutes changes nothing, unless it is the only one of its swarm: two must not do the same work.
- Secrets are sealed for each manager that is known when the request comes. One that joins later answers `secrets-lost` for a version that has not begun.
- **When no node is in the swarm any more,** as after it was dissolved, nobody can confirm anything: `DELETE` and `handback` answer `204` then.
- **A service with the label and without a request is an orphan** (section 14.7), of the kind `service`, at the acting manager. It is never removed by itself. After a lost database the consumer requests it
  again with its old id.

### 16.7 What a definition would change

`POST /nodes/api/services/comparison` takes the same body as `PUT /nodes/api/services/<id>`, needs the same roles, and answers within 20 s:

```json
{ "swarm": "<swarm id>", "name": "dev-example", "service": "<uuid>", "found": true, "replacesTasks": true, "problem": null,
  "room": { "free": true, "code": null, "message": null, "node": null },
  "changes": [ { "field": "health.timeoutSeconds", "name": null, "change": "changed", "replacesTasks": true },
    { "field": "environment", "name": "VERSION", "change": "changed", "replacesTasks": false } ],
  "problems": ["the secret example-tls-2-key is not there, and the request has no content for it"] }
```

- **Nothing changes:** no generation, no pull, no network and no secret is made. The acting manager compares the definition with what Docker has under this name, also when nobody has taken that service
  over yet: `service` is null then.
- **It has the names of fields, never a value,** neither of the environment nor of a label or a secret. `field` is as in the request, and `name` says which entry of it. What no request can say begins with `docker.`
  and is the path in Docker's specification: the service would lose it.
- **`replacesTasks`** of the whole says whether the tasks that run now would be replaced. With `false` they run on, also when `changes` is not empty.
- **`problems`** are what would let the definition fail now, and what could not be seen. An image that is not on the node of the acting manager is not pulled for this, so whether it has the same content is not known, and
  it counts as another one.
- **A port of the machine with `start-first`** is in `problems` when the tasks take each node where one can run, as with a single node: the new task waits for the port that the old one has until the time is over.
  The first definition of a service works, and so does one that replaces no tasks, but no update after it.
- **`added docker.RollbackConfig.Monitor`, or `changed`, is harmless.** A service that comes from elsewhere shows it although its definition says the same: this service here always writes down how long Swarm
  watches a rollback, and Docker's own value is 5 s. No task is replaced for it.
- **`room`** says whether the allotments would let the request in now (section 16.10). When not, `code`, `message` and `node` are those of the refusal, `no-space` or `no-memory-limit`:

```json
"room": { "free": true, "code": null, "message": null, "node": null }
"room": { "free": false, "code": "no-space", "message": "no space available: 512 MiB were asked for on the node ubuntu, ...", "node": "<node id>" }
```

  - **A missing `room`, or null, means not known:** an older version of this service leaves it out. An error instead of a comparison says nothing about it either.
  - **Ask before you remove something that the new service replaces,** and name that in the query: `POST /nodes/api/services/comparison?replaces=dev-example-old,qits_example`. These are names in Docker of services of the same
    swarm, with commas between them and no spaces. Their memory is left out of the count. A name that nobody has, or whose service counts for nobody, such as one started by hand with Docker, changes nothing, so it can always be named.
    An older version ignores the query.
  - No id is needed. A service that has the `name` here, or an orphan with it, is taken to be the one that is requested, with what it may always have. One that is being removed counts as named in `replaces`. **When it is to go and a new one with another id takes its name, put the name into
    `replaces` as well:** the new one has nothing of the old one.
  - It is for the service that asks, by its token, or for the one that the service is of already. For a person who asks about a new one it is always free, as for the request itself.
  - Nothing is reserved. Between the answer and the request somebody else of the same allotment can take the room, and what is removed counts until its tasks are gone. `update-running`, `name-taken` and the like are not in it.
- `problem` says why there is no comparison. `found` and `replacesTasks` are null then: not known is not the same as no.

| Status | Code | Meaning |
|---|---|---|
| `409` | `agent-too-old` | the agent of the acting manager cannot do it yet. It updates itself |
| `503` | `node-away` | the acting manager has not called for 60 s, or there is none |
| `504` | `no-answer` | it did not answer in time. Several questions to one manager are asked one after the other |

### 16.8 Back to the version before

`POST /nodes/api/services/<id>/rollback` requests the last definition again that was `healthy` before the present one. `versionBefore` of the service says which that is: its generation, `deployment` and image.

- It is a new generation with the operation `deploy` and a result of its own, whose `returnsTo` is the generation that brought the definition. Its secrets are kept sealed for this, so nobody has to send them, and the
  Docker secrets of the version before are not removed as long as it can be put back.
- **`deployment`** can be left out. With it, the same call again changes nothing.
- **There is one step back.** Once the version before is healthy again, `versionBefore` is null, and another call answers `409` with `no-version-before`. The version that was left does not come back by this call: request it, with a new `deployment`.
- A definition that failed is never the version before. One that differed only in its `deployment`, its `volatile` values and the name of an image with the same content is the same version.
- While the present generation is pending, the answer is `409` with `update-running`, also while Swarm still watches tasks that are healthy.
- **A service that was only taken over has none,** as nobody has told this service its definition. Neither has one after the first definition.
- `replicas` are those that the version had last.

### 16.9 Which agent can what

The agents are updated one after the other. `abilities` in `GET /nodes/api/swarms` are those of the acting manager's agent:

| Ability | Without it |
|---|---|
| `compare` | a comparison is refused with `agent-too-old` |
| `image-here` | a version fails with `registry-refused` or `pull-failed` while the registry is away, and `imageLocal` is always null |
| `healthy-since` | `healthySince` is always null, which does not say that the tasks are not healthy |
| `live` | `live`, `liveAt` and `changedAt` are null, tasks that ended with exit code 0 are missing, and no network is removed |
| `service-directories` | requests with `directories` are refused with `agent-too-old`, and `live.mounts` is omitted |
| `existing-secret` | a secret file without content works when the secret is there. When it is not, the version fails too, with another `reason` |

A rollback needs no ability. An older agent can have removed a Docker secret of the version before: it is made again from the content that is kept sealed.

### 16.10 Their memory

The tasks of a swarm service are permanent, and count against the allotment (section 14.11) of the service that it is of: of the subject that first defined it or took it over, as in the live stream. For the
services of the platform that is `dev-qits-deployments-goservice`. One that only people have requested or taken over counts for nobody and is never refused for memory, as with containers.

**They count for the allotment and for nothing else.** `freeMemoryMb`, `containerMemory` and the place of a container are as before: what the tasks use is measured there, in `othersBytes`, and their limits would count it twice.
So a service is not refused because little is free on the machine either, as before.

**What counts, and where.** Each task counts with the whole `memoryMb` of its service, on the node on which it is:

| Case | What counts |
|---|---|
| Accepted, and Swarm has not chosen a machine | from the answer on, where it can start: the machine of its data, as section 16.4 says, else **each** machine of the swarm that is `ready` and `active`, until Swarm has chosen one |
| Several replicas | each one. Of those without a machine, each machine that can take them counts its even share, rounded up: 1 of 3 on each of three, 2 of 4 on each of two |
| An update, also with the new copy first | the two copies of one task count once on a machine. On two machines each has one |
| An update with other replicas or another `memoryMb` | on each node what takes more there, the version before or the new one, until the new one is `healthy`: Swarm may put the one before back |
| Rolled back or failed | what Docker has: the limit in its inspect document, and its number of tasks |
| Missing in Swarm | one that ran before keeps its memory, as it is made again. A new one whose first version failed and that Swarm does not have takes none |
| 0 replicas | nothing, once the tasks are gone. It can come back at any time, see below |
| Being removed or handed back | its tasks, until they are gone or it is handed back |
| Taken over, not defined yet | its tasks, with the limit that Docker has. Until its inspect document is here it is one without a limit |
| Global, which can only be taken over | one task on each machine that has one |
| No limit | 0, and it is in `servicesWithoutLimit` |
| Its node or its swarm is away | as it was reported last |
| Not taken over, as those that qits-deployments runs with Docker itself, and orphans | nothing: like all else on the machine they are only measured |
| On a machine of the swarm that is no node here | nothing |

**What is refused.** Only a request for a definition and one for more replicas, and only on a node whose allotments are switched on. **While none is, nothing is refused for memory.** Nothing that runs is ever stopped or made smaller.

- **Never refused:** a restart, a rollback (section 16.8), a takeover, and a definition or a number of replicas that is no larger than one of these. Replicas and `memoryMb` are always compared together: who ran 4 x 100 MiB
  and then 1 x 1000 MiB has not run 4 x 1000 MiB.
  - what the service runs with now;
  - its last accepted definition, also when that failed;
  - **what it once ran healthy with.** So an older version can be put back with a `PUT`, and a service that was scaled to 0 comes back. This holds for the last 20 generations, which are those with a result
    (section 16.2); each definition, restart and scale is one. The version before (section 16.8) counts longer than that. Generations that ended before this service knew this rule are not known, only the version before is.
  So a lower allotment, or none, holds up no release and no repair. 
  **So the use can stay above the allotment for good.** What comes back is let in whatever the others have, also a size from the time when the allotments of the node were off, and also when several services come
  back from 0 one after the other. Nothing brings the use down again by itself. **The sign of it is `usedMb` above `allottedMb`** in the row of the service: give it more, or make its services smaller.
- **The first limit** of a service may be any, as long as it has none now and, as far as its history is kept, never ran with one. After that, a time without a limit only lets it go back to no limit.
- **An orphan that is requested again** with its id may be as large as it is in Docker.
- **Refused with `no-space`:** what is more than that, when one of the machines where the tasks can start has no room for its share. Swarm chooses among them, and this service cannot tell it where the memory is.
  `node` is that machine. There is no `freeMemoryNeededMb`: no free memory helps. The request works once the allotment is larger, or the services and containers of the same service take less.
- **Refused with `no-memory-limit`:** a new service without `memoryMb`, a definition that takes the limit away, and more replicas of one without a limit.
- `update-running`, `name-taken` and the other answers come first. A refused request changes nothing, so the version before runs on. The same request again is answered as ever, whatever is left.
- **To know it before,** ask for a comparison: its `room` is the answer that the request would get (section 16.7).

```
no space available: 512 MiB were asked for on the node ubuntu, for 1 of the tasks of dev-example, and the most that dev-qits-deployments-goservice can have there for it is 300 MiB.
Its allotment there is the reason: 60 %, which is 8000 MiB, and its other containers and services have 7700 MiB of it
no space available: 512 MiB were asked for on the node ubuntu, for 1 of the tasks of dev-example, and the most that dev-qits-deployments-goservice can have there for it is 0 MiB.
The service has no allotment on that node
the service dev-example has no memory limit, and needs one on the node ubuntu, where the allotments decide what dev-qits-deployments-goservice gets: set memoryMb
```

**A core service is never refused for memory,** neither with `no-space` nor with `no-memory-limit`, whatever it asks for, also when it is new. It counts as every other. These are the gateway, qits-idp, qits-dns, the Postgres, qits-deployments and
this service: without them nobody could repair anything. A service is one when both are true:

- **its name in Docker** is in the setting `QITS_NODES_CORE_SERVICES` of this service. By default these are `qits-gateway`, `qits-idp-goservice`, `qits-dns`, `qits-oci-postgresql-private`, `qits-deployments-goservice` and `nodes-control`, each
  with the environment before it, as `dev-qits-dns`. When one of them gets another name, change the setting first;
- **it is of `<environment>-qits-deployments-goservice`**, by the token. So another service that uses such a name, in another swarm too, gains nothing. No request can say that a service is a core one.

**Before the allotments of a node with swarm services are switched on,** give the service that they are of a percentage there, and read `usedMb` of its row: with less than that, no service there can grow and no new one comes.

- `abilities` of a swarm lists what its acting manager can do beyond the first version: `compare` (`compareService`), `existing-secret`, `healthy-since`, `image-here`, `live`, `service-logs` (`getServiceLogs`).

### 16.10 Logs of a running service: `GET /nodes/api/services/<id>/logs`

Asks the acting manager of the service's swarm for the end of the log of its tasks (on whichever node of the swarm each task runs), up to 20 s. `Cache-Control: no-store`. Roles: `readers`.

- Query parameters: `task` (optional Swarm task ID; omitted reads each active running task with a container, up to 10, falling back to up to 3 most recent ended tasks with a container), `limit` (1 to 200, default 200 lines per task).
- Response `200`: `{"tasks": [{"id", "slot", "node", "state", "problem"}], "lines": [{"at", "task", "slot", "node", "stream", "text"}], "problem": null}`. Lines are sorted stably by `at` ascending; secret values are redacted by the agent before leaving the manager.
- Refusals: `400 invalid-request`, `404 unknown-service`, `409 ended`, `409 agent-too-old`, `503 node-away`, `504 no-answer`.

## 17. Swarm services: what the agent calls

The wanted list and the report of section 15 have these fields more. An agent from before does not send `volumeNames`, and gets no `services`.

### 17.1 In the wanted list

`services`, `[]` for every node but the acting manager:

```json
{ "id": "<uuid>", "generation": 4, "operation": "deploy", "wanted": "running", "consumer": "qits-deployments", "name": "dev-example",
  "application": null, "replicas": 1, "settled": false, "begun": false, "recreate": false, "dataNodes": ["<swarm node id>"],
  "definition": { }, "secretNames": ["TOKEN"], "sealed": "<base64>", "sealedFor": "<key>" }
```

- `operation` is `deploy`, `restart`, `scale` or `takeover`. `definition` is the request without its secrets, `node` as a swarm node id, or null before the first one. `application` is only for a takeover, and `name` is null
  until that is done.
- `definition` has every field of the request but `registryLogin`, `secrets` and the `content` of `secretFiles`. What was left out is `null`, `[]` or `{}`, and the defaults are filled in.
  Its `replicas` are the present ones, and its `swarm` is Docker's id: an agent in another swarm must not use it. `replicas` of the entry is `null` until a takeover is done.
- `settled`: the control service has the result. The agent never applies such a generation, but for `recreate`: the definition is a good one, and the service is made again when it is gone.
- `begun`: some manager reported that it had begun. One that finds a lower generation then, and no update that runs, reports `rolled-back`.
- `dataNodes` are the swarm nodes that have all the volumes of the definition.
- `sealed` has `{"secrets": {}, "registryLogin": null, "files": {"<secret>": "<content>"}}`, for this node's key. It is `null` when the request has none of
  them, and when it was not sealed for this node: `secretNames` or `secretFiles` of the definition are not empty then.
- `removals` can have the kind `service`.
- `existing: true` of a file in `secretFiles`: the request had no content, so the secret has to be there. Left out, there was one.
- `keepSecrets` are Docker secrets that the definition does not name and that stay all the same, for a rollback. Left out: none.

`comparisons` has the definitions that somebody waits to have compared, each `{"id": "...", "service": {...}}`, where `service` is like an entry of `services`, for the generation that is there. It is left out when there are none, and
only comes to an agent with the ability `compare`, one at a time. The answer is `PUT /nodes/api/agent/service-comparisons/<id>`, up to 1 MiB, with `found`, `changes`, `replacesTasks`, `problems` and `problem` as in section 16.7.
`404` with `unknown-question`: nobody waits any more.

`serviceLogs` has questions about the end of a service's log, each `{"id": "...", "service": "<uuid>", "task": "<task id or null>", "limit": 200}`. It is left out when there are none, and only comes to an agent with the ability `service-logs`. The answer is `PUT /nodes/api/agent/service-logs/<id>`, up to 1 MiB, with `tasks` (`id`, `slot`, `nodeId`, `state`, `problem`), `lines` (`at`, `task`, `slot`, `nodeId`, `stream`, `text`) and `problem`. `404` with `unknown-question`: nobody waits any more.

**What the agent does** is one thing after the other for each service, and it finishes what it has begun:

- **Labels of the service only, never of its tasks:** `qits.nodes.id`, `qits.nodes.generation`, `qits.nodes.consumer`, `qits.nodes.secrets`. The runner of containers would take a task with the
  label for one of its own.
- It notes on its disk that a generation begins, before it tells Docker, and the result.
- `restart`, `scale` and `takeover` send Docker's own document back with nothing changed but what they are for.
- A generation in Docker that is newer than the wanted one is left alone, with a `problem`.
- Networks and secrets that it makes have `qits.nodes.id` too, a UUID made of the swarm's id and the name.

### 17.2 In the report

| Field | Meaning |
|---|---|
| `docker.swarmNodeId` | the id of this node in its swarm, or null |
| `volumeNames` | the names of all volumes, without those that Docker named itself. `[]` outside of a swarm. Left out, the agent is one from before, and its node gets no services |
| `containerNetworks` | the names and IDs of all networks that any container of this node has, running or not, without Docker's built-in ones (`bridge`, `host`, `none`, `default`, `container:*`). `[]` outside of a swarm. Left out by an agent from before nodes-106 |
| `taskContainers` | the containers of Swarm's tasks on this node: `id`, `task`, `state`, `health`, `exitCode`, `outOfMemory` |
| `swarm` | null, but on a manager: see below |

```json
{ "id": "<swarm id>", "managers": 1, "nodes": [ { "id": "...", "hostname": "...", "role": "manager", "state": "ready", "availability": "active", "changedAt": "..." } ],
  "upstreamDns": ["192.0.2.53"], "revision": 12,
  "unmanaged": [ { "name": "dev-other", "application": "<env>:other", "image": "...", "live": { } } ],
  "services": [ { "id": "<uuid>", "name": "dev-example", "consumer": "qits-deployments", "generation": 4, "state": "running", "problem": null,
    "image": "...", "replicas": 1, "running": 1, "update": { "state": "completed", "startedAt": "...", "message": "..." }, "inspectHash": "<sha256>",
    "tasks": [ { "id": "...", "slot": 1, "nodeId": "...", "wanted": "running", "state": "running", "since": "...", "error": null, "exitCode": null, "image": "...", "container": "..." } ],
    "result": { "generation": 4, "outcome": "healthy", "kept": false, "reason": null, "problem": null, "failedTasks": [], "imageDigest": null, "at": "..." },
    "live": { } } ] }
```

- `services` are all with the label, also orphans, and those of the wanted list that are not there, as `gone`. `generation` is the one that the report is about: the wanted one once the agent has taken it over.
- `result` is there from the beginning of a generation, `pending` first, until the list has it as `settled`.
- `abilities` of the swarm are the names of what this agent can do beyond the first version of these sections: section 16.9. Left out, the agent is one from before.
- `live` is as in section 16.3, `null` when it is more than 16 KiB. An agent from before nodes-74 leaves it out, as well as `changedAt`. The control service takes facts that break a rule, as with a label that has
  another beginning, for not known. Whoever sends `live` has the ability `live`.
- `tasks` are those that are wanted, and the last 5 of those that failed, were rejected or ended with exit code 0.
- While a takeover waits, its service has the name, the image, the tasks and the state of the one that is to be taken over, and `inspectHash` is `null`: no inspect document is sent of it.
- `healthySince` and `imageLocal` of a result are as in section 16.2, also while it is `pending`. They are left out as long as there is nothing to say.
- `revision` is the applied one for services: `ended`, `released` and the removals of services are carried out. It works as that of section 15.2, on its own.
- `failedTasks` of a result: `id`, `nodeId`, `state`, `error`, `exitCode` and `log`. A longer text than the limits is cut here, not refused.
- Of a manager that does not act, everything but `services`, `unmanaged` and what follows from them counts.
- When Swarm does not answer on a manager, `swarm` is null, and nothing counts as gone.
- The answer has `inspectServices` beside `inspect`: `PUT /nodes/api/agent/services/<id>/inspect`, as in section 15.3, up to 512 KiB.

## 18. Subnets, conflicts, and the switch of a node to a swarm

Docker gives each network of a swarm a subnet from the **range** of that swarm, and nobody can change the range later. The
control service knows which subnets the nodes use, finds those that must not overlap and do, and has a node switched to a swarm of its
own with a range that was chosen for it.

| Call | What it does |
|---|---|
| `GET /nodes/api/subnets` | all nodes with their subnets, all conflicts, and a free subnet for the next swarm |
| `PUT /nodes/api/nodes/<node>/swarm-subnet` `{"subnet": "172.16.0.0/20", "networkSize": 24}` | sets what a swarm of this node is to have |
| `POST /nodes/api/nodes/<node>/swarm` | switches the node to a swarm of its own, with that subnet |

The roles are those of section 14: five may read, and only `qits:admin`, `qits:admin-agent` and `qits:desk-admin` may set or switch. The two writes answer the
node as `nodes` has it in the first call. Read again when the stream of section 11 names the node.

### 18.1 What is known of a node

| Field of `nodes[]` | Type | Meaning |
|---|---|---|
| `node` | object | `id` and `target`. Every node is there, joined or not, in the order of `GET /nodes/api/nodes` |
| `state` | string | `current`, `out-of-date` or `missing`, see below |
| `reportedAt` | string or null | when the last report came that had everything |
| `swarmState` | string or null | Docker's word, as last read (section 15.2). `null`: no Docker, or never read |
| `swarm` | object or null | the swarm that it is in: `id`, `role` (`manager` or `worker`), `subnets` and `networkSize`, the last two `null` until a manager said them. A worker shows them too. `null`: it is in none, or in one of which no manager is a node here |
| `networks` | array | its Docker networks: `name`, `driver`, `scope` (`local` or `swarm`), `subnets` |
| `localNetworks` | array | the networks that the machine is in: `interface`, `subnet` |
| `setting` | object or null | `subnet` and `networkSize` for a swarm of this node |
| `settingConflicts` | array | what a switch with the setting would conflict with now. `[]` without a setting, and once the node is in a swarm |
| `switch` | object or null | its last switch (section 18.5) |

- **`current`**: its second process called and reported in the last 60 s, and its last report had `networks`, `localNetworks` and `swarmState`, and of an active manager
  the range. A machine without any Docker (`networks` is `[]`) has no `swarmState`, and is `current`.
- **`out-of-date`**: else. The last known values are shown, and count for the conflicts.
- **`missing`**: it has reported none since its last join, or its agent is from before nodes-12. A removal and a new join drop what was reported. The setting stays, as it is
  the machine's.
- The range of a swarm stays while its managers are away.

### 18.2 The suggested subnet

`suggested` is the first `/20` of `172.16.0.0/16` that overlaps with nothing known: ranges, Docker networks, local networks, the VPNs, the settings of nodes, and
switches that have not ended. It is `null` when none is free. The reasons for this range:

- it is private, and outside `10.0.0.0/8`, the range of the platform's swarm, and outside the VPNs;
- the local networks that Docker makes by itself begin only at `172.17.0.0/16`;
- home routers mostly use `192.168.0.0/16`;
- it has room for 16 nodes, each with 16 networks of `/24`.

It is only a suggestion: any subnet that keeps the rules of section 18.3 can be set.

### 18.3 The setting

- `subnet` is an IPv4 prefix without host bits inside `10.0.0.0/8`, `172.16.0.0/12`, `192.168.0.0/16` or `100.64.0.0/10`.
- `networkSize` is the prefix length of the subnet that each network gets, longer than that of `subnet` and at most 29. Left out, it is 24.
- Anything else is a `400`. An unknown node is a `404`.
- `409` `in-swarm`: the node is in a swarm, whose range Docker cannot change. `409` `switch-running`: a switch of the node has not ended.
- **One that conflicts is stored too.** The answer has the conflicts in `settingConflicts`, and only the switch is refused.
- Any node can have one, also one that has not joined. It changes nothing on the node.

### 18.4 What is a conflict

```json
{ "first":  { "kind": "swarm", "subnet": "10.0.0.0/8", "name": "<swarm id>", "nodes": [ { "id": "...", "target": "alpha" } ] },
  "second": { "kind": "local-network", "subnet": "10.0.4.0/24", "name": "eth0", "nodes": [ { "id": "...", "target": "beta" } ] } }
```

| `kind` | What it is | `name` | `nodes` |
|---|---|---|---|
| `swarm` | the range of a swarm | its id | its nodes here |
| `new-swarm` | that of a switch that has not ended, or whose swarm has not been reported yet | `null` | the node |
| `setting` | that of a node, only in `settingConflicts` and in the refusal of a switch | `null` | the node |
| `network` | a Docker network | its name | who has it |
| `local-network` | a network that a machine is in | the interface | the node |
| `vpn` | this network, `100.97.0.0/24`, that of its devices, `100.99.0.0/24`, or the one before them, `100.96.0.0/24` | `nodes`, `devices` or `qits-network-access` | `[]` |
| `share` | the shared network of a node, only in the conflicts of section 19 | its name | the node that shares |

`first` is always one of the first three kinds. It conflicts with an overlapping

- range of another swarm, or of a switch;
- Docker network of a node outside that swarm. Of a switch and a setting the node itself is still outside;
- VPN;
- local network of any node, also of its own.

**What is no conflict:** networks of single nodes among themselves. They never leave their machine, and `docker0` has the same subnet on each. And a network
of a swarm inside the range of its own swarm is not named by itself: the two ranges are.

`conflicts` has all of swarms and switches, in a fixed order. They are shown, and nothing here changes a swarm because of one. A new `kind` can come: show it as it is.

### 18.5 The switch

`202` means that it is requested. The node's `switch` shows what becomes of it: `id`, `subnet`, `networkSize`, `state`, `problem`, `requestedAt`, `requestedBy` and `endedAt`.

| `state` | Meaning |
|---|---|
| `requested` | the agent gets it with its wanted list. After 3 minutes it fails |
| `running` | the agent has begun. After 10 minutes it fails |
| `done` | the node manages the new swarm. It is in `swarm` with its next reports |
| `failed` | `problem` says why. It can be requested again, and gets another `id` |

An agent that comes back later knows better than such a time limit, so `failed` can still become `done`, or get another `problem`. The last switch stays as history. A
removal or a new join of the node ends one that has not ended, as `failed`.

**It is refused when in doubt,** in this order:

| Status and `code` | When |
|---|---|
| `404` `unknown-node` | |
| `409` `platform-host` | it is the platform's own machine, whatever it reports: that one keeps its swarm. The runner of qits-system says so (section 12) |
| `409` `in-swarm` | it is in a swarm, or was by the last that is known while its Docker is silent or the node away, or Swarm there is in any other state than `inactive`, or a switch was `done` just now |
| `409` `switch-running` | the last switch has not ended |
| `409` `no-subnet` | none is set |
| `503` `node-away` | it has not joined, or its second process has not called for 60 s |
| `409` `no-docker` | its Docker does not answer, or it has none |
| `409` `subnets-unknown` | this or **any other joined node** is not `current`, or is in a swarm whose range is not known. The message has their names and why. A node that is gone for good can be removed from the network |
| `409` `subnet-conflict` | the subnet conflicts. The message names both subnets and their nodes, cut after a few, and the field `conflicts` of the error has all |

Of two switches with overlapping subnets at the same moment one is refused: a switch counts as the range of a swarm from its request on.

**What the agent does** with `newSwarm` of its wanted list:

- It tries each `id` at most once, and only when the control service itself has said so in this run of the agent less than 2 minutes ago. Its saved list alone
  is never enough.
- It looks at its machine again right before. The switch fails when Swarm is anything but `inactive`, when the networks cannot be read, or when `subnet` overlaps with a VPN,
  a Docker network or a local network of this node.
- It is `docker swarm init` with `subnet` as the only address pool and `networkSize` as the mask length, and it **listens on and advertises `127.0.0.1`**. The swarm has one node, and
  nothing joins it. A machine in this network has two addresses, so Docker wants one to be named. This one is there at boot before the VPN is, survives another address by DHCP, and
  opens no port to other machines.
- It reports `running`, then `done` or `failed`, in `subnets.newSwarm` (section 15.2).

**There is no call that has a node leave a swarm,** and the agent has no code for it, nor for making a new swarm by force. Somebody at the machine can do that. The node's
next report says so, and then a subnet can be set and a switch requested again.

## 19. Shared networks

Containers and services of one node reach the **services** of another one through this network (nodes-15). A node **shares** one Docker network of its swarm, and each
node, the sharing one included, is switched by itself to **use** it. Both are settings of an admin. What an agent reports never makes a route: a node in wrong hands could else claim any
subnet. Without a setting the lists of the agents are what they were before.

| Call | What it does |
|---|---|
| `GET /nodes/api/shares` | all shared networks, how they do, who uses them, and what overlaps with them |
| `PUT /nodes/api/nodes/<node>/share` `{"network": "apps", "subnet": "172.20.0.0/20", "ports": [443], "dns": "dns:5300"}` | shares a network, or changes its ports and DNS |
| `DELETE /nodes/api/nodes/<node>/share` | shares it no longer |
| `PUT /nodes/api/nodes/<node>/share/upload-limit` `{"mbit": 60, "seconds": 600}` | limits what the nodes and devices behind one internet address send into it together (nodes-47, nodes-55): 10 to 10000 Mbit/s, 0 for no limit. `seconds`, up to 86400: it ends by itself; left out: it stays. What a device sends to it through the entrance of another node counts as that node's |
| `PUT /nodes/api/nodes/<node>/shares/<other>` `{"state": "trial", "seconds": 600}` | says whether `<node>` uses what `<other>` shares |

The roles are those of section 18. Read again when the stream of section 11 names the sharing node or the one that uses it.

### 19.1 What can be shared

- `subnet` confirms the network: an IPv4 prefix without host bits, from `/16` to `/28`, inside `10.0.0.0/8`, `172.16.0.0/12` or `192.168.0.0/16`. Never of `100.64.0.0/10`, where the VPNs are.
  **An agent checks this again**, and refuses another one whatever the list says.
- `ports` are open-to-all TCP ports of the services, `[443]` when left out. `restrictedPorts` are TCP ports open only to named nodes (`[{"port": 5432, "nodes": ["<target-or-id>"]}]`); port 443 is refused there because devices reach it through the entrance (`nodes-137`), no port may appear twice or in both lists, each entry names at least one node, and `len(ports) + len(restrictedPorts)` is 1 to 16. Everything else in that network stays closed, and so do the ports of the machine, of single containers and of Docker.
- `dns` is a service in that network with its port. Port 53 of the first address of the subnet leads to it. Without it nothing answers there. On any other open TCP port of the share, the first address of the subnet answers liveness probes while the relay is attached to the shared network: the relay completes the TCP handshake and closes the connection immediately without dialling upstream. Devices remain blocked from that address on port 443.

| Status and `code` | When |
|---|---|
| `404` `unknown-node` | the sharing node or a node named in `restrictedPorts` does not exist |
| `409` `share-in-use` | the node is the entrance for devices (section 21), or a node uses the present one: it has a setting other than `off`, also one whose trial has expired. Until all are `off`, open `ports` can be added, `dns` set or replaced, and `restrictedPorts` added, changed, removed or moved to open `ports`. Nothing open can be taken away: no open port (nor moving one to `restrictedPorts`), no `dns`, not the network, its subnet or the share |
| `409` `no-manager` | the node manages no swarm, by the last that is known |
| `409` `no-such-network` | it has not reported a network of the scope `swarm` with this name and subnet |
| `409` `subnet-conflict` | the subnet overlaps with a Docker network or a local network of any node, or with another share. `conflicts` has all, `first` with the kind `share` |

**The range of another swarm is no conflict.** Docker's default range `10.0.0.0/8` is the same on each machine, and only the networks that were made count, also those inside a range.
A conflict that comes later is in `conflicts` of the share. Nothing is switched off because of it, and it keeps nobody from changing the ports or `dns`.

A share is the machine's: it stays when the node leaves the network. It goes with the target.

### 19.2 Off, trial, on

A mistake here cuts a machine off, so the use of a network begins with a trial that undoes itself without anybody's help.

- **`trial`** gets a new `id` and `seconds`, 60 to 3600, 600 when left out. The agent adds the routes, tests them, and takes them away when the time is over, by its own clock.
- **`on`** is accepted only while a trial has passed and still runs: the agent has reported `passed` for this very `id`, and `seconds` since the request are not over. Else it is a `409`
  `no-passed-trial`. It keeps the `id`. With `id` in the request it is refused, too, when that is not the present trial.
- **`off`** takes the setting away. On the entrance (section 21) it also ends the way of the devices to that network.

| Status and `code` | When |
|---|---|
| `404` `unknown-node`, `no-share` | |
| `409` `not-joined` | a trial, and one of the two is not in the network |
| `409` `already-on` | a trial, and it is on: a trial would end that. After `failed`, `expired` or `stopped` (19.4), or when another machine has joined and said nothing of it yet, another one can begin |
| `409` `subnet-conflict` | a trial, and the node itself uses a part of the subnet |
| `409` `no-passed-trial` | see above |

A removal of the node ends its uses. A new join does not, but the agent of another machine knows no trial that has passed, so `on` has no effect there.

When the **sharing** node leaves, or another machine joins as it, the trials with it are deleted, and the `check` is gone until the new machine has reached a service. An `on` stays set:
with a new key of the sharing node, the routes go until a check has passed. A `check` that is null alone changes nothing.

### 19.3 In the lists of the agent

In the peer list, each field left out where there is nothing:

| Field | Meaning |
|---|---|
| `self.shares` | what this node shares: `network`, `subnet`, `ports` (open-to-all), optional `restrictedPorts` (`[{"port": 5432, "nodes": ["100.97.0.x"]}]`, left out when empty; only joined named nodes, empty `nodes` closes the port), `dns` or null, and `users`: the addresses of all nodes with a `self.uses` for it, this one too. The agent lets in no other node; one that is no user any more has two more minutes, because it hears of that over this very way. For `restrictedPorts`, the sharing node's agent enforces named-node access immediately on `toRelay`, `departToShare` (own share) and `fromRelay` with no grace period; DNS to `subnet.Addr().Next():53` is never blocked, and non-first TCP fragments or truncated TCP headers are dropped. Without `users`, which only a service of before leaves out, it lets every node in: going back to one must not cut the nodes off. With an upload limit also `uploadLimit`: `mbit`, and `until` or null. The agent hands it to the relay; one from before it does nothing with it |
| `self.uses` | the shared networks that it is to use: `subnet`, `state` (`trial` or `on`), `id`, `seconds` |
| `peers[].shares` | what the peer shares: `subnet`, and `check`, an address with a port in it that the peer has reached, or null. The users test their way with it. A node that uses its own share finds none in its list, and tests with the one that it found itself. When no service answers on a check port yet (for example on an empty shared network), the relay falls back to the first address of the subnet on an open non-53 check port, and promotes `check` to a service address as soon as one answers |

- **The wanted list** (section 15.1) has `shares` without `users` for the second process, which makes the container: `ports` contains only open-to-all ports and optional `restrictedPorts` lists the restricted port numbers (omitted when empty). An older agent ignores `restrictedPorts` (and skips a share with empty `ports`), so every restricted port stays closed. A new agent merges both into the relay's open ports and keeps the health `check` on open-to-all ports when any exist.
- A trial leaves the list 5 minutes after its time. The agent has ended it long before. One that has lost what it knew of it must not begin it again.
- `on` counts only for an `id` whose trial has passed at this machine, and only from an answer of the service: **never from the saved list alone.** For any other `id` the agent adds no route and reports `expired`.
- **`check` null:** a trial cannot pass without one and fails. A use that is `on` keeps its routes: that nobody has a check says nothing about the way. Only after a new key of the sharing node (19.2) they wait for one.

### 19.4 In the report of section 4.5

Both can be left out. What does not fit a setting is ignored.

- `shares`, at most 16: `subnet`, `state` (`waiting`, `working`, `failed`), `services`, `check`, `problem`. A `check` counts only inside the shared subnet and at one of its ports. With null, or another
  address, the last one stays, until another machine is this node. The agent reports the same `check` for as long as it works: each new one is a new list for all nodes.
- `uses`, at most 253: `subnet`, `id`, `state`, `problem`. Another `id` than the present one is ignored.

| `state` of a use | Meaning |
|---|---|
| `waiting` | there is no way to the other node yet, and no route |
| `testing` | the routes are there |
| `passed` | a service was reached. The agent waits for `on` |
| `on` | it is used |
| `withdrawn` | it is on, but this way does not work now, and another route of the machine covers the subnet and does |
| `failed`, `expired` | the trial is over, and the routes are gone |
| `stopped` | somebody at the machine ended it. Only another trial brings it back |

**Once a node uses a network, this service must not go back to a release from before shared networks:** its lists have no `uses`, and an agent takes that as `off`.
**A database that is restored from a backup of before an `on` is the same:** the use is a trial again or not there, and the agent ends it. Set it anew after the restore.

## 20. What the agent cleans up

Images of this platform, stopped containers and the networks of removed services pile up on the nodes. The second process of the agent looks for them every 10 minutes, the first time right after its
start, and reports what it finds. **It removes something only when the control service says so.** The operator sets that for all nodes:

| Setting of the control service | Meaning |
|---|---|
| `QITS_NODES_CLEANUP` | `remove`, the default: the agents look, count and report, and remove what is due. `report`: they do the same, and remove nothing |
| `QITS_NODES_UNUSED_IMAGES_FOR` | `24h` by default: how long something has to be unused before it is due |

Both reach an agent with its wanted list (`cleanup`, section 15.1). After a change to `report` no further removal begins once the agent has the new
list. An agent that cannot reach the control service goes on with its last list, so it also goes on removing images that are due; containers and networks it does not remove then (20.1).

### 20.1 What can go, and what never goes

- **An image of this platform:** all its names begin with `registry.qits.<domain>/qits/`. One without any name counts when it was one of this platform while it had a
  name. One that has any other name too is not of this platform.
- **A stopped container** with the label `qits.nodes.id` that is not in the wanted list at all, and is no task of Swarm. It goes only while the control service itself
  confirmed the list less than 5 minutes ago, never by the saved list alone. **Its volumes stay.**
- **A network of a swarm that an agent made for a service.** Only the acting manager looks for them, and all of this has to be true:
  - its label `qits.nodes.id` is the id that an agent calculates from the swarm and the name. A label that somebody copied does not fit another name;
  - no service of the swarm has it, whoever's it is, also none with 0 replicas, and none had it before its last update;
  - no container of the machine has it, running or not;
  - the control service does not name it in `networks` (section 15.1), which includes every network that any container on another node of the swarm has, running or not;
  - `keepNetworks` is not `true` (every other node of the swarm can be asked: it is joined here, has reported within a minute with Docker answering, and sends `containerNetworks`).

  Like a container it goes only while the control service itself confirmed the list less than 5 minutes ago, and without that (or while `keepNetworks` is `true`) no time counts either. Its subnet is free again then.

**Never:** a volume, a network of the machine or one that somebody else made, Docker's build cache, a container that runs, a container without the label, and any other image: neither one of the machine's owner nor one
that came through the registry of this platform from elsewhere. The agent has no code to remove volumes with the cleanup, and never forces Docker.

**An image is in use** while any container of the machine has it, running or not and whoever's it is, or a container of the wanted list that is not `ended`, or a service of the wanted list that is `running`,
also before Swarm has it, or, on a manager, a service of the swarm. **A network is in use** while one of the conditions above is not true. When the agent cannot read one of these, it neither counts nor removes anything in that look.

**What a node cannot know:** only the acting manager has the services in its wanted list, and only a manager can ask Swarm for them. So on a worker the image of a service counts as unused when no container there has it: one with 0
replicas, or one that is about to come. It goes there like any other, and Swarm pulls it again when it needs it. On the acting manager the image of the version before is known from Swarm alone.

### 20.2 The states, and how time counts

| `state` | Meaning |
|---|---|
| `in-use` | something has the image or the network |
| `previous` | it stays **for ever**, for a way back, see below |
| `due` | unused for long enough. Only this is removed |
| `newest` | the newest image of one of its repositories, see below, unused for less than seven times `unusedForSeconds` |
| `waiting` | unused for less than `unusedForSeconds` |

The first one that fits counts, from the top.

- **`newest`:** the newest image of each repository stays seven times as long, as the next start most likely needs it. The date of the build does not count: the images of this
  platform are built reproducibly, and all say 1970-01-01. Instead:
  - Images with a version as a tag in that repository, three numbers like `2026.1227.92639`, are ordered by these numbers. The highest one of an image counts.
  - Images without one, with only a digest or a tag like `latest`, are ordered by when they came to the machine, as far as the agent saw that. Those that it found in the same
    look cannot be ordered, so **all of them** are the newest. That is so for everything that was there before the agent began to note the order.
  - Nobody can say which of the two kinds is newer: the newest of each kind stays.
- **`previous`:** when a swarm service uses an image of a repository on this node, two things of that repository stay, however long that is:
  - the newest of the images that are not in use, found as for `newest`;
  - of the versions that are not in use, the highest one below the highest that is in use. After a way back, or when a newer version was pulled and does not run, this is another one.

  On a manager the image that a service had before its last update stays too. So the registry or the ingress can go back to the version before without the registry.
  Swarm pulls an image by its digest, and then it has no tag here: such images only have the order in which they came.
- **Only time that the agent watched counts** (`unusedForSeconds` of a found thing): with each look it adds the time since the last one, at most 20 minutes. So a machine that was
  off, or a clock that jumped, makes nothing due. Used once, it begins again at 0.
  What is seen for the first time at a removal, between two looks, begins with the next look. What an older agent wrote could be up to 20 minutes too much, so 20 minutes are taken off its notes, once.

### 20.3 A removal, and the space that it frees

- One thing goes at a time, with 10 seconds between two. Right before, everything is read and checked again.
- **`freedBytes`** of an image is its size without the layers that it shares with others, as Docker says right before. Of a container it is what was written in it, and of a network it is always `null`.
  `null`: Docker does not know it. `ownBytes` of a found thing is the same number before its removal, and `sizeBytes` of an image has the shared layers too. Images that share layers only
  with each other free more together than the sum says.
- Nothing is forced. Docker refuses to remove a network that a service or a running container has, also on another machine, and that is a failure.
- **A failure** has a `problem`, frees nothing, and is tried again with the next look. What is gone without the agent is no removal.
- The agent keeps its notes in `cleanup.state` in its state directory. When it cannot write them, it removes nothing. When they are lost or damaged, all time counts from 0 again,
  and no image is newer than another one without a version.
- Beside them it keeps `cleanup.reserve`, 1 MiB that has no content, for a run on a full disk (20.5).

### 20.4 The two calls

| Call | Command | What it has |
|---|---|---|
| `GET /nodes/api/cleanups` | `qits nodes cleanups list` | `remove`, `unusedForSeconds` and, in `nodes`, the sums of every node, joined or not |
| `GET /nodes/api/nodes/<node>/cleanup` | `qits nodes cleanups show --node <node>` | the same of one node, with `found` and `removals`. `404` `unknown-node` |

The five roles of section 14 may read them. Neither of them writes anything. Section 20.5 has the call that starts a clean-up.

| Field of a node | Meaning |
|---|---|
| `lookedAt` | of the last report. `null`: nothing was reported since the last join, or the agent is from before nodes-16 |
| `dueCount`, `dueBytes` | how many found things are `due`, and the sum of their `ownBytes` |
| `keptBytes` | the sum of `ownBytes` of the other found things |
| `others` | as reported (section 15.2). `null`: nothing was |
| `removed`, `freedBytes`, `lastRemovedAt` | of the last 30 days, without failures |
| `failed` | what could not be removed at the last try, of the last 30 days |

- What is not known (`null`) counts as 0 in the sums.
- `lookedAt`, `found` and `others` are those of the last report only. A removal of the node and a new join drop them.
- **`removals` are history:** the control service has each one once, for 30 days, also when the agent has forgotten it or the node has left the network.
- Nobody is told of a change here, also not on the stream of section 11. Read again.

### 20.5 A clean-up that somebody asks for

When a disk fills up, somebody can have a node clean up at once with a shorter time (nodes-109). It is a **run**. The rules of 20.1 to 20.3 hold for it too.

| Call | Command | Who |
|---|---|---|
| `POST /nodes/api/nodes/<node>/cleanup/runs` | `qits nodes cleanups run --node <node> [--unused-for 1h] [--no-dry-run]` | `qits:admin`, `qits:admin-agent`, `qits:desk-admin`; for a dry run too |
| `GET /nodes/api/nodes/<node>/cleanup/runs` | `qits nodes cleanups runs --node <node>` | the five roles of section 14 |

The body is `{"dryRun": true, "unusedFor": "1h"}`, and these are the defaults: **without a body nothing is removed.** `unusedFor` is a duration (`30m`, `2h`, `1d`, `PT2H`) from 10 minutes to 30 days.
10 minutes is the pause between two looks: with less, an image would go that was pulled just now and is about to be used.
Another field, or an empty `unusedFor`, is `400` `invalid-request`: it is not taken for the default.

The answer has `things`, what was due when the agent looked. It comes once the agent has looked, or after 20 seconds with the run as it is then. A real run goes on without the caller. `GET` has the runs of the last 30 days
without `things`. The names of what was removed and the reasons of failures are in `removals` (20.4).

| `state` | Meaning |
|---|---|
| `asked` | the agent has not taken it up |
| `running` | it looks, while `lookedAt` is `null`, or removes |
| `done` | it is through |
| `stopped` | it ended before that. `problem` says why, and it does not go on |

| Refusal | When. **Nothing is stored, so nothing happens later** |
|---|---|
| `503` `node-away` | the agent was silent for a minute, or its Docker does not answer |
| `409` `agent-too-old` | the agent does not report the ability `cleanup-run` |
| `409` `cleanup-running` | another run of the node has not ended |
| `409` `cleanup-off` | a real run while `QITS_NODES_CLEANUP` is `report`. A dry run works |

**What a run removes** is less than what the regular clean-up may:

- Only what was due at its own look, by its time: images of this platform, and stopped containers that nobody knows. Containers go first, then the largest images, 2 seconds apart. **No networks:** they free no space.
- The newest image of a repository stays seven times the time of the run, and `previous` stays for ever.
- Each thing is read and checked again right before it goes. What something has begun to use stays.
- An image that only a removed container had begins to count at 0.

The regular clean-up goes on counting meanwhile and removes nothing. After the run it uses its own time again, and the states of `found` are always those of that time.

**Each run happens once:**

- The agent writes the id to `cleanup.state` before it removes anything, and keeps the last 100 ids. After a start in the middle of a run it reports `stopped`.
- **When its notes were lost, damaged or of a version from before**, it cannot know what it has done. Then it does not take up the run that the first confirmed list names, and reports it as `stopped`: ask again. A run that a
  later list names is a new one.
- **On a disk that is completely full** the id could not be written. For that the agent removes `cleanup.reserve` and writes once more, and makes the file again after the run or with a later look. Something else on the machine can take that space first, and
  an agent that began on a full disk has no such file. Then the run is `stopped`, removes nothing, and `problem` says so: free a few MB by hand, for example with `docker image rm` of one image, and ask again.
- It begins a run and goes on with it only while the control service itself confirmed the list less than 5 minutes ago and the list names the run, never by the saved list alone. It stops when Docker cannot be read completely.
- The control service names a run for 90 seconds at most when the agent does not take it up, and calls it `stopped` after 2 minutes. Once it was taken up, each report has it: it is `stopped` with the first report
  without it, as of an agent that was put back to a version from before, and after 10 minutes without any report.
- With the end of the run it leaves the list. What an agent says of it later does not count.
- While a new version of the control service takes over, a list of the old version does not name the run, and then it is `stopped`. Ask again.

## 21. Devices

A device is a phone or a WireGuard client of a person. It is **no node**: it has a table of its own, no list of nodes, names, versions or
resources has it, and nothing can be placed on it. It has no way to a node either: it reaches the shared network (section 19) of one node, the
**entrance**, HTTPS in the networks of other nodes that the entrance uses (21.4), and nothing else.

**The entrance is off by default.** Then devices can be added, listed and removed, and none can connect. No agent hears of any.

| What | Value |
|---|---|
| Addresses of devices | `100.99.0.0/24`, `.1` to `.254`, lowest free first |
| What a device sends into its tunnel | `10.231.0.0/16` |
| MTU | `1280` |

### 21.1 The calls

| Call | What it does |
|---|---|
| `GET /nodes/api/devices?owner=&removed=` | the devices. `owner` is `me` or a subject at the idp, in `POST` too. With `removed=true` also the removed ones |
| `POST /nodes/api/devices` | adds one: `201`. The one that this owner has with this key already: `200`, as it is, whatever name and `managed` were sent |
| `GET /nodes/api/devices/{id}` | one, also a removed one |
| `DELETE /nodes/api/devices/{id}` | removes it for good: `200` with the device. Again: the same answer, and nothing changes |
| `GET /nodes/api/devices/{id}/connection` | how it connects, as fields and as the text of a WireGuard config |
| `GET`, `PUT`, `DELETE /nodes/api/device-entrance` | which node lets devices in; sets it, `{"node": "<name or id>"}`; switches it off |

- **The private key stays on the device.** Nobody asks for it, and `config` has `<PRIVATE_KEY>` in its place.
- **Removed is for good.** The row stays, so its key and its id never get in again, for anybody. Its name and address are free at once. To
  come back, a device makes a new pair.
- **The same id as before.** A device of qits-network-access can be added with the `id` it has there.
- `lastSeenAt` is what the entrance last reported (21.4). `null`: it was never seen.

### 21.2 Who may do what

| Caller | Own devices | Those of others |
|---|---|---|
| a person: `credential_type` is `cli`, and there is no `context_kind` | all calls, without any role | `404` `unknown-device`; adding one for them is `403` `owner-refused` |
| `qits:admin`, `qits:admin-agent`, `qits:desk-admin` | all calls. Who adds one without an `owner` is its owner | all calls but adding one: that is `403` `owner-refused` |
| qits-idp: the client `<environment>-qits-idp-goservice` with its own token (no `act`) | none: it has to say the `owner` | all calls. It alone adds devices for others, when it connects them |
| everybody else, also other `qits:system` services, `qits:agent` and `qits:desk` | `403` `people-only` | `403` `people-only` |

**The token of the qits app adds its own phone and nothing else.** qits-idp puts the id of the phone into it as the claim `peer_id`. With that claim
`POST` needs the same `id`, or it is `403` `other-device`, for an admin too: the token outlives the removal of its phone by minutes. A token without the
claim is not affected, and neither are the other calls.

Everybody who is signed in may read the entrance. Only the three admin roles set it and switch it off.

| Status, `code` | When |
|---|---|
| `400` `invalid-request` | also of a `publicKey` that no device makes: its top bit is set, it is 2^255-19 or more (both are another spelling of a key), or it is a weak point such as all zeros |
| `409` `key-removed` | a device with this key was removed |
| `409` `key-in-use` | a node, a device of another owner, or one with another id than the sent one has this key |
| `409` `id-in-use` | another device or a node has or had this id |
| `409` `name-taken` | the owner has a device of this name |
| `409` `owner-deleted` | the owner was deleted at the idp, also when their sign-in still lives |
| `429` `too-many-additions` | 40 devices were added for the owner within the last hour, removed ones included |
| `409` `too-many-devices` | the owner has 20 devices, whoever added them. Removed ones do not count |
| `503` `network-full` | all 254 addresses are taken |
| `409` `no-entrance` | of the connection: the entrance is off, or cannot be called now |
| `409` `device-removed` | of the connection |

A join (section 5) with the key of a device, also of a removed one, is refused with `key-in-use`.

### 21.3 The entrance

One node at most. `PUT` is refused unless the node fits:

| `409` | When |
|---|---|
| `not-joined` | it has not joined |
| `no-public-address` | it has no public address under a name. The configs have `public.<node>.nodes.<domain>`, so that a new address of the machine changes none |
| `no-shared-dns` | it shares no network, one without `dns`, or one outside `10.231.0.0/16` |
| `entrance-elsewhere` | another node is the entrance. Switch it off first: every device needs a new config then |

- While it is on, its share cannot be deleted and keeps its `dns` (`share-in-use`, section 19.1).
- It stays on when the node loses its public address: then `problem` says why no config can be made.
- **It goes off by itself when its node is removed, or joins with new keys**: the configs of all devices have the key of the machine that was.
  `node` is null then, `problem` says why, and so does `no-entrance`. It stays off when the node is back, until an admin sets it again, or switches it off, which clears `problem`.
- Setting it and switching it off are told on the stream of section 11.

### 21.4 In the lists and the report of the agent

`self` of the peer list (section 3) of the entrance, and of no other node, has the devices that are not removed:

```json
"devices": [
  {"id": "0d3c...", "address": "100.99.0.1", "publicKey": "<44 characters>"}
]
```

- Left out: there is none, or this node is not the entrance (any more). Then the agent lets no device in.
- It is the whole list. A device that is not in it any more loses its connection at once. While the entrance is on, each new and each removed device
  is a new revision, so an agent that waits (section 4.2) hears of it at once.
- **A device reaches HTTPS and the DNS of what `self.shares` has**: TCP 443 of the services, when the share has that port, and port 53 of the first
  address, where the share's `dns` is. Other ports of the share stay closed to it, and so does everything else: the node, its host, its containers,
  other nodes and other devices. Nothing opens a connection to a device.
- **And HTTPS in the networks that other nodes share** (nodes-137), only TCP 443, and no DNS there. Such a network is open to devices while all of this is true:
  it is inside `10.231.0.0/16`; the use of the entrance is `on` (19.2) and its routes are there, so not during a trial and not while the use is `withdrawn`; and the node that shares
  has the key with which the use was tried. The device's config stays as it is.
  - The entrance puts its own address and a port from 16384 to 32767 in place of the device's. **The node that shares sees the entrance, not the device**, and its relay decides as for every
    node. Which device it was is in the log of the entrance's agent: one line for each connection that ended, with the id of the device, the service, seconds and bytes.
  - Only answers come back. A connection that the sharing node begins never reaches a device.
  - At most 256 connections for all devices together, 128 for one device and 192 to one node that shares; the relay counts them as the entrance's, which may have 512. A connection counts for
    90 s after its end, for 30 s without an answer to its first packet, and for 10 minutes without a packet of the device. Packets of the node that shares prolong none of that. When there
    is no room the device gets a reset, and the log of the entrance's agent names the limit (`device`, `node` or `table`), each at most once a minute.
  - After `off` and `on`, or a start of the agent, the relay still counts the connections from before for about 2 minutes, together with the new ones.
  - When a device is removed and another one gets its address at once, packets that were on their way to the first can still reach the second. They belong to no connection of it, so it drops them.
  - When one of the conditions ends, the device is removed, or the 24 hours below are over, nothing passes any more, and open connections hang until the program gives up.
    After a start of the agent they are reset as soon as the network is open again.
- One that the agent cannot use is left out: a wrong address or key, or the id or key of a node. The others stay.
- After a restart the agent calls the devices that it saw within the last 15 minutes at their last place, which it keeps in `devices.json` in its
  state directory. So they are back in under a second instead of 15 s. That file is there on the entrance only.
- **An entrance that has heard nothing from the control service for 24 hours lets no device in**, also after a restart, until it hears from it again: a device could
  have been removed meanwhile. The agent on the machine says so in its log and in `sudo nodes-agent status`. The nodes keep the last list.
- **An agent from before this ignores the field, and lets no device in.** So the entrance can be on before its agent knows devices: then nobody connects.
- **An entrance with an agent from before nodes-137** lets devices into its own network only. The agent of the node that shares can be an older one.

The report (section 4.5) may have `devices`, up to 254: `[{"id": "<uuid>", "seenAt": "<time>"}]`, the last handshake of each by the clock of the node. An
`id` in another form than the usual one of 36 characters, and a `seenAt` more than a minute ahead, refuse the report with `400`. A device that is not known, an older time than the last one, and what a node reports that is not
the entrance are ignored. It is no new revision, and nobody is told.

### 21.5 The events

**`DeviceRemoved`** is published for each removed device, whoever removed it, and kept for 30 days:

```json
{"deviceId": "0d3c...", "owner": "<subject>", "name": "phone", "publicKey": "<44 characters>", "address": "100.99.0.1", "reason": "removed"}
```

`reason` is `removed` or `user-deleted`. It comes once as a rule, and again after a crash at the wrong moment: a reader has to bear that. While the event bus
cannot take it, it is tried again every second. Nobody is told of a new device.

The service reads **`UserDeleted`** of qits-idp and removes the devices whose `owner` is its `userId`. It remembers
the person, so that nobody adds another device for them (`owner-deleted`).

## 22. The proxy of a node

For programs that cannot use the routes to a shared network: a browser on the Windows of a WSL2, or a machine whose router hides private addresses.
**It is off by default**, for each node. `PUT /nodes/api/nodes/{node}/proxy` `{"state": "on"}` or `"off"` switches it, for whoever may set the memory limit. The answer is
the node, with its `proxy`. The agent hears of it with `self.proxy` of the peer list. An agent from before this ignores that. A machine that is
removed loses the setting.

| What | Value |
|---|---|
| Address | `127.0.0.1:47813`, and no other. While something else has it, the agent tries again every 3 seconds |
| `CONNECT` | to port 443 of `qits.<domain>`, `*.qits.<domain>` and `nodes.<domain>`, and only when the name has an address in a shared network whose use is on here (section 19.2) |
| `GET /healthz` | `200` `{"node", "address", "domain", "networks"}`, `503` with the same while no shared network is in use. The companion of qits-network-access has no `node` |
| `GET /proxy.pac` | the same script as that of the companion |
| Everything else | `403`: other names and ports, numbers, plain HTTP, and `/healthz` or `/proxy.pac` for another `Host` than `127.0.0.1` or `localhost`, or for a page of another site (`Sec-Fetch-Site: cross-site`). All answers have `nosniff` |

- A name is asked at the DNS of the shared network first, whatever `/etc/hosts` says, and as the machine does when that one does not know.
- It connects through the tunnel, whatever the routes say. So it opens nothing that the shared network does not open to this node anyway.
- At most 128 connections, `503` beyond that, and at most 256 with those that have not sent a whole request yet, for which they have 10 seconds. More wait.
  One without a byte for 15 minutes is closed. `502`: the service does not answer.
- The agent reports whether it serves (section 4.5): the node's `report.proxy` has a `problem` while it does not, and is null without a proxy or with an
  agent from before that. On the machine, `sudo nodes-agent status` and `/healthz` say it too.

## 23. The mirror of a node

A node has a mirror for git, packages and images (`qits/qits-mirror-node-go`): releases, workspaces and containers read through it instead of over the network.
**The runner of qits-system runs it by default.** Since nodes-18 the agent's second process can, node by node, and nothing switches a node by itself. Never do both at once:
they agree through Docker (section 23.4). Whoever runs it, the agent says how it does.

### 23.1 Calls

| Call | Command | Answer |
|---|---|---|
| `GET /nodes/api/mirrors` | `qits nodes mirrors list` | the mirror of every node, joined or not |
| `GET /nodes/api/nodes/<node>/mirror` | `qits nodes mirrors show --node <node>` | that of one. `404` `unknown-node` |
| `PUT /nodes/api/nodes/<node>/mirror` `{"manager": "agent", "version": null}` | `qits nodes mirrors switch --node <node> --manager agent` | the same, after the switch. `version` is another release of the mirror than the one that this service has, only with `agent`. `409` `no-mirror`: the agent there has not said how the mirror is, so it cannot run it |
| `POST /nodes/api/nodes/<node>/mirror/resets` `{"part": "git"}` | `qits nodes mirrors reset --node <node> --part git` | empties `git`, `packages` or `images` once. `409` `not-managed`: the runner has it, use `qits targets reset-mirror` |
| `DELETE /nodes/api/nodes/<node>/mirror/resets/git` | `qits nodes mirrors cancel-reset --node <node> --part git` | takes back a reset that waits or failed, whoever has the mirror. Without one it changes nothing. `409` `no-mirror`: the agent there has not said which resets are done |
| `GET /nodes/api/pins/images` | | the images that the agents run or are to run (for containers, only while wanted `running` and not yet running at the current generation — waiting, `pulling` or `starting` — so already-running, stopped, exited and failed containers do not keep old images pinned), those of the versions that a service can go back to (`ROLLBACK`; after a rollback also the one that was left, until the service is healthy), the agent that a node was told to install, and for 24 hours those of a removed node (`REMOVED`), for the clean-up of the registry. An image named by tag and digest has an entry for each |

Whoever may read nodes may read these. Only the admin roles may switch, reset and take a reset back.

**For a service that needs the mirror of a node:** `serves` is true while all three parts are ready and the agent has reported so within the last minute (it repeats its report every 30 seconds), and `reported.addresses` has
`packages` and `images`. Containers on the node reach them from every Docker network: they are the gateways of two networks of that machine. `reported.statusVolume` is the volume of
section 23.3, `reported.directory` the bare repositories. `manager` is who is to run the mirror, and `reported.manager` who does: `runner`, `agent`, `foreign` or `none`.
The stream of section 11 names the node when the addresses, who runs it, or what it serves change.

### 23.2 What the agent gets and says

`mirror` in the wanted list (section 15.1) is `null` for a node that was never switched, and left out by a control service from before nodes-18. The agent does nothing then but look.
A mirror of its own that is there all the same runs on as it is.

| Field | Meaning |
|---|---|
| `manager` | `agent`: it runs the mirror. `runner`: it gives back what it has |
| `image`, `environment` | of the container. The agent adds the addresses, ports and directories, which only it knows |
| `secretNames`, `sealed`, `sealedFor` | as for a container (section 15.4). In it are the secret of a client at qits-idp, and the login for the registry. `sealed` is `null` until there is a client: the mirror that is there runs on |
| `resets` | how often each part was to be emptied. The agent empties a part when the number is higher than the one it has noted. A reset is taken back by the number that the agent last reported as done |

`mirror` in the report (section 15.2) has the last look: `manager`, `state` (`serves`, `partly`, `starting`, `down`, `absent`, `unknown`), the image, `client`, the addresses, `serves` for each part,
`replacement` (what a change waits for, and until when at most), `failed` (an image that did not serve), `resets`, `resetWaits` and `problem`. An agent from before leaves it out.

**It is reported during the work too** (nodes-89). The agent says `down` right before it stops a mirror, and `serves` only once the new one does. It asks a mirror that serves every 5 seconds whether
it still does, also while it waits for steps. When it cannot ask for 20 seconds, as with a Docker that hangs, the state is `unknown` and no part serves.

**The client:** the control service makes one of the kind `node-mirror` for each mirror that an agent runs, seals its secret for the node and keeps no other copy. Another sealing key
gets another client. An old one is ended when the agent says that the mirror which serves has another one, or that it runs none.

### 23.3 How the agent replaces it

There is one mirror at a time: it writes its volumes, and containers have its addresses in their environment. So the new one is made beside the old one, and started once that is stopped:

1. The image is pulled, and the container `<name>-next` is made. The old one serves meanwhile.
2. The agent waits until **no step of a release and no image build runs on the node**, in leases of qits-system and in containers of this service alike. It asks Docker which processes
   run beside a step daemon. When it cannot find out, it waits.
3. It tells the steps to wait, looks once more, leads workspaces past the mirror (section 23.7), stops the old one and starts the new one. The old one is away for a few seconds.
4. When all three parts are ready, the old container is removed. When they are not within 90 seconds, **the old one comes back**, and that image is tried again after an hour.

Something always runs on a busy node. So after 2 hours, or 10 minutes when more than the image changes, no further step begins until those that run have ended, for 10 minutes at most.
Then the mirror is replaced, and a step that this cuts off runs again. A mirror that is broken is replaced at once. When the agent ends in between, its next start goes on.

- **The 2 hours go on after an update of the agent:** their beginning is in its state (`mirror/notes.json`), for one image, or for the switch of the node. Another image has its own 2 hours.
- **When something else is wanted meanwhile,** the wait ends at once and steps begin again, up to the moment in which the old mirror is stopped. From then on the swap goes to its end, with the new
  mirror or with the old one back, and the next change begins after that.

**What steps are told** is in the volume `qits-system-runner-node-git-<id8>`, which a container mounts read-only at `/run/qits-node-mirror`. The step daemon of qits-release-service reads it:

| File | Content |
|---|---|
| `release-waits` | empty, or `{"reason": "<text>", "until": "<RFC 3339>"}`: no step begins until then |
| `mirror-stopped` | when the mirror was last stopped: a step that ran then and failed runs again |

**An image that ends at once** is not waited for: after its third restart by Docker, a few seconds, the old mirror comes back.

**A reset** does the same with one part. It waits an hour for an idle moment, then no step begins for 10 minutes at most. Then, in this order (nodes-96):

1. Workspaces are led past the mirror (section 23.7), the steps are told, and the mirror is stopped.
2. The part is emptied. **Of the repositories only the content goes, and the directory `/srv/qits/qits-workspaces/node-work/mirror/githost` stays the same one** (with `CACHEDIR.TAG` preserved, owned by UID `1000` so non-root workspace filling can hard-link packfiles; package/image caches and status files live under `/srv/qits/qits-mirror/{artifacts,images,node-git}`, each marked with `CACHEDIR.TAG`). A preparer
   that runs keeps that mount: on another directory of that name the mirror could not start beside it. What a workspace has linked from the repositories stays intact.
3. The agent notes that the part is empty. No later try empties it again, whatever goes wrong from here on. The repositories were only put aside until then, and are deleted now, for 10 minutes at most:
   what is left then is no failure, and the next helper of the agent goes on with it.
4. The mirror starts, and fills the part from the platform.
5. **Once it serves, containers for releases that mount the part** and are from before, the preparer among them, are removed. The runner of qits-system makes those of its leases anew within about 30 seconds, now
   with the repositories; one that is made while no mirror serves does not get them. Those that qits-release has requested of this service (qits-5342) are `gone` then: it starts its preparer again, and requests
   the container of a release request again under another id, both once the mirror serves.
6. Steps begin again. What ran in those containers runs again.

- **The mirror serves when all three parts are ready,** which for git is when it holds every repository (nodes-105): 88 seconds for 79 of them on qits-laptop. There is no fixed time for that. Until then
  the reset is not done, and `resetWaits` says how far it is, in the words of the mirror: `git: it is empty, and waits until the mirror serves: git: initial sync: 40 of 79 repositories held`.
- **A mirror that does not get on holds no node for ever.** The reset ends without it when no further repository came for 10 minutes, or after an hour in all. Then the containers of step 5 are removed, steps go on
  with what the mirror has, and `problem` says why and what is missing until the mirror serves. The mirror tells only the number of repositories, so a single one that takes longer than 10 minutes counts as no progress.
  A step that needs one that is missing fails.
- **What waits meanwhile:** steps of releases and image builds, from the stop of the mirror to the end of the reset. A step is refused with the reason in `release-waits`, uses up no attempt and is offered
  again; it does not say how far the mirror is. Another image, other settings or a switch to the runner wait for the end of the reset too.
- **For how long, when the agent is away** (nodes-110): from the stop of the mirror to the end of the reset, `until` in `release-waits` is 90 minutes ahead, and is moved on when 75 are left. The step daemon
  compares it with the clock of the machine, and after a suspend or a start it can be sooner than the agent. So no step begins on a half filled mirror when the machine was suspended or off for up to an hour,
  with 15 minutes to spare for its start. After a longer time steps can begin for the seconds
  until the agent has written the file again, and fail. The price: when the agent never comes back, steps wait 90 minutes at most, also when the mirror is full before. To end that sooner, give the mirror back to the runner on the machine
  (the end of section 23.5): the runner empties the file once it has its mirror. Every other wait still ends after 5 or 11 minutes.
- **The hold for image builds** ends 15 minutes ahead at most, as the runner believes no later one, and is moved on when 12 are left. After a longer suspend one can begin before the agent has written it again.
- **A runner that begins anew while the mirror is not full** makes no preparer until it is: a container that reads through the mirror is made once that serves (seen in the trial of nodes-105).
  One that runs on makes it, and its steps wait by `release-waits`.
- **A workspace does not wait.** It reads from the platform until the mirror is full (section 23.7).
- **When the agent ends in between,** or the mirror does not serve, the next look goes on with step 4. The 10 minutes and the hour begin again with a new process.
- **A container of this service is one for releases** (nodes-114) only when all of this is so: its `consumer` is `qits-release`, its command is the step daemon (`docker top`), and its image is on the node. The
  runner need not run for it. The image builder of qits-release has a step daemon too, but not as its command. `consumer` is what the request says, so nobody else may use that word for a container that is to stay.
- **Whatever else mounts the part,** such as a workspace or any other container of this service, is waited for without a limit: it would go on with repositories that are gone. So is the container of a lease while the
  runner does not run, and one for releases while its image is not on the node. When Docker does not say what runs in a container that may be one for releases, nothing is stopped or removed, and the next look
  asks again. Releases go on meanwhile, and `resetWaits` has the names.
- **Only a reset that could not empty the part** is tried again, with a stop of the mirror each time: after a minute, then after 2, 4 and so on, up to an hour. A new one is tried at once.
- **A reset that waits or failed can be taken back** (section 23.1), also while no step begins for it. Once the mirror is stopped for it, it goes to its end. A switch to the runner takes back every one.

### 23.4 The agreement with the runner of qits-system

The names, volumes, addresses and ports are those of the runner, so nothing on the node changes with a switch, and the kept data stays. `<id8>` is the start of the node's id.

| Object in Docker | Made by | Says |
|---|---|---|
| container `qits-system-runner-mirror-<id8>`, or with `-next` or `-before`, with the label `qits.nodes.mirror` | agent | the agent has the mirror, or wants it |
| volume `qits-system-runner-mirror-guest-<id8>`, labels `qits.system.runner.version` and `qits.nodes.mirror.claim` | runner | the runner of this version leaves the mirror to that container |
| volume `qits-system-runner-mirror-hold-<id8>`, label `qits.nodes.mirror.until` | agent | no image build of the runner begins until then |

- **To take over,** the agent makes `-next` and waits for the runner's answer. It stops nothing before every running runner on the node has the version that answered. A runner from before
  `2026.1228.193210` never answers: the mirror stays with it.
- **To give back,** the agent stops its mirror in an idle moment and removes its containers. The runner sees that within 15 seconds and starts its own. While no runner runs there, the agent keeps it.
- What has the name of the mirror and is of neither is left alone.
- **The two networks** whose gateways the mirror listens on are `qits-system-runner-leases-<id8>` and `qits-system-runner-build-<id8>` (nodes-80). Whichever of the two sides needs one that is
  not there makes it, with the same options; one that is there stays as it is, whoever made it. The rules are in section 23.6.
- **What leads workspaces to the mirror** is written by whoever has the mirror, and by nobody else. See section 23.7.

### 23.5 To switch a node, and the way back

One node at a time: qits-laptop, then workstation, then ws-proof. Each only when releases have run on the one before for a day.

**Before the first one:** the clean-up of the registry must read `GET /nodes/api/pins/images` (qits-5346). Without that it can remove the image of a mirror that an agent runs.

1. `qits targets list`: the runner there is `2026.1228.193210` or newer, and its three mirrors are on.
2. `qits nodes mirrors show --node <node>`: `serves` is true, `reported.manager` is `runner` and `reported.problem` is null.
3. `qits nodes mirrors switch --node <node> --manager agent`.
4. `show` again until `reported.manager` is `agent` and `serves` is true. Until then `reported.replacement.waits` or `reported.problem` says why not. It can take 2 hours on a busy node, and
   the runner's mirror serves until then. When `reported.failed` is there, the runner's mirror is back.
5. The health check `nodeMirror` of the runner says `manager: agent`. Then look at one release on that node: it must read git, packages and images as before.

**The way back:** `qits nodes mirrors switch --node <node> --manager runner`, and `show` until `reported.manager` is `runner` and `serves` is true. It takes 10 to 20 minutes at most, and a minute on an idle node.

**When the control service or the agent does not answer,** on the machine: `sudo systemctl stop nodes-agent-docker`, then
`docker rm -f $(docker ps -aq --filter label=qits.nodes.mirror)`. The runner has its mirror back within 15 seconds. Steps that run then can fail. Switch the node to `runner` before you
start the agent again, or it takes the mirror once more.

**Switch back first** before you put an older runner on the node or uninstall the agent. The runner of a switched node can be decommissioned: that takes both networks, and the agent makes them again
with the same addresses within seconds.

**A machine that never had the runner** is switched by step 3 alone. `show` says `none` and `absent` before that.

### 23.6 The networks of the mirror

The mirror listens on the gateways of two bridges, and containers have these addresses in their environment. So the agent never removes a network, and never changes one:

- **One that is missing** is made, for a node whose mirror the agent has or is to take. It is made again with the subnet and the gateway that it had when the agent last saw it (`networks` in `mirror/notes.json`).
  The first time, Docker chooses them. When something else has that subnet by now, nothing is made and `problem` says so.
- **One with another address than the one that the mirror listens on** is left alone, and so is the mirror. The agent does not take over such a mirror. `problem` names both addresses. Workspaces read from the
  platform meanwhile, and steps wait, as nobody reaches the mirror. A person decides:
  - to have the address back, end the containers on that network and remove it with `docker network rm`: the agent makes it as it was;
  - to take the network as it is, remove the container of the mirror with `docker rm -f`: the agent makes one that listens on the new address. Containers for releases that run have the old one.
- **The shared network** of the image builders (`qits-system-runner-shared-<id8>`) is not one that the mirror listens on. Only the runner makes it.

### 23.7 How workspaces are led to the mirror, and past it

A workspace mounts the volume `qits-system-runner-node-git-<id8>` at `/run/qits-node`. One file in it leads package reads to the mirror. Empty or missing, they lead to the platform (git does not route over HTTP: workspaces hard-link bare repositories from disk and fetch/push directly against githost, and the agent removes any stale `gitconfig` file on convergence):

| File | Read by | When |
|---|---|---|
| `artifacts.env` | npm, npx, pnpm | each command |
| `artifacts.env` | Maven, Go | **the start of a login shell**, which puts the addresses into its environment |

**Who writes it:** the agent, from the moment at which the runner has answered its claim until its last container is gone; else the runner. The contents are the same to the byte. The containers of the agent
have the label `qits.nodes.mirror.routes` for that. A runner from before nodes-80 does not know the label and goes on writing: the same contents, and nothing while the hold is there. So the two do not
fight, and neither has to be updated first.

**Before the agent stops the mirror**, in a switch, a swap, a reset and on the way back:

1. The hold is there, and no step begins.
2. It empties `artifacts.env` (and removes any stale `gitconfig`). New commands read from the platform from here on.
3. It waits until nobody has been connected to the mirror for 2 seconds, for 5 seconds at least and a minute at most, so that commands that have begun come to their end. When a runner from before has written the
   files meanwhile, it empties `artifacts.env` once more.
4. It stops the mirror. When the new one serves with all its parts, or the old one again, it fills `artifacts.env`.

- **It is empty too** while the mirror does not serve or Docker calls it unhealthy, and while it fills after a reset.
- **A mirror that ends by itself** is noticed within 5 seconds. Reads fail until then.
- **On the way back** `artifacts.env` is empty until the runner has a mirror that serves.
- **When the agent ends between 2 and 4,** its next start goes on. The notes say that `artifacts.env` is empty, so a mirror of the runner that was not stopped after all gets its readers back.
- **A shell that was open before keeps its addresses for Maven and Go,** as programs do that it has started. Its reads by these two fail from the stop until the new mirror listens ("connection refused",
  at once). In a trial with a real Docker in a slow emulated machine that took 7 seconds at a switch to the agent, 17 at a swap of the image, and 88 on the way back, where the runner has to make its mirror
  first. The address stays the same, so the same command works again once a mirror listens. An open shell only needs patience; a new login shell reads from the platform at once. When Maven says that it
  remembers the failure, `-U` makes it ask again. Only the image of the workspaces can change this limit. A swap of the runner's own has it too.

---

## 24. Terminals and what the agents manage (nodes-20)

Two features added for `qits-5352` so operators can open a shell or machine load view on any node—including relayed nodes with no public address—and inspect the platform objects each agent manages.

### 24.1 What the agents manage (`managed` in `AgentContainerReport`)

Each docker agent collects `managed` (`ReportedManaged`) from the local Docker Engine and includes it in `PUT /nodes/api/agent/containers` once it has looked. Older agents omit `managed`, and the control service answers empty lists until a newer agent reports. A report without `managed` changes nothing: after a start of the agent the list of before stays until it has looked.

For the clean-up of the registry (nodes-154):

- `images[].tags` and `images[].digests` are **all** full names of an image; `repository`, `tag` and `digest` are one of each. A list is left out when the image has none. For an agent from before, the control service fills them from that one.
- `lookedAt` is when the agent began its last good look, by the clock of the machine but never later than its report. A new time alone makes no new report. An agent from before does not say it, and repeats its list with every report. For it `lookedAt` is the older of the last report that had the list and the last look of its clean-up (every 10 minutes), which fails when its looks do. Without a clean-up it is the former.
- `lookedAt: null` is **no list yet**, so nobody knows what the node has. `lookedAt` with `images: []` is a node without images.
- When a node is removed, deleted or joins again, the images that its machine had count as in use for 24 hours: `GET /nodes/api/pins/images` names them with the reason `REMOVED`. A removed node also still lists them, with `removedAt`. One that joined again does not: its list is empty and without a time until the new agent has looked.

- **Platform objects only.** Everything that belongs to somebody else on the machine is excluded:
  - **Images (`GET /nodes/api/nodes/{node}/images`):** images used by a platform container (managed `qits.nodes.id`, mirror `qits.nodes.mirror` / `qits.system.runner.mirror`, relay `qits.nodes.relay`, or a Swarm task container of a platform service), images used by a platform Swarm service (`qits.nodes.id` or `qits.platform.deployments.application`), images matching `cleanup.imagePrefixes`, or untagged images remembered as platform-owned.
  - **Volumes (`GET /nodes/api/nodes/{node}/volumes`):** volumes carrying `qits.nodes.id`, mirror volumes, shared volumes named in `wanted.containers`, or volumes mounted by a platform container or platform Swarm service.
  - **Configs (`GET /nodes/api/nodes/{node}/configs`):** on Swarm manager nodes, Swarm configs carrying `qits.nodes.id` or referenced by a platform Swarm service. Only metadata (`id`, `name`, `createdAt`, `updatedAt`, `usedBy`) is read—never `Spec.Data`.
  - **Secrets (`GET /nodes/api/nodes/{node}/secrets`):** on Swarm manager nodes, Swarm secrets carrying `qits.nodes.id` or referenced by a platform Swarm service. On the wire and in every API answer, a secret has **only `{"name": "<name>"}`**—never a value, id, or label. The control service unions reported Swarm secret names with the `secretNames` of managed containers and platform Swarm services running tasks on the node.
- Ephemeral terminal containers (`qits.nodes.terminal`) are excluded from platform container counts, orphans, and cleanup.

### 24.2 Terminals (`EXEC` and `GLANCES`)

An agent that supports terminals announces `"terminal"` in `AgentContainerReport.abilities`. Nothing new listens on the node: the agent opens an outbound full-duplex stream to the control service over its existing HTTP/2 connection.

- **Authorization.** Opening (`POST /nodes/api/nodes/{node}/terminals`), attaching over WebSocket (`GET /nodes/api/terminals/{terminal}` with `Upgrade: websocket`), and closing (`DELETE /nodes/api/terminals/{terminal}`) require a non-service caller holding `qits:admin`, `qits:admin-agent`, or `qits:desk-admin`. Platform service clients (`qits:system`), `qits:agent`, and `qits:desk` are always refused with `403`. Plain HTTP `GET /nodes/api/terminals` and `GET /nodes/api/terminals/{terminal}` take the reader roles. Terminal routes have no `x-qits-action`.
- **Wakeup via `WantedList.terminals`.** When a person opens a terminal, the control service places a `WantedTerminal` entry in the node's `WantedList` and wakes the node's long-poll (`GET /nodes/api/agent/containers`). Once the agent connects to `POST /nodes/api/agent/terminals/{terminal}`, the entry is dropped from `WantedList`.
- **Outbound HTTP/2 binary frame stream (`POST /nodes/api/agent/terminals/{terminal}`).** Authenticated with `Nodes-Agent-Token`. Runs over the docker agent's existing HTTP/2 `*http.Client`, so relayed nodes stay within `forwardsPerNode = 2` TCP connections and require zero extra ports or connections. Frames are `[kind: 1 byte][length: 4 bytes uint32 BE][payload]` (max payload 64 KiB):
  - `0x01` `Ready` (agent → control): PTY is started and live.
  - `0x02` `Data` (bidirectional): raw PTY bytes.
  - `0x03` `Resize` (control → agent): `cols` uint16 BE, `rows` uint16 BE.
  - `0x04` `Exit` (agent → control): exit code int32 BE.
  - `0x05` `Error` (agent → control): UTF-8 error message if starting failed.
  - `0x06` `Close` (control → agent): terminate session.
  - `0x07` `Ping` (bidirectional): keepalive every 20 seconds so relayed connections never hit `forwardIdle`.
- **Browser WebSocket (`GET /nodes/api/terminals/{terminal}`).** Enforces CSWSH `Origin` validation (same host, loopback, `https://qits.<domain>`, `https://<label>.qits.<domain>` excluding `public`, `https://nodes.<domain>`), accepts subprotocol `qits.bearer`, replays a 64 KiB UTF-8 scrollback buffer on attach, supports multiple attached clients, accepts JSON `{"type":"data","data":"..."}` and `{"type":"resize","cols":N,"rows":M}` frames, sends valid UTF-8 text frames, and closes with `1000` after `\r\n\x1b[33m[terminal exited (code N)]\x1b[0m\r\n`. Limits: 4 per node, 16 globally; idle timeout 15m; linger 30s.
- **Agent execution.**
  - `EXEC`: validates `shell` (`bash` or `sh`) and verifies defense-in-depth that the target container is a running platform container before calling Docker Engine `POST /containers/{id}/exec` + hijacked `POST /exec/{execID}/start` with `TERM=xterm-256color` and a per-session `QITS_TERMINAL=<id>` environment tag (leaving all other container environment variables intact). Docker Engine API provides no `/exec/{id}/kill` endpoint and `nodes-agent-docker` runs with `ProtectProc=invisible` and no `CAP_KILL`. On close of an `EXEC` terminal, the agent first sends `\x03` (`SIGINT`), pauses briefly, sends `\x04` (`EOF`), pauses briefly, and closes the attached stream so normal interactive shells exit cleanly and report their exit code. It then runs a bounded, non-interactive follow-up cleanup exec (without `QITS_TERMINAL` in its own environment and with all stdio unattached/discarded) that scans `/proc/[0-9]*/environ` for exact `QITS_TERMINAL=<id>` matches (skipping PID `1` and its own shell PID), sends `SIGTERM`, sleeps 1 second if any matched, re-scans, and sends `SIGKILL` to any survivors — terminating processes that ignore `SIGINT`/`SIGHUP`/`SIGTERM`, run in raw mode, sit behind a long paste, are outer nested shells, or are background jobs, while leaving PID `1`, other container processes, and concurrent terminal sessions untouched. Remaining OS-level limits: processes that scrub `QITS_TERMINAL` from their environment or set `PR_SET_DUMPABLE=0`, containers lacking `sh`/`tr`/`grep` or `/proc`, and an abrupt `SIGKILL` of the agent itself may still leave processes running until they exit or the container stops.
  - `GLANCES`: per-node singleton (`200` on concurrent/repeat open). When missing and hosted on `registry.qits.<domain>/`, pulls the pinned Glances image (`Dockerfile.pins`, `QITS_NODES_GLANCES_IMAGE`, also listed in `GET /nodes/api/pins/images`) using a short-lived zero-role `image-pull` token (`qits-5487`, username `token`) commissioned from `qits-idp`, sealed for the node's `sealingKey`, and revoked immediately after `OpenTerminal` finishes (the control service's own token is never sent to a node). Creates ephemeral container `nodes-terminal-glances-<id[:8]>` labelled `qits.nodes.terminal=<id>` (`AutoRemove: true`, `PidMode: host`, `NetworkMode: host`, `/var/run/docker.sock:/var/run/docker.sock:ro`, `Memory: 256 MiB`), attaches over hijacked `/containers/{id}/attach` + starts it, and force-removes it (`DELETE /containers/{id}?force=1`) on close/exit and on agent boot sweep.

## 25. The list of nodes

It is the control service's own (nodes-143). A node has an `id` that never changes, and a name, which the answers call `target`. All of this
works without qits-system. The calls are for the roles that may change nodes.

| Call | What it does |
|---|---|
| `POST /nodes/api/nodes` `{"name": "buildbox"}` | creates a node, which no machine is yet. `201` |
| `POST /nodes/api/join-tokens` `{"target": "buildbox", "create": true}` | creates it and invites its machine (section 5) |
| `PUT /nodes/api/nodes/<node>/name` `{"name": "builder"}` | renames it. Its id, address, keys, containers and services stay |
| `DELETE /nodes/api/nodes/<node>` | takes it out of the network. It stays in the list with its settings and containers |
| `DELETE /nodes/api/nodes/<node>/entry` | deletes it from the list, with its settings, joined or not |

A name is a DNS label, so 1 to 63 characters of `a-z`, `0-9` and `-`, with none of `-` at its ends, and no UUID: else `400` `invalid-request`.
`409` `name-taken`: another node has it.

**A deletion is refused** with `409`, and the message names what is there:

| Code | When |
|---|---|
| `has-containers` | containers have their place on the node and are not given up |
| `has-services` | it is the last manager here of a swarm with services that are wanted, or tasks of a swarm run on it |
| `has-allotments` | services still have an allotment there (section 14.11). The lists of other services, such as the placement of qits-workspaces, are not known here |
| `share-in-use` | other nodes use its shared network, or it is the entrance of the devices |
| `has-leftovers` | volumes, or given-up containers whose end it has not confirmed, are still on the machine; or it is not known whether, because the machine has left the network or its agent has not reported its volumes. With `?leaveBehind=true` it is deleted all the same |

**Nothing on the machine is removed.** The answer, `{"id", "target", "volumes", "containers"}`, names what is still there as far as was known: nothing for a machine that had left the network, so delete a node without removing it first. The agent, the
images and the directories below `/srv` stay too. The agent is not heard any more; `sudo nodes-agent uninstall` takes it away.

**While qits-system has targets**, both lists agree in one direction:

- A new target gives a node, with the target's id. When a node of its name is there and has no target, that node is the target's, and no second one is made.
- A deleted target changes nothing here. A deleted node does not come back with its target.
- A node follows the new name of its target until it is renamed here. From then on its name here counts, and that of the target stays as it was.
- When another node has the new name of the target, the node keeps its name of before, and a warning is logged. It follows once the name is free.
- The calls take the id of the target for the node too, also where the two differ.

## 26. Public-endpoint nodes

A `public-endpoint` node (`nodes-156` / `qits-5995`) is a machine that runs standalone `public-ingress` without WireGuard, Docker, swarm, or the node agent. The platform initiates management connections to it over port 8443 (`public-ingress-mgmt/1` ALPN + mTLS); the machine never joins the WireGuard network.

- **Schema & invariants:** `node.kind` is `'node'` (default) or `'public-endpoint'`. A database `CHECK` constraint (`node_public_endpoint_columns`) forbids WireGuard, agent, proxy, usable-memory, swarm-subnet, or allotment columns on `public-endpoint` rows. `public_address.port` is `NULL` for public endpoints and required `1..65535` for ordinary WireGuard gateways. Per-endpoint management state lives in `public_endpoint` (`management_port`, `cert_fingerprint`, `pinned_at`, `enroll_token_hash`, `enroll_expires_at`, `key_id`, `key_expires_at`, `outside`, `pinned_version`, `script_sha256`).
- **Creation & bootstrap (`POST /nodes/api/public-endpoints`):**
  - Resolves the newest `public-ingress` release in private `qits-artifacts` that has both `public-ingress-linux-amd64` and `public-ingress-linux-arm64` **and** both detached `.sig` files (fails closed with `503` if any binary or `.sig` is absent).
  - Reads the management client CA PEM (`QITS_TRUST_ANCHORS`) and non-retired Ed25519 daemon release-signing public keys from `qits-release` (`GET /release/api/signing-keys/daemon`), failing closed with `503` if either is unavailable.
  - Generates a one-time `enrollToken` (`qits_pe_<base64url(32B)>`), stores only its raw 32-byte `SHA-256` (`enroll_token_hash`), and pins `pinned_version`.
  - When `outside=true` (default): opens the public `/join` door, issues a download key, renders `public_endpoint_install.sh` embedding the pinned version, binary SHA-256s, management CA PEM (`--mgmt-ca` + `--ca-sha256`), and daemon signing public keys (`--signing-key-file`), stores it in `join_script`, and returns a script-hash one-liner (`line`). The installer downloads both the binary and `.sig` from `/join/public-ingress/{version}/{file}` (failing closed if `.sig` is missing) and invokes `public-ingress install`.
  - When `outside=false` (day-0 / DR): skips the public door and returns `sshFallback` (`scp` + `ssh` commands passing `--mgmt-ca`, `--ca-sha256`, `--signing-key-file`, `--sig`, and `--version`).
- **Invitation-only binary & signature streaming (`GET /join/public-ingress/{version}/{file}`):** Key-gated at the public ingress (`.config/qits/endpoints.yml`), allowlisted strictly to `linux-amd64`, `linux-arm64`, `linux-amd64.sig`, `linux-arm64.sig`, and served only while an unexpired, unpinned `public_endpoint` pins `version`. Streamed directly from private `qits-artifacts` without buffering in memory (`Cache-Control: no-store`, `Referrer-Policy: no-referrer`). Returns `404` once pinned, deleted, or expired, or for unreferenced versions.
- **HMAC-verified certificate pinning (`PUT /nodes/api/public-endpoints/{node}/pin`):** Accepts `certDer` (standard base64 of the leaf DER) and `hmac` (64 lowercase hex), verifies `HMAC-SHA256(enroll_token_hash, certDer)` in constant time against the unexpired `enroll_token_hash` (`403 hmac-mismatch` on mismatch, `409 enrollment-not-open` if expired/already pinned, `409 not-a-public-endpoint` for ordinary nodes), derives `cert_fingerprint = hex(SHA-256(certDer))`, pins it, clears enrollment state, and immediately revokes the download key.
- **DNS & strict exclusion:** `GET /nodes/api/names` emits `public.<name>` and no private `<name>`, sharing the 300-name `qits-dns` budget. `ListRooms`, peers, gateways, devices, direct connections, suggestions, resources, cleanups, mirrors, swarms, agent updates, metrics, and `Sync` exclude `public-endpoint` rows. Ordinary-node write routes refuse `public-endpoint` targets with `409 public-endpoint-unsupported`. `DELETE /nodes/api/nodes/{node}/entry` removes a `public-endpoint` without requiring `leaveBehind=true` and revokes any active download key.

