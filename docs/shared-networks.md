# Shared networks: the design, the plan and its trials

How it works for who uses it is in the [README](../README.md#shared-networks), the wire in the [contract](contract.md), section 19. This is why it is so, and the order in which the first machines get it.


Design, 2026-12-27, second version, after its review (section 13 has what changed). Nothing on the platform was changed for it. Code read: nodes-control-goservice `66cd8b2`, qits-gateway-service
`5f56f12`, qits-network-access-goservice `fbf2bba`, qits-dns-service `98fc27d`, qits-deployments-goservice `d0452b8`, and `origin/main` of the
runner of qits-system. Marks: **[live]** read from the running platform, **[code]** read in code, **[kernel]** from my knowledge of
Linux or Docker, not proven here. Each [kernel] point has a test in section 9.

## 0. The decision

1. **An admin says which network of a swarm is shared** (today `qits-private`, `10.231.0.0/20`). The control service puts it in the peer list.
   Nothing is shared by default.
2. **The agent carries the packets** through the tunnels that exist. On a node that uses it, the agent adds two routes to `nodes0`, one for each half of
   the subnet (`10.231.0.0/21` and `10.231.8.0/21`). They win against the old VPN's `/20` without touching it, and vanish with the agent's process.
3. **On the other side a small container, the relay, takes the packets into the swarm's network.** It is the data part of qits-gateway without its WireGuard:
   it ends each TCP connection and opens a new one to the service. Agent and relay talk over a unix socket.
4. **The relay lets through only addresses of services, and only TCP 443** (and DNS at one address). Tasks, machines, Postgres and the Docker API stay closed.
5. **The way to the control service is the same way.** The platform host sends its own traffic to its own relay, without any tunnel. So nothing special is built for
   criterion 5; the existing way through another node (port 27813) stays as the reserve.
6. **Every change on a node is a trial that undoes itself.** The agent takes the routes back by its own clock unless the confirmation has reached it over the new way.
7. **Neither process gets a new right.** The first one gets a watchdog with release 3.

Four releases, each without effect until a switch is set, then the steps of switching. `ubuntu-16gb-fsn1-1` has to *share* early, which adds one container and changes no route there.
It *uses* the new way last.

## 1. Today

### 1.1 A workspace on ws-proof to `workspaces.qits.<domain>`

1. **The name.** Two kinds of containers:
   - Made by the runner (`ws-1000089`, all release containers): created with `--dns 100.96.0.1, 192.168.188.1` [live: `qits targets leases`]. `100.96.0.1` is the
     **old VPN's gateway**. It passes port 53 to `<env>-qits-dns:5300`.
   - Made by nodes-control (`ws-1000178`, `ws-1000335`): no DNS setting [live], so the resolver of the machine.

   Both get `10.231.1.169`, the service's virtual address (VIP). **The public zone has the same private addresses** (`ANSWERS ZONE`, zone mode `write`) [live], so
   any public resolver answers the names too.
2. **Out of the container.** Default route to the bridge of the machine. Docker's masquerading replaces the source by the address of the outgoing interface, `100.96.0.10`.
3. **The route.** `10.231.0.0/20` goes to `qits0`, the interface of `qits-node-tunnel` [code: `up_linux.go`].
4. **The old tunnel** to the public address of the machine, port `47812/udp`, qits-gateway, a swarm service in host port mode on `ubuntu-16gb-fsn1-1`.
5. **qits-gateway** ends the connection, dials `10.231.1.169:443` from its own address in `qits-private`, and copies. The service sees the gateway's address.
6. The swarm sends the VIP to a task.

A service in another swarm would go the same way, over `docker_gwbridge`. Nothing in `qits-private` can call a service elsewhere today.

### 1.2 A computer and a phone

| | Computer with the companion | Computer that is a node | Phone or plain WireGuard |
|---|---|---|---|
| Tunnel | container with a peer of its own | `qits0`, as above | peer of qits-gateway |
| Who uses it | a proxy on `127.0.0.1:47813` | every program, by the route | every app, by `AllowedIPs = 100.96.0.1/32, 10.231.0.0/20` |
| Names | resolved in the tunnel at `100.96.0.1` | systemd-resolved sends `~<domain>` to `100.96.0.1` while the handshake is fresh; else public DNS | `DNS = 100.96.0.1` for **all** names |

### 1.3 What depends on the old VPN

- **The way:** everything. `10.231.0.0/20` is reached over 47812 only, by the platform host too.
- **The control service:** `nodes.<domain>` is `10.231.7.33`. All four agents need it, or another node that has it.
- **The names: no,** for whoever uses a normal resolver. **Yes** for phones and for each container of the runner. Those lists are fixed when the container is made. With the old VPN
  off, such a container asks a dead address first and waits for each name. New ones are fine: the runner asks `100.96.0.1` before each create and leaves it out when it is silent [code: `internal/edge/tunnel.go`].
- **Agents' model calls** that go through qits-egress (`10.231.13.29`) take the same route. A mistake on `ws-proof` can silence the agents there, not only their `qits` calls.
- **On the platform host** the services talk inside the overlay, and so do the runner and its release containers. The *host's* route carries only host programs: nodes-agent, and Docker when it pulls from `registry.qits`.

### 1.4 What was measured

- A sample of the gateway's flow log (its newest 1000 TCP flows, some minutes): **only port 443**, plus DNS. The three other ports in it were my own test calls. The buffer is short, so S0 (section 6) read it for some hours.
- The gateway has sent 64.9 million TCP segments and repeated 1.29 million: **2 % loss** on this route.

## 2. The design

### 2.1 Overview

```
ws-proof                                            ubuntu-16gb-fsn1-1
container -> bridge, masquerade (100.97.0.2)        nodes-agent                      relay container
  -> route 10.231.0.0/21 dev nodes0                   from tunnel: source is a node,   gVisor + kernel TCP (BBR)
  -> nodes-agent: which node has 10.231.1.169?   ==>  target in my shared subnet  ==>  VIP in the list? port 443?
     WireGuard tunnel (direct or through gateway)     unix socket                      dial 10.231.1.169:443 in qits-private
```

### 2.2 Routes, and who announces them

**The admin decides, the control service publishes, the agent checks.** An agent's report never creates a route: a node in wrong hands could otherwise claim any subnet.

Two settings:

| Setting | Values | Roles |
|---|---|---|
| shared network **of a node**, a manager of a swarm | network name, its subnet as confirmed by the admin, TCP ports (default 443), DNS service | those that may write `swarm-subnet` |
| use, **for each node and each shared subnet** | `off` (default), `trial`, `on` | the same |

New fields in the peer list. Old agents ignore them. A share that is new is used by nobody until each node is switched for it:

```json
"self":  { "shares": [ { "network": "qits-private", "subnet": "10.231.0.0/20", "ports": [ 443 ],
                         "dns": "dev-qits-dns:5300" } ],
           "uses": [ { "subnet": "10.231.0.0/20", "state": "trial", "id": "<uuid>", "seconds": 600 } ] },
"peers": [ { "id": "...", "shares": [ { "subnet": "10.231.0.0/20", "check": "10.231.7.33:443" } ] } ]
```

`check` is a service of the share that the sharing node itself reached through its relay. The users of the share test their way with it (5.1). `shares` stands at the node that the admin chose. It does not follow the acting manager: a change of that one comes from reports, and nothing that agents report may move a route. The reports get `shares` (state, number of VIPs, problem) and `uses` (state, since, problem).

**A share is refused** (`409`, with the conflict) when its subnet

- is not private (`10.0.0.0/8`, `172.16.0.0/12`, `192.168.0.0/16`; **not** `100.64.0.0/10`, where the VPNs are), or is larger than `/16` or smaller than `/28`;
- differs from what the node reports for that network;
- overlaps another share;
- overlaps a local network or a Docker network of any node, also one inside the range of its swarm.

An overlap with the *range* of another swarm is no conflict. **`workstation` and `ubuntu-16gb-fsn1-1` both have `10.0.0.0/8`** [live], and neither can change it. What counts is
the shared subnet:

- `10.231.0.0/20` is fine on `workstation`. Docker hands out `10.0.0.0/24`, `10.0.1.0/24` and so on, and is far from 10.231.
- `10.0.1.0/24` can never be shared: it is `nodes14-check-net` on `workstation` and `qits-net` on the platform host. So a network that is to be shared is made with a subnet of its own
  outside `10.0.0.0/8`, as `qits-private` was given one. `create.subnet` of a service request does that already (contract 16.1).

**The agent checks again.** It refuses a share that is not private or not `/16` to `/28`, whatever the list says. And before it adds a route: no overlap with an address or a more specific route of this machine, its nameservers, its default gateway, or an address
that a tunnel of this network calls. `10.255.255.254` on `workstation` is outside `10.231.0.0/20`. An endpoint inside a shared subnet is refused, or a tunnel would run in itself.

### 2.3 Into the swarm: the choice

| | How | Verdict |
|---|---|---|
| A. Container as a router | forwards packets, masquerades, filters with nftables | The least code. But TCP then runs from end to end, and services send with their default congestion control. At 2 % loss that is what qits-5389 fixed yesterday: 0.8 against 21 MB/s. I also could not prove that a VIP answers forwarded packets |
| B. Agent enters a namespace | `setns` into a network of Docker | Needs `CAP_SYS_ADMIN` and `RestrictNamespaces=no`, for the process that faces the network. It relies on Docker's internals. **No** |
| C. L4 in the agent | the agent ends the TCP connections | It still needs something inside the network. It puts all buffers into its 128 MiB, and each update of the agent cuts every connection. **No** |
| D. A node inside the swarm | a second agent in a container, with key and address | Elegant, no socket. But a node is a target of qits-system, traffic is encrypted twice on the platform host, and a new kind of member has to be managed. **No** |
| E. qits-gateway takes both | it gets a second entrance | Both ways then fail together, and it is to be removed (qits-4989). **No** |
| **F. L4 in a small container** | the agent hands over packets; the relay ends connections | **Chosen** |

**Why F:** the hard part exists and runs in production: `forward`, `kerneltcp`, `netstack`, `memlimit`, about 2,400 lines with their tests. WireGuard is only its outer
layer (`tun.Device`), and a socket takes that place. The code *moves* here, and the gateway is deleted later.

### 2.4 The relay

- **At most 512 TCP connections and 256 UDP sessions** for each source node, half of all, so that one node cannot use up the 1024 and 512 of all. Until 2026-12-28 it was 256 TCP: jobs of one machine opened 400 at once, and a part was refused.
- **At most a quarter for all devices together** (100.99.0.0/24: 256 TCP, 128 UDP), and half of that for one. Only flows of devices make room for theirs.
- **Log:** Docker's, at most 3 files of 10 MB. The connection log is in there and stays on the node.
- **Program:** `cmd/nodes-relay`, a binary of its own, embedded in `nodes-agent`. It imports no qits library, so only a real change of the relay replaces the container. A release that
  only changes the agent keeps it, and with it all connections on this side.
- **Image:** made on the machine from the embedded binary (`POST /images/create?fromSrc=-`). **It needs no registry.** The registry is behind the relay, and that would be a circle. The container is made by the image's ID, never by its name.
- **A new relay has to prove itself:** when no TCP connection through it reaches a service within 30 s, the docker process puts the last one back. It keeps that program and how its container was made, so a clean-up of images takes nothing away, and does not try the same new one again.
  The new container is made before the old one goes. It is judged whenever another one ever worked here, and only while the agent beside it is there.
- **The proof is the relay's own:** its tester opens a TCP connection through the whole path of the packets to a service every 30 s. The answer goes to the agent over the socket and to the docker process in a file.
- **Container:** `nodes-relay-<network>`, made and kept by `nodes-agent docker`. Network: the shared one. Restart `unless-stopped`, read-only, all capabilities dropped but `NET_ADMIN`, which is
  given up before the first packet. Docker hands `/dev/net/tun` in, so it needs no `MKNOD`. No published port, 512 MB. Label `qits.nodes.relay`, not `qits.nodes.id`, so that nothing takes it for an orphan.
- **Attachable:** a plain container can join `qits-private`: the runner's container on the platform host does [code]. The docker process checks `Attachable` and reports a problem otherwise.
- **The services it may reach:** the docker process reads the VIPs of that network from the swarm every 10 s, and writes them to a file that the relay
  reads. **When the docker process is dead, or its reading fails or is empty, the last list stays.** An update of a service keeps its VIP; only a new service has to wait.

**It dials only through its interface in the shared network** (`SO_BINDTODEVICE`), and refuses when that is not there. Else a relay that has lost it would call by its default route: to the host, whose own
route leads through `nodes0` back into the relay, round and round. Two tests: `TestThrough` with the loopback device, in every build, and one with the relay's real rights (13.1).

Rules of the relay, in this order:

| Target | |
|---|---|
| first address of the subnet (`10.231.0.1`), port 53 UDP and TCP | Docker reserves the address and gives it to nobody. To `dns` of the share: the tunnel view of qits-dns, as `100.96.0.1:53` today |
| a VIP of the list, on a port of the share | dialled |
| everything else: tasks, the relay, `docker_gwbridge`, other addresses | refused |

### 2.5 The socket between agent and relay, and the rights

- The **agent listens** at `<its state directory>/relay/relay.sock` (`SOCK_SEQPACKET`, one IPv4 packet in each message). Docker mounts only that subdirectory into the container.
- The directories above it are readable by the agent and root only, so no other user of the machine gets there, though the socket itself is open. It is in the *state* directory because the runtime
  directory is deleted at each stop, and the mount would point to nothing.
- When the relay goes, the agent waits for the next connection. A full queue drops packets and counts them; nothing blocks. Both ends ask for socket buffers of at least 4 MiB: with the kernel's default a burst of a few dozen packets would be lost.

| Process | Has today | Needs more |
|---|---|---|
| `nodes-agent` (own user) | `CAP_NET_ADMIN`, netlink and unix sockets | **nothing**: that right covers routes |
| `nodes-agent docker` (root) | Docker's socket | **nothing** |
| relay | | `NET_ADMIN` in its own network namespace, at the start only |

### 2.6 Changes in the mesh

- `depart` (from the kernel): a target in a shared subnet of a peer goes to that peer. A target in this node's own share goes straight to its relay, **but through the same firewall**, which notes the conversation.
- From the relay to this machine: only to this node's own address, and only as the answer to a conversation that the firewall knows. So nothing in the shared network can open a connection to the platform host.
- `arrived` (from a tunnel): a packet whose target is in this node's share, and whose source is the sending node's own address, goes to the relay. A packet whose source is in the sender's share is an
  answer: it passes only when the firewall knows the conversation, never because of `allowedPorts` or port 27813. In the first 10 minutes after the agent's start it also passes parts of TCP connections from before,
  as between nodes; for the node's own relay it does not.
- WireGuard's `allowed_ips`: a peer that shares may also send from its shared subnet, in the direct tunnel and in those through a gateway. The gateway in between still sees sealed packets only.
- `Forget` also ends the conversations with a peer's shared subnet.

### 2.7 Return traffic, sources, connection tracking

- **Sources:** other nodes see `100.97.0.<n>`: Docker masquerades for containers and for services (`docker_gwbridge`). A service sees the relay's address, as it sees the gateway's today.
- **Answers** come back through the same relay and tunnel. The agent's firewall already lets in only answers to what the machine began.
- **The machine's firewall:** the same as for `qits0`: Docker accepts what leaves a bridge, and answers. The agent changes no firewall rule.
- **Switching resets connections.** A masqueraded connection whose interface changes is dropped by the kernel, begins anew and gets a reset [kernel]. A program of the host itself keeps its old
  source address. For those the agent answers TCP packets with a foreign source with a reset, so that they end at once instead of hanging, and only when their target is in a share that this node uses.
- **The old conntrack fault goes away:** nothing is published, so no port mapping changes when the relay is replaced.
- **An update of the agent removes `nodes0` for about two seconds,** and the routes with it. Connections of containers through this node may be reset, each time. Today the agent's updates touch only its own
  traffic. T1 measures it. If it hurts, systemd can keep the device over a restart (`FileDescriptorStoreMax`); that is a later change of the unit.

- **Without the old VPN there is no way back for the packets.** When a trial ends or the agent dies there, packets to the shared subnet follow the default route: to the router of the LAN, or at a hoster to the
  provider's gateway. They get no answer. What a program sends unencrypted could be read there; port 443 is TLS, DNS questions are not. So the old VPN stays on during each trial, and 5.4 has its own timer.

### 2.8 MTU, IPv6, WSL2

- **MTU 1280,** as `nodes0` has (the old VPN: 1380). Containers have 1500 and learn the smaller size from the machine, as today. The relay's own TCP takes its size from its device. No clamping.
- **IPv6:** not carried. Services have IPv4 addresses only, and a question for an IPv6 address gets an empty answer. The tunnels themselves run over IPv6 as before.
- **WSL2:** `workstation` is one, and its agent already has `nodes0` and routes there. Only outgoing traffic matters for using. Sharing works too: the relay publishes nothing.

## 3. What may reach what

| From | To | |
|---|---|---|
| container, service or program on a node that uses it | service VIP of a shared network, TCP 443 | yes |
| the same | Postgres and all other ports, tasks | no |
| any node | ports of another machine, Docker's API, its containers | no, unchanged: `allowedPorts` and 27813 only |
| a shared network | a node, through the relay | no: the relay only dials inwards, and the agent sends out only answers with a source in the share |
| internet | anything here | no new port |

**What an attacker with root on one node gains:**

| | Old VPN, today | New way |
|---|---|---|
| `qits-private` | each address and port: **Postgres on 5432** [live], each task, port 8080 without TLS | service addresses on 443, which check every caller |
| services in other swarms | nothing | the shared ones: **this is new**, and it is the purpose |
| pretend to be another node | no | no: key and address belong together |
| attract traffic for a subnet | no | no: only an admin shares one |
| answer in the name of services | no | only as the node that shares them. TLS protects 443; DNS answers are not protected |

- Until the old VPN is off, the old column still holds. The gain comes with qits-4989.
- **The control service in wrong hands** could send traffic for private subnets elsewhere. qits-network-access can do that today. The agent's own checks bound it.
- **A fault in the relay** puts an attacker into `qits-private`, as one in qits-gateway does. The relay has no key and no sign-in; the gateway has both.

## 4. The way to the control service (criterion 5)

| Agent on | Way with the old VPN off everywhere |
|---|---|
| the platform host | route to `nodes0`, own agent, socket, own relay, `10.231.7.33`. No tunnel, no other node |
| any other node | route to `nodes0`, tunnel to the platform host, relay |
| a node whose route is off | as today: port 27813 of another node, which goes one of the two ways above |

**Why there is no circle.** What each part needs at its start:

| Part | Needs | From |
|---|---|---|
| tunnels, routes, shares | the peer list | `state.json` on the machine |
| relay | binary, network, VIPs | the agent's file; Docker; Docker, or the last list |
| address of the service | name | public DNS; else the last addresses in `state.json` |
| the control service itself | Docker, Postgres | the swarm, inside the overlay. It needs no agent |

- **Restart of the platform host:** Docker starts swarm and relay; the agent starts from its saved list. If Docker cannot start the relay because the overlay is not ready yet [kernel], the docker process
  starts it again every few seconds. The others' tunnels come back by themselves.
- **Restart of the service:** its VIP stays, so the agents only call again.
- **All agents at once:** each starts from its own disk. Nobody waits for the service.
- **The service moves to another node:** its new swarm has to share a network *first*. Then the public name gets the new address. A node that was away and does not know the new share
  goes through another node on 27813. If all nodes that it knows are gone, it joins again, as today.
- **What stays:** with the relay on the platform host dead, nobody reaches the control service or any other service from outside that swarm. The same is true of qits-gateway today. The tunnels and all
  containers run on.

Contract, section 1, says that the first try may not depend on the tunnels. The new sentence: *it may use a shared subnet, because routes and tunnels start from the saved list and never ask the service.*

## 5. Beside the old VPN, and the way back

### 5.1 Neither takes the other's routes

- The old one has `10.231.0.0/20 dev qits0`. The new one adds the two `/21`. The longer prefix wins whatever the metric. The agent never reads, changes or removes a route that is not its own.
- Interfaces, ports (47812 and 27812), addresses and processes are separate. The companion has a stack and tunnel of its own, so **it works whatever the host's routes say**.
- **The check of a way is a TCP connection** through the kernel, the tunnel and the relay to the `check` service of the share, every 30 s. A ping would prove nothing about TCP. When it fails, the use says so
  at once as its problem, and is tested again every 5 s; two good checks in a row take that back. After a minute of failures the
  agent looks for a reserve: another route that covers the **whole** subnet, over which the same connection succeeds. Only then it takes its own routes back. Otherwise it **keeps** them: when the service
  or the platform is down, or the old VPN is gone, a withdrawal would only add a fault.
- It adds them again after three good checks in the tunnel, and waits longer after each change (up to 15 minutes), as each one resets connections.
- **After a restart** an agent whose use is `on` adds its routes as soon as one path to the sharing node is up. It asks nobody first.

### 5.2 A trial undoes itself

`trial` with an id and a time. The agent does this alone:

1. Its checks (2.2), and a path to the sharing node. If not: no route is added, and the report says why.
2. It writes the trial to `uses.json`, and then adds the two routes.
3. Within 20 s the check of the way has to succeed. When the control service's address is in the subnet, the agent also has to reach that. If not: routes back, state `failed`.
4. It reports `passed` and waits for `on` with the same id. The service refuses `on` with `409` unless the node has reported that this very trial passed and its time is not over.
5. When the time is over (10 minutes by default): routes back, state `expired`.

**What counts as the confirmation.** The review found that the first version could end in `on` without one: the agent saves a list before it applies it, and reads it again after a restart. So:

- `uses.json`, a file of its own, has the id of each trial with its end, each confirmed id, and what `use off` said. It is written before a route changes. A use that the list has no more is marked so: a trial has ended with that, one that was on keeps `on` with `unlisted` beside it, and goes on when the control service itself lists it again.
- `on` counts only for an id that is confirmed in there. A list from the disk never confirms.
- During a trial the agent asks for the list without an ETag, on a new connection bound to `nodes0`, never through port 27813. Only that answer confirms. A share without the control service's address
  (the test network) cannot be asked that way: there any fresh answer of the service confirms, as nothing real depends on that route.
- A trial that ended is never tried again, also after a restart. During a trial, a restart ends it.

**When the agent dies,** `nodes0` goes, and the routes with it. **When it hangs,** both stay, and its clock hangs too. So there is a watchdog of 30 s **while there are routes to a shared network**: the agent feeds it only while its packet loops
and the clock of its trials move, and systemd ends it otherwise. Without routes a hung agent harms nobody, and it only logs: so on a node without a use the watchdog can end nothing. **The program asks for it itself**, right before the routes, and ends it after them (`WATCHDOG_USEC` with sd_notify), and the unit has no `WatchdogSec`. So neither mix is a loop: an old program in the
new unit never asks and is never ended, and a new program in the old unit has nobody to ask.

What this does not cover: an agent that lives, passes the checks and still loses part of the traffic, such as large packets. So the person who confirms runs the test list of 5.4 first.

### 5.3 By hand

Each line works at the machine or over its LAN or public address, never through the mesh:

| Trouble | Command |
|---|---|
| traffic goes wrong on a node | `sudo nodes-agent use off` (new; also kept over a restart, until an admin sets it anew) |
| the agent is broken | `sudo systemctl stop nodes-agent`: `nodes0` and its routes are gone, the old VPN has everything |
| the relay disturbs the swarm | `sudo systemctl stop nodes-agent-docker && docker rm -f nodes-relay-qits-private` |

### 5.4 The old VPN off on a node (criterion 3)

The way back is set **before** the tunnel is stopped, by the machine's own clock. Nobody does it at the machine: 13.4 has how it is asked for. On the machine it comes to this:

```sh
sudo systemd-run --on-active=15m systemctl start qits-node-tunnel
sudo systemctl stop qits-node-tunnel
```

Then the test list: a name, an HTTPS call, a `git fetch`, an image pull, a file of more than 100 MB in each direction, from the host and from a container.

**First replace the containers with `100.96.0.1` in their DNS list** (`qits targets leases`, column `RESOLVERS`), or the off-switch makes each of their lookups wait. On `ws-proof` that is `ws-1000089` and the release containers.

## 6. The order

Conditions of the desk: first between two nodes other than `ws-proof` and the platform host; `ubuntu-16gb-fsn1-1` last; a way back without the nodes network and without a person.

**`qits-laptop` is the better first user of the new way.** It has no workspace and no ad-hoc agent, only release containers and one check container [live]. A maintenance window empties it.
`workstation` starts as the side that *shares*: that adds a container there and no route.

What a mistake cuts off:

| Node | |
|---|---|
| `qits-laptop` | running releases there. Its window ends them before |
| `workstation` | for the ad-hoc agents (the one that takes this ticket too) and the owner's sessions: `qits`, git, npm, image pulls and events, perhaps model calls. Processes and files stay. The owner's companion still works. Release containers there fail |
| `ws-proof` | the same for all workspaces **and the desk**, model calls through qits-egress included |
| `ubuntu-16gb-fsn1-1`, sharing | nothing that runs today uses the relay. The danger is memory (512 MB at most; about 10 GB are free) |
| `ubuntu-16gb-fsn1-1`, using | Docker's pulls, so deployments, and the agent's own calls. Services keep talking inside the overlay, and the public ingress is not touched |

| Step | What | Nodes | Hold releases of nodes-control |
|---|---|---|---|
| S0 | A reader of the gateway's flow log, from 2026-12-27 09:41 to at least 2026-12-27 11:12 UTC: **30410 TCP flows to port 443, 37055 UDP and 39 TCP to the DNS at `100.96.0.1`, nothing else.** Some seconds are missing where the stream was cut. This is part of one Sunday, not a week: what runs weekly or by hand is not in it | | no |
| **T1** | `workstation` shares a **test network** `172.16.32.0/24` with one test service. `qits-laptop` uses it as a trial. The routes lead only to the test network, so nothing real can be cut off | workstation, qits-laptop | **about 1 h** |
| **T3** | `ubuntu` shares `qits-private`. **No route changes there.** Then `qits-laptop` uses it, first beside the old VPN, then with it off for 15 minutes | ubuntu (container only), qits-laptop | **about 1 h** |
| **T4** | `workstation` uses it, then the old VPN off for 15 minutes. The ad-hoc agents are told before | workstation | **about 1 h** |
| T5 | `ws-proof`, when the desk agrees | ws-proof | **about 1 h** |
| **T5b** | The other direction (criterion 2): `ubuntu` uses the **test network** of `workstation`. Nothing real depends on the route | ubuntu, workstation | **about 1 h** |
| **T6** | `ubuntu` uses its own relay, then the old VPN off for 15 minutes there | ubuntu | **about 2 h**, and of all deployments for the time of the trial |
| T7 | Criterion 5: the old VPN off on all four for 15 minutes; then restart the service, then all agents | all | in the 2 h of T6, or a second window of 1 h |

- **Why hold:** a release that changes the agent updates it on all nodes, one after the other. That ends a trial and mixes two causes. Between the steps nothing is held. The times are estimates for people and
  machines; the last update of all four agents took 11 minutes.
- **At least a day between T3, T4, T5 and T6,** with the node on `on` and the old VPN running beside it as the reserve.
- T3 differs from "ubuntu last" on purpose: the services are there, so it has to share before anybody can use them. If the desk does not want that, only T1 can run.
- **A clock outside the agent before each trial on `ubuntu`** (`sudo systemd-run --on-active=20m systemctl stop nodes-agent`) is a condition of the desk. **Proposal, not decided:** drop it, because the watchdog does the same and was shown on a real systemd (13.4).
- **Before T6** the second way into the platform host (SSH at the public address, or the provider's console) has been tried. Without it T6 does not begin.
- A restart of the platform host is a window of its own with the owner. T7 does not need it, but the criterion "also after a restart of the node" does.

## 7. What qits-5485 and qits-5348 get from this

| Part, built once here | qits-5485 (proxy) | qits-5348 (devices) |
|---|---|---|
| shares in the list, and "which node has this address" | decides which hosts go through the network | decides what a device may reach |
| relay with VIP list, ports and limits | used as it is | the *only* target of a device's packets |
| DNS at the first address of the share | fallback where the home router hides private addresses | `DNS =` of its config. It has to answer **all** names, as a phone sends every question there |
| trial, checks and way back | moving `workstation` and `qits-laptop` off the companion | no |

- **qits-5485** then builds the listener, `CONNECT`, `/proxy.pac` and the limit to hosts of the platform. The companion's `decide()` can move over. It needs no tunnel and no packet code.
- **qits-5348** builds the device as a member, and in the gateway's agent a WireGuard peer on the outside tunnel (UDP 27812) whose packets may go to the relay only. The relay does not check source
  addresses, the agent does, so a range of its own for devices needs no change in the relay.

**Can both start after nodes-15, without qits-5342 and qits-5343? Yes, with four conditions:**

1. **The DNS address belongs to nodes-15** (it is in R3). Without it phones have no resolver once the old VPN is off. For nodes it is optional: public DNS has the names, and the resolver of the home router
   at `192.168.188.1` answered them today. A router that filters private addresses would not.
2. **Only while all services are in one swarm.** A phone's `AllowedIPs` are fixed in its config. As soon as qits-5343 puts a service into a second shared subnet, plain WireGuard clients need a new config. And the
   gateway then has to pass a device's packets on to another node, which is not in this design. qits-5348 has to say how; qits-5344 has to know of it.
3. **T3 is enough to build and try both,** as the platform host shares from then on. `needs: VERIFIED` waits for more than they need.
4. **qits-5485 needs `on` as the default for a new computer:** it has no old VPN to fall back to, so a trial protects nothing. The control service sets that at the join, once T6 is through, and it counts after the first check of the way has passed.

The runner of qits-system also needs a change **before the old VPN is removed** (qits-4989): `100.96.0.1` is fixed in its code, and in qits-bootstrap.

## 8. The releases

Each is harmless by itself: without the two settings nothing changes on any node.

| | Content | Effect without a setting |
|---|---|---|
| **R1** | Control service: both settings, checks, conflicts, new fields in list and report, contract section 19, CLI commands from the API | the list is the same as before |
| **R2** | Agent: shared subnets in the mesh, routes, trial, `use off`, reset for foreign sources, status. The socket, with nobody at the other end | no share, so no route |
| **R3** | Relay with the gateway's code and tests, DNS rule, embedded build; docker process: image, container, VIPs | no share, so no container |
| **R4** | What T1 to T7 found, `on` as the default for new nodes, which counts only after their first check of the way has passed, README and `first-machines.md` | |

R2 and R3 each update the agent on all nodes, the platform host last, and stop at the first failure. That order exists.

## 9. Tests

**Without a real node:**

| What | How |
|---|---|
| settings, conflicts, list, two swarms with `10.0.0.0/8` | tests of the service with its database; golden masters and pacts |
| routing in the mesh: direct, through a gateway, both directions, own share; forged sources; a target outside the share; 27813 and `allowedPorts` unchanged | whole agents in memory (`agenttest`). It has NAT, loss and cut lines |
| trial: no answer, answer but no service, `on` from the disk, `on` over 27813, time over, restart in the middle, twice the same id; `on` without a passed trial is a `409` | the same, with a clock of the test and a fake for the routes |
| all agents and the service restart together | the same, from saved states only |
| relay: rules, limits, memory, DNS | the gateway's tests, with a socket pair in place of WireGuard |
| container, VIP list, relay lost, overlay not ready, docker process dead | fake Docker (`enginetest`), which gets image import |
| state of the new agent is read by the old one | `oldstate_test.go` |

**The kernel, without touching a real network:** a script makes three network namespaces (container, machine, other side) with real `nodes0`, masquerading and a second tunnel with the `/20`. It checks: the halves win; they vanish
with the process; what a route change does to open connections; `rp_filter` 1 and 2; 1500 against 1280 bytes. It needs root and `/dev/net/tun`. **The containers of the agents allow
neither**, so `docs/trials/vm-trial.sh` runs it in virtual machines (13.1).

**Only on a real node:** the sandbox of the systemd unit with the socket and routes; a container on an encrypted overlay reaching VIPs; the order after a reboot; WSL2; BBR and speed at real loss, against the old VPN; what an
update of the agent does to open connections; ufw.

**The criteria:**

| | Shown by |
|---|---|
| 1 container to a service elsewhere | T1 with the test service, T3 with the platform |
| 2 services in two swarms, both directions | T3 or T4 with a service on `workstation` calling the platform, and T5b |
| 3 with the old VPN off | the 15 minutes in T3 to T6 |
| 4 machine ports stay closed | tests, and in T1, T3 and T5b: 22, 2375, 2377, 7946 and 5432 are refused from another node |
| 5 control service | T7, and one restart of the platform host |

## 10. Risks, the worst first

0. **A bad agent is no longer put back once the old VPN is off.** The runner of qits-system puts the old program back only while it reaches the control service itself. Without the old VPN it does that
   through this very agent: a new one that carries no traffic also silences the runner. **qits-4989 has to solve this first:** the judgement must be made on the machine, for example by the check of the
   way before and after the update, without asking the service. Until then the old VPN stays on every node.
1. **The platform host has one relay for everybody.** If it fails after the old VPN is gone, all nodes, workspaces and phones are cut off from the services. qits-gateway is the same single point today. So the
   old VPN stays on each node until its new way has run for days.
2. **Updates of the agent reset connections** of containers on that node (2.7). nodes-control is released often, at least twice today, though not each release changes the agent.
3. **Port 443 only** may close something that nobody remembers. S0 saw nothing in some hours; adding a port to the share is a setting.
4. **DNS lists with `100.96.0.1`** in running containers make everything slow, not broken, when the old VPN goes. It would look like a fault of the new way.
5. **The checks are green and the traffic is not** (large packets, one direction). Only the test list before the confirmation finds that.
6. **The flow log:** the gateway sends one record for each connection to qits-observability. The relay has no sign-in and only writes to Docker's log. Who talked to whom is then on the platform host only.

## 11. Not known

- Which ports are used in a week. S0 saw some hours of one day.
- Whether the release containers allow namespaces or a TUN device.
- Whether Docker starts a plain container on the overlay by itself after a reboot.
- Which ad-hoc agents on `workstation` call their model through qits-egress.
- Whether ufw runs on a node, and whether the owner has SSH to the platform host over its public address or only the provider's console.
- Whether `ws-proof` is a WSL2. It matters little here.

## 12. Decided without a question

- **Only port 443** by default. Another port is a setting of the share.
- **The connection log stays on the node.**
- **The second way into the platform host** is a condition of T6, not a question.

The owner is still needed for the windows and for one restart of the platform host. For what needs `sudo` at a machine today, 13.4 has a way without a person.

## 13. What the review changed

The check of the way is a TCP connection and only withdraws with a proven reserve (5.1); watchdog (5.2); `uses.json`, and no `on` without a passed trial (5.2); a new relay has to prove itself, and an empty
reading keeps the list (2.4); the runner's put-back as the first risk (10); log limits, connections for each node, image ID, socket buffers (2.4, 2.5); the own share passes the firewall (2.6); no swarm on
`qits-laptop` (6).

**What building R1 changed:**

- A share belongs to a **node**, not to a swarm (2.2). With the swarm as the owner, the acting manager would decide who announces the subnet, and that follows from reports.
- A trial also leaves the list 5 minutes after its time. An agent that has lost its `uses.json` would else begin an old trial again.
- Once a node uses a share, the control service must not be rolled back to a release from before R1: its lists have no `uses`, which means `off`.

**What building R2 changed** (branch `ticket/nodes-15`):

- **A withdrawn use also comes back when the other way stops working,** after three failed tests of it, without waiting for three good ones of its own. 5.1 had left a hole: with the old VPN switched off
  meanwhile, nobody would have had a route.
- **The key of the sharing machine is part of a confirmation.** With another key the routes go, and return after three connections through the tunnel. A trial fails then.
- **The watchdog looks at the one thing that matters:** packets that are stuck, or a route that is there although its time is over. A route that cannot be taken away counts, too. The end of the process takes it.
- **`use off` stops the agent, writes, and starts it.** So it works with one that hangs, and nobody writes over it. The nodes' network pauses for about two seconds.
- **A tunnel is never called inside a shared subnet:** refused before a route is made, and such packets are dropped later, or a tunnel would run in itself.
- **The sharing node may use its own share.** Release 1 had refused that, against T6 and section 4.
- **The watchdog is not in release 2.** The program can feed one, and does nothing without it; `nodes-agent.service` stays as it is. It comes with release 3, before anything can be used; a trial on a
  real systemd comes before the first use: an old program with a new unit would be ended every 30 seconds.
- The relay answers a connection only after the service behind it has taken it: the test of the way relies on that (R3, with a test).

**What building R3 changed:**

- **Only the users get in.** The control service gives the sharing node the list of the nodes that have a use (`self.shares[].users`), and its agent lets no other in and sends no answer to one. A service of before
  sends no such list: then every node gets in, so a way back of the service cuts nobody off. A node whose use has ended gets in for two more minutes: it hears of the end over this very way, and would hang for half a minute if the sharing node knew first.
- **The agent goes back to its own way.** An agent whose first call after a start went through another node stayed with that for as long as the connection lasted. Now it tries its own way again every minute.
- **One broken connection is no reason to avoid the straight way.** Each start of the control service breaks one. After the second within 5 minutes the calls go through other nodes first.
- **A new relay is judged whenever another one ever worked here,** also when that was long ago or its container is gone. When the fault is elsewhere, the old one comes back for nothing and the new one waits for
  the next release: that costs less than a bad one that stays.
- **A node with a problem stops the update,** also when its new agent has reported: one that starts again and again reports each time.
- **The buffer from the relay to the agent** is what the machine allows, because the relay has given up its rights: it waits up to 2 s for room instead. The other direction has 4 MiB.
- **A list takes effect as late as the disk is slow:** the agent saves it first, or a list that ends the program would end it again after each start. Where builders write as well, one write took up to 5.5 s.
  A use that ends stays that much longer. The watchdog waits for no disk, and ends an agent whose trial is not over in time.
- The agent has the relay of its own architecture in it and is about 2.6 MB larger.

### 13.1 The trial on virtual machines

Nobody runs anything at a machine. **Run `docs/trials/vm-trial.sh <directory for the downloads>` before a release that changes the relay, the watchdog, a unit of the agent or the shares.** It is not a step of the
release, because those change rarely. Any agent can run it: it needs no root and no `/dev/kvm`, only 3 GB of memory. It boots two Debian machines with systemd and Docker, and the control service of the tests, and says `RESULT: PASS` or `FAIL`:

- `docs/trials/node-trial.sh` on both: the watchdog under systemd, the routes, the device and the TCP on that kernel, the rights of the relay that runs there, and `nodes-agent use off`;
- the agent makes a network of the swarm and a service in it, with the real Docker, at the first try;
- a share, a trial and a use between the two: a file through tunnel, relay and swarm;
- an agent that hangs during a trial (its routes go and stay away), and one that hangs while the use is on (they come back).

`node-trial.sh` takes everything away also when it is killed. Only a crash of the machine in its two minutes leaves a file, `/usr/local/bin/nodes-trial`: it starts by nothing and can be deleted.

The virtual machines do not show the kernels and the systemd of the real nodes. There the trial of a share shows whether routes, tunnel and relay work, and undoes itself when they do not.

### 13.2 What T1 has shown

2026-12-27, 17:59 to 18:12 UTC: `workstation` shared a test network with one service, `qits-laptop` used it for a trial, and everything was taken back by the calls below. Contact was watched for the whole time: no node was away.

| What | How | Seen | Undo |
|---|---|---|---|
| network and service | `PUT /nodes/api/services/<new uuid>`: `swarm` `workstation`, one replica of an image that listens on port 443, `networks` `[{"name":"nodes15-test","create":{"subnet":"172.16.32.0/24"}}]` | failed at first: Docker did not show the new network yet, and the agent looked once. Fixed since; the second request worked | `qits nodes services remove <uuid>`. The empty network stays |
| share | `echo '{"network":"nodes15-test","subnet":"172.16.32.0/24"}' \| qits nodes shares set --node workstation` | `working` within 9 s | `qits nodes shares remove --node workstation` |
| trial | `qits nodes shares use --node qits-laptop --share workstation --state trial --seconds 600` | `passed` within 6 s; `expired` 600 s later, without a call | none is needed |

**Not shown:** whether systemd restarted an agent meanwhile (`NRestarts`; no node lost contact, and that is all that was seen), and the routes of the laptop as the machine itself lists them: `passed` and `expired` are what its agent reported.

**Left on `workstation`:** the empty network `nodes15-test`, and probably the image `busybox:1.37`. No call removes a network; both go by hand or stay.

The calls take `qits:admin`, `qits:admin-agent` and `qits:desk-admin`; whether an agent may use them for a trial is for a person to say each time.

| Criterion of nodes-15 | After T1 |
|---|---|
| 1, a container reaches a service on another node | **half**: the machine itself reached it, a container has not tried |
| 2, services of two swarms, both directions | no: `qits-laptop` has no swarm. T5b |
| 3, without the old VPN | no: it ran beside. From T3 on |
| 4, the ports of the machines stay closed | not tried on real nodes, only by the tests of the firewall. T2 |
| 5, the control service without the old VPN | no. T7 |

### 13.3 T2: large transfers, an update and a restart

The same two nodes and the same test network, so again nothing real can be cut off. Nobody is needed at a machine. About an hour, in which the desk holds other releases of nodes-control.

- **The two ends.** The service on `workstation` answers `get` with 500 MB and `put` with the checksum of what it got. The other end is a container on `qits-laptop`, requested with `PUT /nodes/api/containers/<uuid>`; `qits nodes containers logs` has
  its times and checksums. That completes criterion 1, and tries both directions of the data. The container also tries ports 22, 2375 and 27813 at `100.97.0.3`, and port 80 of the service: all have to stay closed (criterion 4).
- **1. In a trial:** 500 MB each way, then ten at once. Every checksum is right, and the share stays `working`.
- **2. With the use `on`: an update of the agent during a transfer.** A trial ends with the agent, so this needs `on`. It goes with the next release that changes the agent, while the container transfers again and again. To write
  down: how long each pause is, on the laptop and on `workstation`, and whether a connection survives it. A release that also changes the relay breaks the connections once more. The desk holds the deployment until
  the transfers run. The agents then update by address: `qits-laptop` first, then `ws-proof`, `workstation`, and the platform host last.
- **3. A restart of a machine during a transfer.** No call restarts a real node, and none should for this. `vm-trial.sh` can restart its `sharer` (not built yet); on `workstation` the next restart that happens anyway shows it, if the share is still there.
- **Break off** when a node loses contact (as in T1), a checksum is wrong, or the share stops `working` for more than 2 minutes: `--state off`, then remove the share.
- **The other direction of the nodes** (`ubuntu` uses a network of `workstation`) is T5b, not T2: it needs a route on the platform host.

### 13.4 Before T3: three things that need a person today

The runner of qits-system on each node already starts a privileged helper with a fixed script, which updates and restarts `qits-node-tunnel` and `nodes-agent` on the machine. **The proposal is two more fixed modes of it, behind a door for administrators
that takes a target and nothing else.** Not a free command. Not built.

| Today | Without a person |
|---|---|
| **The old VPN off for 15 minutes** (5.4) | mode `tunnel-pause`: first `systemd-run --on-active=15m systemctl start qits-node-tunnel` on the machine, and only when that timer is there, the stop. The machine's own systemd brings it back, whoever is cut off meanwhile. The runner must not update the tunnel in that time, because that starts it. A restart of the machine starts it, too |
| **A clock outside the agent on `ubuntu`** (6) | it is not needed any more. The clock was for an agent that hangs while it has routes. systemd ends that one after 30 s, and `vm-trial.sh` shows it. An agent that lives and keeps a route too long stops feeding the watchdog. **What neither covers** is an agent that passes its checks and loses part of the traffic: there the trial's own 10 minutes end it |
| **A second way into the platform host** (T6) | mode `use-off`: `nodes-agent use off` on the machine. **It helps only if the runner on `ubuntu` still hears qits-system while the routes there are wrong.** Read on 2026-12-27: the runner there is in `qits-private` itself, so it should reach qits-system without those routes. The runners of the other nodes go over the routes of their machine, and `use-off` cannot be counted on there. It has to be tried on virtual machines first. Until then the way in remains SSH at the public address or the console of the provider, and only the owner knows whether they work |

So T3 can run without a person once `tunnel-pause` is there. T6 also needs either the proof that `use-off` arrives, or the owner's word on the second way in.
