# nodes-control-goservice

The control service of the project `nodes`, at `https://nodes.<domain>` (qits-5011): which machines
are in the WireGuard network `100.97.0.0/24`, with which key, address and name, and how a machine
joins. It also gives the containers of other services to these machines (nodes-13). It moves no packet and starts no container:
the agents on the nodes do that, from the lists they read here. The agent is in this repository too, see [The agent](#the-agent).

[docs/contract.md](docs/contract.md) is the contract with the agents, qits-dns and the services that request containers.
`docs/openapi.yml` has every operation and who may call it.

- **The list of nodes is this service's own** (`internal/nodes/list.go`, nodes-143, contract section 25): an admin creates, renames and deletes a node here, and it
  needs no target in qits-system. A deletion is refused while something counts on the node, and removes nothing on the machine.
- **A new target of qits-system still gives a node** (`internal/nodes/sync.go`), with the target's id, or is the node that has its name already. The targets are read at the
  start, every three minutes, after a `TargetRenamed`, and before a node is made. A deleted target leaves its node. Without qits-system only that is missing:
  after 90 s one warning is logged. `system_target` has every target that was seen, so that a node deleted here does not come back.
- **Its name** follows a new name of its target, unless another node has that, until somebody renames it here: whoever does that means this list, and no later sync may undo it.
  A target's name that is no DNS label, or that another node still has, gives no name: the node says so in `nameProblem`, and a warning is logged. It works without one.
- **Going back to a version from before nodes-143** keeps every node with its id, keys, containers and services, also those without a target. That version tries to delete
  these at each sync, and the trigger `node_stays` keeps them. But it takes back an open invitation of such a node, switches the entrance for devices off when it is there, cannot rename or
  delete it, and gives a node that was renamed here the name of its target again. A node that was deleted here comes back empty if its target is still there.
- **Joining.** An admin makes a token for one node, which can be a new one: one use, an hour by default, and only its sha256
  is stored. A new token replaces an open one. A join replaces the node's keys and keeps its address. The
  same token with the same keys answers again until it expires, for a machine that lost the answer.
- **Agents** sign each call with an Ed25519 key of their own, whose public half came with the join. Such a
  token lives two minutes at most and works once. `internal/nodes/agent.go` has the checks.
- **Gateways** are nodes that can be dialled from the internet, up to 46: those whose agent reports a public IPv4 address, and those
  for which an admin recorded an address, which wins (`internal/nodes/capabilities.go`). None is special, and the network starts
  without one.
- **Agents report** their machine's addresses, their port and the way to each peer (`internal/nodes/report.go`).
  A node shows the last report.
- **Agents measure** their machine's memory, processors, load and file systems, and send them every 15 s
  (`internal/nodes/resources.go`). `GET /nodes/api/resources` has the last values of each node, `current` up to 60 s,
  then `out-of-date`, or `missing`. Only the newest are kept, in the table `node_resources`, and they tell nobody
  anything, also not the live stream of the nodes. A removal and a join delete them. The load (contract, section 4.6) says of each figure whether it
  is of the machine, of the container that the node is, or of that container's host. Placement does not read it.
- **Direct connections** (`internal/nodes/direct.go`): a node calls another at an address, and the pair needs no
  gateway. Every role that may read may define one, as it opens no port; only the admin roles may use an address
  that the called node does not report, and replace or delete such a connection.
- **Suggestions** (`internal/nodes/suggest.go`): agents test the addresses that others report, where that can work, and
  a direct connection that passed in one direction is suggested. The same roles accept or dismiss it. Every write
  works out the tests and the open suggestions again.
- **Containers** (`internal/nodes/containers.go`, contract section 14): a consumer requests one under an id of its own, and it gets the
  fit node with the most free memory (`placement.go`), or `no-space`. What is free is worked out in `memory.go`: the usable memory of the node, less the limits of all containers there, less what everything else
  on the machine uses. A limit that goes down counts with the larger value until the node says that the lower one is in force (`heldlimit.go`), as the agent lowers it only once
  that kills nothing (`internal/agent/containers/runner/shrink.go`). It never moves. Each node has a wanted list
  (`wanted.go`), and its agent reports what is there (`containerreport.go`).
- **The live stream** (`live.go`, `GET /nodes/api/live`, contract section 14.10): each commit wakes one read of the containers and of the free memory of the nodes, and another one
  of the swarm services, which never holds the first one up. The open streams get what is new. A commit of another task is seen within 250 ms (`Watch`). `golib/` is the client for Go services, a module of its own that is released with the service.
  With `of=nodes` it only says which nodes changed, for pages (`changes.go` and `changesstream.go`, contract section 11): at most once in 5
  seconds, and at most once a minute while only agents report something. What has to wait is in the table `untold`.
- **The stream of use** (`usestream.go`, `GET /nodes/api/use/live`, contract section 14.10.1): a WebSocket on which a page asks for what it shows. The figures are in memory only, from the reports of
  the agents, which come every 5 s while somebody watches.
- **The usable memory** of a node is a setting (`qits nodes usable-memory set --node <node> --memory <MiB>`, contract section 14.3). Without it, the machine keeps 2 GiB for itself. It is not the memory of the agent,
  `qits nodes memory`. It stays when the node is removed.
  - **How to choose it:** what is set aside (the memory of the machine less the setting) is room to grow for what runs there beside the containers. Its measured use is taken off as well, so it is not counted in.
    On a node that also runs services of the platform it is never less than 3 GiB. ubuntu-16gb-fsn1-1 sets aside about 4 GiB, so that about 6 GiB stay free for containers.
  - The memory that qits-system reserves on a target (9 GiB there) includes what the services use. It is another number: do not make the two equal.
- **Allotments** (`allotment.go`, contract section 14.11): the percentage of the usable memory of a node that a service may use, set with `qits nodes allotments set`. A permanent container never takes its
  service past it, a job (`job` in the request) may while memory is free. **They decide nothing until an admin switches them on for the node,** `qits nodes allotments switch --node <node> --state on`;
  `--state off` goes back. Set every percentage first: a service without one gets nothing there. Swarm services count too, for the service that defined them or took them over
  (`servicememory.go`, contract section 16.10), usually qits-deployments; its core services are never refused. `memory_turn` keeps whose turn it is, and is written by refusals only.
- **Maintenance** (`maintenance.go`, `maintenancerule.go`, contract section 14.13): the windows of a node, one by hand and any that recur, set with `qits nodes maintenance start` and `qits nodes maintenance schedule add`. `qits nodes maintenance schedule end` ends a recurring one for this time only.
  While one holds, the node gets nothing new. That is worked out from the clock with each placement (`maintain`), and nothing has to run for it. `TendMaintenance`, every second, only stops and starts
  the containers where a window says so, and tells of it. It can be late or done twice. Swarm services are not touched.
  - **Before this service goes back to a version from before nodes-19,** end every window: that version knows none, gives such nodes work, and never starts what a window has stopped (`qits nodes containers start` does).
- **Directories** of a node below `/srv/<project>` can be mounted into containers, by services of that project only (`mayMount` in
  `containerrequest.go`, contract section 14.7). Nothing here deletes one.
- **Tmpfs, swap and the process sandbox** (contract, sections 14.9 and 14.12) are only given to agents that report the ability for them (`needsOf` in `placement.go`, `ContainerAbilities` in
  `internal/agent/control`). `docs/trials/fields-trial.sh` shows them with a real Docker, in a virtual machine: run it before a release that changes how the agent makes containers.
- **Secrets of containers** are sealed for the node at once (`seal.go`), and the service cannot open them again. No answer has their values.
- **Orphans** (`orphans.go`): the volumes of a container that was given up are removed after a week. What the service does not
  know is listed, and of that only stopped containers can go by themselves, with the cleanup. Volumes and services never do.
- **Cleanup** (`cleanup.go`, contract section 20): the wanted list says what the agents look for, images of this platform, stopped containers that nobody
  knows and networks that an agent made and nothing needs, and whether they remove it. By default they do; with `QITS_NODES_CLEANUP=report` they only report. `GET /nodes/api/cleanups` and `GET /nodes/api/nodes/<node>/cleanup` show what is due, what
  stays and why, and what was removed in the last 30 days. It tells nobody anything.
- **Mirrors** (`mirror.go`, contract section 23): the agent of a node can run its mirror for git, packages and images in the place of the runner of qits-system.
  **That is off for every node until an admin switches it** with `qits nodes mirrors switch`; section 23.5 has the steps, and the way back. `internal/config/Dockerfile.pins` has the
  release of the mirror, which qits-maintenance raises. Each such mirror gets a client of its own at qits-idp (`internal/idp`).
- **Logs of containers** are not kept: the node is asked for each page (`containerlogs.go`).
- **Swarm services** (`services.go`, `swarms.go`, contract sections 16 and 17): a consumer such as qits-deployments sends the whole definition of a
  service and names the swarm (`/nodes/api/services`, `/nodes/api/swarms`). It can restart, scale, take over, hand back and remove one. It can also ask what a definition would change, which changes nothing,
  and put the version before back. `docs/trials/swarm-trial.sh <directory>` proves with a real Swarm that a takeover and the same definition replace no task, with `networks` that the cleanup removes only networks nobody uses, and with `rollback` that `rolled-back` comes only when the old version runs. The agent of
  one manager per swarm, the acting manager, carries it out.
- **Subnets** (`subnets.go`, `subnetreport.go`, `swarmswitch.go`, contract section 18): the agents report the range of their swarm, their Docker networks and
  their local networks, and `GET /nodes/api/subnets` shows them, every conflict and a free subnet. An admin sets the subnet for a swarm of a node, and
  has the node switched to a swarm of its own. That is refused when in doubt, and always on the platform's own machine. No call has a node leave a swarm.
- **Shared networks** (`shares.go`, contract section 19): an admin has a node share one Docker network of its swarm, and switches each other node to use it: first a trial, which
  the agent undoes by itself, then `on`, which is refused without a trial that has passed. The control service only keeps the settings and puts them in the lists. What the agents do
  with them is in [Shared networks](#shared-networks).
- **Devices** (`devices.go`, contract section 21): a person adds their phones and WireGuard clients by the public key, and an admin sees and removes those of everybody. Only qits-idp adds one for somebody else. One owner can have 20, and 40 can be added for them within an hour. They are
  no nodes: they have a table of their own, `device`, and addresses of their own, `100.99.0.0/24`. A removed one stays in the table, so that its key never gets in
  again. **The entrance**, the one node that they call, is off by default. While it is off, no agent hears of a device and none can connect. An admin sets
  it with `qits devices entrance set --node <node>`: a node with a public address that shares a network with DNS. Its agent has to be of the same release or a later one: one from before lets no device in.
  When its node is removed or gets new keys, the entrance goes off by itself and says why.
  Who is a person is in `internal/server/devices.go`. `UserDeleted` of qits-idp removes the devices of that person, and `deleted_person` keeps them from getting another one.
  A rollback to a release before them ignores their tables: the devices stay, and nobody can see or remove them until the next release.
- **Private keys** never come here.
- **The memory of an agent** is a setting of its node, 128 MiB unless a join token or an admin says
  otherwise.
- **Removing** a node takes its keys, address, allowed ports, memory limit and token. Its
  recorded public addresses stay: they say where the machine is. So do the subnet for its swarm, the network that it shares, its direct connections, and its containers in the list,
  as `node-away`.
- **Names** for qits-dns: `<node>.nodes.<domain>` and `public.<node>.nodes.<domain>`. It reads them
  every three minutes.
- **Two tasks can run at once**, as during a deployment. Each write locks the one row of `network`.
- **The events:** `NodeDirectConnectionSuggested` for a new suggestion, at most once a day for a pair at one
  address, and `DeviceRemoved` for each removed device, which is tried again until it is published. qits-events keeps them for 30 days.
  Only what somebody acts on may be an event: `internal/bus/allowedevents_test.go` lists each with who does. What a page shows goes on the live stream.
- **What happens to a node** (nodes-144, `docs/contract.md` section 11.2): `NodeLost` and `NodeBack` (`internal/nodes/contact.go`), `NodeMaintenanceStarted` and `NodeMaintenanceEnded`, and `NodeContainerOomKilled`
  (`internal/nodes/happenings.go`). Each is a row of `happening`, written in the transaction that finds it out and published from there. A rollback to a release before them publishes none, and what was due then is told after the next release.

## What is public

Three calls, through the public ingress at `https://nodes.public.<domain>` (qits-5016): `POST /join`, and the script and
the agent for it, `GET /join/sh` (and `GET /join/sh/<sha256>`) and `GET /join/nodes-agent/<platform>` (and
`GET /join/nodes-agent/<version>/<platform>`). So a machine without any tunnel joins; everything
after that comes over the inside ([Without the old tunnel](#without-the-old-tunnel)).

- `internal/server/public.go` puts them on a mux of their own, without the operations that need a sign-in, and everything
  else is a `404`. `.config/qits/endpoints.yml` declares them.
- **The join is open on purpose** (`access: open`): the public ingress asks for no key, because the join itself needs the
  one-time token (nodes-3).
- **The script and the agent need a download key** (`access: key`): the public ingress refuses them with `401` without one,
  checks it, and takes it off before the call arrives here; the service itself does not look. The key is in the join token
  ([Join tokens](#join-tokens)), and the line sends it as the header `Qits-Key`. The invitation line carries the SHA-256 of
  the rendered join script, so a hostile ingress cannot substitute the script or the agent checksum inside it.
- **Who may call it:** whoever has a token. A used, expired, replaced, malformed or unknown one gets the same answer.
  `Authorization` does not even arrive.
- **Limits** (`internal/server/limits.go`): the ingress holds one client address to 50 calls a second and 8 at once, of which
  4 for this service, and runs 16 calls of this service at once. Refused tokens have a limit of their own, which takes
  nothing from good ones.
- **The ingress ends the TLS, but it cannot give a machine another list.** The service signs the answer to a join together
  with the request (`internal/server/sign.go`), and the key to check it with is in the join token, which comes from the
  admin. An agent refuses an answer that is not signed.
- **What an ingress in wrong hands still can do:** keep the join token and join a machine of its own as that node. The real
  join then fails. Make a new token then, and join at the private address: that replaces the strange machine.
- **So machines that matter join at the private address** (`https://nodes.<domain>/join/sh`), through a tunnel or in the
  platform's own network.
- **The script and the agent run as root**, and the invitation line pins the script's SHA-256 while the script pins the
  agent's SHA-256, so the public ingress cannot tamper with either.
- **It is public only while somebody is invited from outside** (`internal/door`, nodes-31). The service is connected to the
  public ingress while an invitation with `outside` is open, and for the 15 minutes in which the download key of a used token
  still works, so that a machine whose answer was lost can run its line again. Each task reads the table `join_token` once a
  second, and nothing else decides: so it is right after a restart, with two tasks side by side, and at an expiry, without
  any call. While the database is away, the end that was read last counts. Before it closes, the ingress hears of every key
  that has ended, and calls under way have 5 minutes to finish. The log says "opening the public join" and "closing the
  public join". Readiness does not depend on it, and nodes that have joined do not use it.
- **`on_demand: true`** in `.config/qits/endpoints.yml` says so to the deployer: without it the rule `public-path-down` opens
  a ticket 3 minutes after the paths close.
- The door (`public.go`) runs when the deployer names the public host. A failure is only logged: the private network has the
  service without it.

## Join tokens

A join token is `qits_node_<download key>~<secret>.<service key>`:

- **The secret**, 32 random bytes in base64url. Only the sha256 of `qits_node_<secret>` is stored. The agent sends that much
  to `POST /join`, and the download key in the header `Qits-Key`.
- **The download key** (`qk1.<kid>.<payload>.<signature>`, qits-integrations-golib `downloadkey`) that the public ingress
  asks for at `/join/sh` and `/join/nodes-agent`. It expires with the token. Alone it joins nothing: that takes the secret.
  Its id and expiry are stored with the token.
- **The service key**'s public half, for the agent ([The service's key](#the-services-key)).

Tokens of before, `qits_node_<secret>.<service key>`, still join until they expire, but their line sends no key.

**When a download key ends.** The service is the issuer of the download keys (`issuer: true`), and tells the public ingress
over its registration which keys ended (table `ended_download_key`); the ingress refuses them until they expire.

- The key of a used token ends 15 minutes after the join, so the downloads after it, and the same join again after a lost
  answer, still work. `KeepEnding` tells the ingress when that time has come.
- The key of a token that is replaced by a new one, taken back, or whose node is removed or deleted ends at once.
- A row goes when its key has expired. Each new registration session gets the whole list first, right after its claim: the
  ingress takes it no sooner. So a key that ended while there was no session, one of an invitation inside, can work for some
  milliseconds then, for the public script and agent only.

## The issuer key

The Ed25519 key that signs the download keys is one row in the database, table `download_key`, kept like the service's
key: the first use makes it, all tasks share it, the backup has it, it is not logged and in no answer, recording or pact
(`TestNoRecordingHasTheIssuerKey`). The public ingress learns its public half at each registration. A rollback to a release
before it ignores the table. **To change it**, delete the row: `DELETE FROM download_key;`, and restart the service, which
reads it at its start. The download keys of open tokens stop working: make new tokens.

## The service's key

The Ed25519 key that signs the answers to joins is one row in the database, table `service_key`. The first use makes it, all
tasks share it, and the backup of the database has it. It is not logged and in no answer; its public half is in every join
token.

- **After a restore** nothing has to be done: the key comes back with the database.
- **To change it**, for example because a backup got into wrong hands, delete the row: `DELETE FROM service_key;`. The next
  call makes a new one, and the log says so. Open join tokens have the old key: make new ones. Nodes that have joined do not
  need it.

## Settings

| Variable | Default |
| --- | --- |
| `QITS_NODES_SYNC_EVERY` | `3m`, how often the targets of qits-system are read without an event |
| `QITS_NODES_SYSTEM_URL` | `https://system.qits.<domain>/system` |
| `QITS_NODES_ORPHAN_VOLUMES_FOR` | `168h`, how long the volumes of a container that was given up are kept before they are removed for ever. A positive duration in Go's form, so `168h` and not `7d`; with another value the service does not start. A change counts for containers that are given up from then on |
| `QITS_NODES_CLEANUP` | `remove`: the agents report what is unused, and remove it for ever once it is due. `report`: they only report it. This turns the removing off without a release: store it as a setting of the application in qits-deployments and redeploy. Empty is the default, and with another value the service does not start |
| `QITS_NODES_UNUSED_IMAGES_FOR` | `24h`, how long an image of this platform or a stopped container that nobody knows has to be unused before it is due; the newest image of a repository seven times as long (contract, section 20.2). Whole seconds in Go's form, at least `1m`; with another value the service does not start |
| `QITS_NODES_AGENT_UPDATES` | `agent`: the agents update themselves, and the runners wait; a node whose updater does not ask stays with its runner (contract, section 12.2). `runner`: the runners of qits-system get the offers of a new agent. The way back to `runner` is the revert of the release that made `agent` the default; it changes nothing of the agent. With another value the service does not start |
| `QITS_NODES_CORE_SERVICES` | `<environment>-qits-gateway`, `-qits-idp-goservice`, `-qits-dns`, `-qits-oci-postgresql-private`, `-qits-deployments-goservice` and `<environment>-nodes-control`: the names in Docker of the swarm services that no allotment holds up (contract, section 16.10), with commas and no spaces between them. It replaces the whole list. Change it before one of them is renamed. With another form the service does not start |
| `QITS_NODES_ARTIFACTS_URL` | `https://registry.qits.<domain>/artifacts`, where the releases of the agent are |

`QITS_PUBLIC_ENDPOINT_HOST` and `QITS_PUBLIC_ENDPOINT_PORT` come from the deployer with `endpoints.yml`; without them
nothing is public.

`QITS_DOMAIN` and `QITS_ENVIRONMENT` come from the deployer and have no default.

## Build and test

```bash
sqlc generate     # after a change in migrations/ or internal/store/queries/
go run qits.wohlben.eu/qits-integrations-golib/openapigen generate   # after a change in docs/openapi.yml
go vet ./...
gotestsum --junitfile .qits-reports/go-root.xml -- -coverprofile=.qits-reports/go-cover.out ./...
```

The tests start their own Postgres. `internal/contracts` needs the native pact library and the `qits`
CLI, signed in, or `QITS_DEPLOYED_PACTS_DIR` with the pacts of the consumers. It rewrites the golden
masters, entity documents and pacts with `QITS_GOLDEN_UPDATE=true`.

`x-qits-action` in `docs/openapi.yml` makes an operation a command of the `qits` CLI and a tool of its MCP
service. `docs/actions.lock.json` records the commands, and a test refuses a change that breaks callers.
`qits nodes invite` prints a token, so it is written in the CLI and not stated there.

Consumers build their pacts from the golden masters only. So each answer of `docs/openapi.yml` has a
recording, which a test checks, and all of them are recorded and verified through the platform's gate. A
new answer needs a state in `internal/contracts` and an entry in `golden-masters/index.json`. The callers
have fixed names there: `Bearer contract-qits-agent` is somebody with the role `qits:agent`,
`Bearer contract-service-of-qits` is a service of the project `qits`, `Bearer contract-qits-idp` is qits-idp itself, and
`contract-agent-of-laptop` stands for a new token that the agent of the node `laptop` signs. Secrets of containers and services may be in the requests of the
index, with values that are none, but in no recorded answer and no pact (`TestNoRecordingHasTheSecretsOfAContainer`).

## The agent

`cmd/nodes-agent` runs on every node, on Linux with amd64 or arm64. It shares no package with the service, only the
contract; the pact in `pacts/` holds it to the golden masters.

A machine becomes a node, or gets the agent of the running service, with one line:

    (t=$(mktemp); trap 'rm -f "$t"' EXIT; curl --proto '=https' -fsSL https://nodes.<domain>/join/sh/<sha256> -o "$t" && printf '%s  %s\n' '<sha256>' "$t" | sha256sum -c - && sudo env QITS_NODES_TOKEN='<token>' sh "$t")

`qits nodes invite --node <name>` prints it, with the token. The control service makes the line (`joinLine`) and stores the
rendered script in `join_script` under its SHA-256 so open invitations keep working across `nodes-control` releases (and
`GET /join/nodes-agent/<version>/<platform>` serves the script's pinned agent version). It names the
private address. With `outside` in the request (`qits nodes invite --outside`) the line is for a machine that has no way there:

    (t=$(mktemp); trap 'rm -f "$t"' EXIT; curl --proto '=https' -fsSL -H 'Qits-Key: <key>' https://nodes.public.<domain>/join/sh/<sha256> -o "$t" && printf '%s  %s\n' '<sha256>' "$t" | sha256sum -c - && sudo env QITS_NODES_TOKEN='<token>' \
      QITS_NODES_URL='https://nodes.public.<domain>' QITS_NODES_AUDIENCE='nodes-control.<domain>' QITS_NODES_FILES='https://nodes.public.<domain>/join' sh "$t")

The public address has the port that the deployer names (`QITS_PUBLIC_ENDPOINT_PORT`): none for 443, `:8443` for 8443.
The public ingress keeps 8443 open, so earlier lines and installed agents that name it go on working.

It takes the script and the agent from the public address of this service, with the download key of the token, and joins
there. The script sends the key to curl on its input, never in a command line. Such an invite opens the public address first
([What is public](#what-is-public)). Then the service asks there for a join without a token and for the script, as the new machine
will (`internal/server/outside.go`), and makes the token once both answer. When they do not within 15 seconds, it refuses with a
sentence that says why, and an earlier token still works.

The runner of qits-system keeps the agent up to date, or the agent does it itself ([The third process](#the-third-process-updates)). The same line
without the token, with nothing entered when it asks for one, does it by hand.

### Without the old tunnel

The control service has only one address for a node, `https://nodes.<domain>` in the private network. A node that has no
way there goes **through another node**: every agent passes TCP connections from joined nodes on to the control service, at
port 27813 of its address in the network (`internal/agent/forward.go`, `http.go`).

- **The order:** the private address, then the gateways, then other nodes. Any node will do that reaches the service itself.
  So when the platform moves while a node is away, one node that is where it was is enough.
- **Back to its own way:** while the calls go through another node, the private address is tried again every minute with a whole call. Once it
  answers, the next calls go straight. After a start the routes may come a moment after the first call.
  Only an answer of the service itself within 2 s counts. A call that is lost on the straight way puts the other nodes first for 5 minutes, and for longer each time, up to an
  hour: a way can lose only what is large.
- **The one in between copies bytes.** The TLS goes from the agent to the service, with the certificate of `nodes.<domain>`.
- **It passes on to the service's own address only,** never to one of this network, of its own machine or its link, and never through a third node. So
  nothing goes round in circles.
- **It is the one port that is open without a rule**, and only while the agent listens there. The listener is bound to `nodes0`
  and answers members of the list only.
- **Limits:** 2 connections for each node, 16 in all, and 3 minutes without a byte. Together they stay below 5 MiB, inside the
  memory limit of the agent. A node behind a full one tries the next.
  Each node keeps its connection open, so **one node serves at most 16 others**, and 8 nodes in wrong hands can fill it. That
  matters only while few nodes have a way of their own. The answer then is one more such node.
- **A node that passes nothing on** although it takes the connection costs the caller up to 30 seconds. It goes to the end of
  the line, and is first again only after a whole answer has come through it.
- **ufw** sees what comes in at `nodes0`. Where it runs, the join and `nodes-agent status` print the rule:
  `sudo ufw allow in on nodes0 to any port 27813 proto tcp`. The agent does not know other firewalls.
- `nodes-agent status` says through which node this one goes, and whether others can go through it.
- **When everything has moved** while a node was away, it reaches nobody, and its status says to join again with a new token.

What this does not solve yet:

- **Some node needs a way of its own.** Today that is the old tunnel, on the platform host too. When the last one loses it, no
  node hears of changes any more; the tunnels stay. The way without any tunnel is qits-4988.
- **An agent from before this release passes nothing on.** At least one node that others reach has to be updated first.
- **Only the agent uses this way.** The runner of qits-system does not, so on a machine without the old tunnel somebody
  updates the agent.

### Shared networks

A node reaches the services of another node's swarm through the tunnels, where an admin has switched it on (contract, section 19). `internal/agent/uses` decides,
`internal/agent/machine/routes.go` changes the routes, and `internal/agent/mesh` carries the packets.

- **Two routes, one for each half of the subnet**, lead into `nodes0`. They win over the one route of the old tunnel, which stays as it is and is the way back. `ip route show proto 97`
  shows them. They go with the device, so also with the process.
- **A trial undoes itself.** The routes go when its time is over, when a TCP connection to a service does not come through at once, and when the agent starts again. `on` counts only
  after the control service has said it over the new way. What was tried is in `uses.json` in the state directory, and is written before a route changes.
- **A use that is on** is tested every 30 s. When it fails three times and another route works, the routes go until this way works again. Without another way they stay: a service that is
  down is no reason to give up the way to all others. After a start they come back as soon as there is a path, and nobody is asked.
- **Only answers come back.** A shared network opens no connection to a node, not even at an allowed port.
- **An agent that hangs** keeps its device and its routes, so systemd ends it after 30 s and starts it again: the routes go with the process. The program asks for that watchdog itself
  (`service.Notify`) while it has such routes; without them it only logs, and the unit has no `WatchdogSec`: a program of before in this unit would be ended again and again. `docs/trials/vm-trial.sh` shows it on a real systemd, in virtual machines: run it before a release that changes the relay, the watchdog, a unit of the agent or the shares.
- **When traffic goes wrong:** `sudo nodes-agent use off` at the machine. It holds until an admin begins a new trial, and leaves an agent that was stopped as it is. `sudo systemctl stop nodes-agent` takes the whole network away.
- **Where the packets go then:** to the old tunnel. On a machine without it they go to the default gateway like every address that no route is known for, so to the router of the LAN or to the provider, unencrypted
  where the program does not encrypt.
- **To share,** the agent hands the packets to a relay (`cmd/nodes-relay`, `internal/relay`) at `relay/relay.sock` in its state directory. The relay ends each TCP connection and opens its
  own to the service: only to addresses of services in that network, only at the ports of the share, only through its interface there, and it takes a connection only after the service has.
  At the first address of the subnet it answers DNS.
- **The relay is a container** `nodes-relay-<network>-<12 digits>` with the label `qits.nodes.relay`, made and kept by the second process (`internal/agent/containers/relays`). Its image is
  made from the program inside `nodes-agent`, so it needs no registry. Another relay has 30 s to reach a service; else the last one that did comes back, and this one is not tried again.
- **When a relay stops or is replaced** (nodes-54): the container is stopped with `SIGTERM` (up to 5 s) before it is removed and before the new relay starts. On an orderly stop, the relay
  resets every open TCP connection on both sides and drains the TCP resets to `relay.sock` before closing, so idle connections without TCP keepalive end with an error within seconds.
  **After a kill** (`SIGKILL`, OOM-kill or crash), the old relay cannot send resets; once a new relay starts, it answers any packet of an unknown TCP connection with a TCP reset, while a
  completely silent connection without keepalive cannot be reset until it sends a packet or uses keepalive.
- **To look at it:** `sudo nodes-agent status` (line `relay`), `docker ps --filter label=qits.nodes.relay`, and `docker logs` of that container: who called what, on this machine only.
- **An upload limit** (nodes-47): a big upload of one node at home fills the internet line, and the router there cuts off the other nodes behind it.
  `qits nodes shares upload-limit --node <the one that shares> --mbit 60 --seconds 600` has the nodes behind one internet address share a rate for what they send into the shared network. Without
  `--seconds` it stays, `--mbit 0` ends it, and there is none at first. The agent tells the relay the limit and where each node comes from, over the socket (`wire.Uploads`), and the relay
  (`internal/relay/lines`, but for the devices the same as in qits-gateway-service: change both) reads later, so that TCP slows the sender down. Quiet connections go before busy ones. Every byte counts, but nobody
  waits for the first 16 KiB of a connection, a handshake or a small call: those who wait make up for them (nodes-57). New connections are quick for 256 KiB more, all of a line's nodes together (and
  128 KiB again each second), so many short uploads are busy ones like a large one. A node alone behind its address
  has no limit, and while memory is short nobody waits. **Devices** behind the same address count, too (nodes-55; only here, not in the gateway): while both send, the nodes have three quarters, however many
  connections a device opens. A device that changes its network counts for the new address within about a second; until its address is known, it waits at the line with the most nodes. Without a node at its
  address it has no limit. Only nodes that the sharing node hears itself count: not those whose packets come through another gateway.
  **To see it:** `docker logs` of the relay has `the upload limit is set` with the nodes and devices of each line, and while it brakes every 5 s `upload limit` with `sentMbit`, `nodesMbit` and `waitingConnections`.
- **A build without the relay** (`go build ./cmd/nodes-agent`) says so in the status. For one with it, first
  `CGO_ENABLED=0 go build -trimpath -o /tmp/nodes-relay ./cmd/nodes-relay && gzip -n9 < /tmp/nodes-relay > internal/agent/containers/relays/program/nodes-relay.gz`, as `docker/Dockerfile` does.

The test of the kernel's part needs a network namespace and `/dev/net/tun`, and is skipped where a container has neither. On a machine:
`go test -c ./internal/agent/machine && sudo ./machine.test -test.run Kernel -test.v`.

### Devices

Only the node that is the entrance has devices in its list (contract, section 21.4). `mesh/devices.go` makes each a peer of the outside tunnel:

- **What a device sends goes to the relay of the node's own share**, only TCP 443 and DNS, **to that of another node** (below), or nowhere. `arrived` takes its packets out before anything
  looks up a node, so none comes to the kernel, to a node itself or to another device. `sudo nodes-agent status` says how many there are and are connected.
- **Their packets have a third of the buffers of the other nodes**, one device at most half of that. So they cannot starve the nodes.
- **The relay gives all devices together a quarter of its connections**, one at most half of that, and closes none of a node for them (`internal/relay/forward/limit.go`).
- `devices.json` in the state directory has the place where each was last. An agent that starts calls them there.
  It also has when the control service was last heard: after 24 hours without a word the entrance lets no device in until it answers.
- **The network of another node** (nodes-137, `mesh/passing.go`): the entrance puts its own address and port in place of the device's, for TCP 443 only, and the device's back into the answers.
  A network is closed until `internal/agent/uses` says that the use is on and with which key (`Mesh.Open`), and each packet is checked anew in both directions. **The table must never mix with
  the machine's own connections:** the firewall (`internal/agent/firewall`) notes a connection of the machine first, and only then the machine looks into this table; a device's looks into the firewall under the table's lock.
  A machine's connection with a port that a device has there gets a reset. After a start the table is empty.
  To close it at once: `qits nodes shares use --node <the entrance> --share <the node that shares> --state off`, which also ends the use of the machine itself.

### The proxy

`proxy.go` serves `127.0.0.1:47813` while an admin has it on for the node: `qits nodes proxy --node <node> --state on` (contract, section 22). It has the address,
`/healthz` and `/proxy.pac` of the companion of qits-network-access. While that one runs, it waits for the port, and the node's report says so. It is strict: HTTPS to the platform's own names, through the tunnel.

### The second process: containers

`nodes-agent docker` is the same program as a service of its own, `nodes-agent-docker.service`. It takes the node's wanted list
from the control service, makes the machine's Docker look like it, and reports what is there (contract, sections 14 and 15).

- **The network does not need it.** The first service does not depend on it. When it cannot be started, the install says so and goes on,
  and what `nodes-agent status` says about containers never makes that command fail. It only reads the first one's
  state, for the node's key, and waits until the machine has joined.
- **Without Docker** it runs all the same and reports that there is none. Such a node gets no containers.
- **A node gets it** by `sudo nodes-agent install`, and by a join, which both install the two units. **Since qits-5373 the runner of qits-system
  installs and updates the second unit too**, within an update offer (contract, section 12). `nodes-agent unit docker` prints the
  unit, for the runner. It takes a new program by itself: it sees within a minute that the file is another one, ends, and systemd starts it again.
- **To look at it:** `sudo nodes-agent status` has a part about containers: Docker, how many run of those that should, and when the control
  service answered last. Its log is `sudo journalctl -u nodes-agent-docker`, and what it has made is
  `docker ps -a --filter label=qits.nodes.id`.
- **It never touches what has no label `qits.nodes.id`**, except for unused images of this platform. A container or an image of the machine's owner is safe from it.
- **It looks for what is unused** every 10 minutes: images of this platform (`registry.qits.<domain>/qits/`), stopped containers with the label that are in no
  list, and networks that it made for services and nothing needs. It reports them, and removes what is due while the control service says so, which it does by default (`QITS_NODES_CLEANUP`). It never removes a volume, a network that somebody else made or Docker's build
  cache. For each repository that a swarm service uses there, the newest unused image and the version before the running one stay for ever, for a way back. `qits nodes cleanups show --node <name>` has it all, and
  its notes are in `cleanup.state`, and `cleanup.reserve` keeps 1 MiB for them on a full disk (contract, section 20). `qits nodes cleanups run --node <name>` has it look at once with a shorter time, as a dry run unless `--no-dry-run` is given (`run.go`, section 20.5).
- **It looks after the mirror of the node** (`internal/agent/containers/mirror`, contract section 23) when the control service gives it that, and only says how it does otherwise. It replaces one
  only while no release step runs, and takes one back that does not serve. It makes the two networks whose addresses the mirror listens on, and leads workspaces past the mirror while that is away
  (sections 23.6 and 23.7). Its notes are in `mirror/notes.json`. Switch the node back to the runner before you uninstall the agent.
- **It reports what it manages of the platform** (`internal/agent/containers/managed`, contract section 24.1): the platform's images, volumes, Swarm configs and Swarm secret names (never values, and nothing foreign), served at `GET /nodes/api/nodes/{node}/{images,volumes,configs,secrets}` (`qits nodes images|volumes|configs|secrets`). The first look waits for the wanted list, the saved one or that of the service: only the list says which images are the platform's.
- **It carries interactive terminals** (`internal/agent/containers/terminals`, contract section 24.2): shells in running platform containers (`EXEC`) and machine load views (`GLANCES`) for browser operators, streamed over the agent's existing outbound HTTP/2 connection so relayed nodes need no public address and no extra TCP connection. Platform services (`qits:system`) cannot open, attach to, or close a terminal.
- **It keeps** the last list, its notes about what ran already and the key for secrets in `/var/lib/nodes-agent-docker`. So after a
  reboot it needs no control service. Without that key the containers with secrets have to be requested again.
- **`uninstall`** removes the service, its state and that key. The containers run on, a relay too: `docker rm -f $(docker ps -aq --filter label=qits.nodes.relay)`.
- **It runs as root,** as Docker's socket is as good as root, but with only one capability, to read the first one's state,
  and with at most 128 MiB.

**Swarm services.** On the acting manager of a swarm the same process also makes the swarm's services look like the list, beside the containers: a
fault there does not stop them. It touches only services with the label `qits.nodes.id`, and the one that a takeover names. What it has begun it notes
in `services.state` in its state directory, so that a version is tried once, whatever becomes of the agent.

The tests run it against a fake Docker with a fake swarm (`internal/agent/engine/enginetest`). With a real swarm of one machine, deploying, updating, scaling, a rollback, a takeover, a handback and removing were
tried on 2026-12-26 (nodes-14).

### The third process: updates

`nodes-agent update` runs as `nodes-agent-update.service`. It exchanges the program of the other two when the control service offers another build,
watches the new one for up to 3 minutes, and puts the old one back by itself ([contract](docs/contract.md), section 12.1). The service offers new builds to it, and
to the runner of qits-system only where no updater asks (`QITS_NODES_AGENT_UPDATES`, section 12.2).

- **It runs another file:** `/var/lib/nodes-agent-update/nodes-agent`, the last program that has proven itself. So a bad agent cannot take it along.
  `state.json` beside it is its journal, written before each step: after a power cut the next start goes on or puts back.
- **Putting back needs no network and no space.** A copy of the program and the units is beside them (`.back`) before anything is exchanged, and comes back by
  a renaming.
- **Persons go first.** A program that somebody installed by hand, or the runner, is never put back. It becomes the keeper once it works.
  A stopped process is not started. `join`, `install`, `uninstall` and this process take one lock, `/var/lib/nodes-agent-update/lock`, which only root can open. Putting
  the old version back waits for it for one minute at most.
- **A new version has to show that it can update, too,** under its own unit (`update --try`, in `nodes-agent-update-trial.service`), before it is kept. An updater that does not work is
  replaced by the next agent that is installed or started and can do it, but never by one that is still being proven.
- **To switch it off:** `sudo systemctl disable --now nodes-agent-update`. The next start of the agent respects that.
- **It gets to a machine** with `join` and `install`, and with the start of the network process (`ExecStartPre=-+… update --install`), which starts whatever becomes of
  that line. The updater changes its own unit itself when it starts as another program.
- **Its log:** `sudo journalctl -u nodes-agent-update`. It says only what is new.
- **Its rights:** root, with `/usr/local/bin`, `/etc/systemd/system` and its own directory to write to, systemd's socket, and one capability, to read the files of the others.
- **Not** in the container of `docker/agent.Dockerfile`, and not where SELinux lets systemd start nothing from `/var/lib`.
- **Running release steps come first.** Before exchanging the binary, the updater waits for running release steps and image builds to finish (polling every 15 s, up to 2 hours, persisted in `state.json`) and reports the waiting reason and start time to `qits nodes update show`. Rollback, `--try`, and cut-off recovery never wait.
- **Its tests** end it at each write, renaming and command and start it anew (`internal/agent/update/cut_test.go`), on a machine that is only pretended.
  `docs/trials/update-trial.sh` shows it on a real systemd and Docker, in a virtual machine: run it before a release that changes the updater, its start line or a unit of the agent. It takes hours.

[docs/first-machines.md](docs/first-machines.md) is the plan for the first four machines, with the way back.
[docs/shared-networks.md](docs/shared-networks.md) is the design of the shared networks, with the trials on the first machines.
[docs/trials/update-trial.md](docs/trials/update-trial.md) says how to run the trials of the updates, which cases a change needs, and how to read them.

The script (`internal/server/join.sh`) downloads the agent from the service, checks its SHA-256 and runs
`nodes-agent join`, which installs the three systemd services, says whether the node works, and compares the machine before and
after (`internal/agent/surroundings`: routes, DNS, firewall and the old tunnel, which it also watches meanwhile). `status`, `install` and `uninstall` are the other commands. It needs systemd; a WSL2 has it with
`systemd=true` in `/etc/wsl.conf`.

**Releases.** Each release publishes the agent as the daemons `nodes-agent-linux-amd64` and `nodes-agent-linux-arm64`
(`.config/qits/release.yml`), with the release as its version, and after them the script as `nodes-join`.

- New machines download the join script and agent from `nodes-control` (`/join/sh/<sha256>` and
  `/join/nodes-agent/<version>/<platform>`), not from `qits-artifacts`. Nothing in them may be a secret.
- `docker/join-script.sh` writes the version and the checksums of both programs into the released script. It downloads the
  program of that version, never the newest one, so the two fit while another release is published. It knows no
  address: the control service and the place of the files come from the environment.
- **The service offers only the agent that was built with it** (`internal/programs`, nodes-61). Its image has the *build* of
  that agent in `/work/agent-build`, the same mark that is in the program. It looks for it in qits-artifacts at its start and
  every 5 minutes, takes the newest release with it, and has the programs in memory.
  - **So a release whose deployment is held or fails rolls out no agent,** and a machine that joins meanwhile gets the agent
    of the service that runs. `qits release-request hold-deploy` holds back both. Not so for a revert while the service is
    put back: see "When the service is put back" below.
  - **A release that changes the agent also deploys the service.** The image has no version in it, so a release that changes
    neither gives the same image, and qits-deployments keeps the running task. The script and `docs/openapi.yml` are part of
    the service.
  - **When the service is put back, no agent is changed:** those of the later release stay. To take an agent back,
    release its revert. So an agent has to work with the service before it.
    - **Before a rollback,** look at `qits nodes update show`: not while a node is at `installing`. A service from before
      2026.1229.25310 ends the watch of a runner over a new agent, and a bad one stays.
    - **While it is put back,** publish a revert only when the nodes may change: it reaches them although its deployment is
      held. To get the later agent back after that, release the later version anew.
    - The reasons are in the [contract](docs/contract.md), section 12, "The limits of a rollback".
  - **When the store has no program with this build,** the service offers nothing, answers a join with `503`, and says so
    in one WARN; `qits nodes update show` says `unavailable`. It goes on by itself when the program is there. qits-artifacts
    keeps only the two newest releases, so this can happen after a restart behind two later releases. What is in memory stays.
    Between its start and the first reading, normally seconds, it is the same without a WARN.
  - A service that was built without the file offers the newest release, and says so at its start.
- The runner of qits-system on the machine updates the agent, or the agent's own updater does, one node after the other, and
  only to another **build**: the checksum of the agent without its version, which `docker/Dockerfile` writes into the
  program. So a release that does not change the agent restarts none. `internal/nodes/update.go` has the order and stops
  at the first failure; `qits nodes update show` says why, and `qits nodes update retry` tries again,
  or with `--skip` goes on without that node
  ([contract](docs/contract.md), section 12).
- An old agent may be put back, but never its state. So the oldest supported release has to read the newest
  state: `internal/agent/oldstate_test.go`.
- `docker/agent.Dockerfile`, for a machine whose services all run in Docker, is not released: qits-release takes from
  a repository that is deployed only the image that is deployed.

- `internal/agent`: the run. The tunnels start from the saved list and never depend on the service: a node that is
  refused keeps them, says so in its status and log, and asks again every minute.
- `internal/agent/control`: the only code that calls the service.
- `internal/agent/resources`: what it measures of the machine, from Linux itself only: memory, processors and load every
  5 s, the file systems every 60 s, sent every 15 s in a call of its own, and shown by `nodes-agent status`. Nothing of it
  waits for the service. A file system that another mount covers inside the unit (`ProtectHome=yes` covers `/home`) is
  sent and shown as unmeasurable, and logged once.
- `internal/agent/containers/usage`: what every container uses, from its cgroup, every 5 s; sent once a minute, and a last time when it ends
  ([contract](docs/contract.md), section 15). `internal/figures` passes that on to qits-observability; the service keeps nothing of it.
- `internal/agent/mesh`: the paths. Between two nodes there is one end-to-end WireGuard tunnel for each way (direct, and
  through each gateway), all in one process behind the one interface `nodes0`. Questions of its own find out which way
  works, and a change of the way is only a change of the tunnel that the next packet takes. A gateway forwards only
  sealed packets between nodes of its list.
- `internal/agent/firewall`: the allowed ports, checked on what leaves the tunnels, before the kernel sees it. So
  neither Docker's published ports nor a firewall of the machine can open or close them.
  A part of a TCP connection that this machine does not know is refused, except in the first 10 minutes after a start:
  so connections go on when the agent restarts.
  One port of the agent's own is open to the other nodes, see [Without the old tunnel](#without-the-old-tunnel).
- `internal/agent/machine`: what it reads and changes of the machine: the interface with its address, nothing else. No
  DNS, no firewall, no forwarding, no route of its own.
- `internal/agent/update`: the third process. Everything that it touches is behind small seams (`Disk`, `Door`, systemctl, the clock).
- `internal/agent/service`: the three systemd units. The first runs as a user of its own with `CAP_NET_ADMIN` only.
- `internal/agent/containers`: the second process: its calls, its status, and the key for secrets. `containers/runner` is the loop that decides
  and acts, one worker for each container. `containers/join.go` puts it and the loop for services together: one list in, one report out.
- `internal/agent/containers/services`: the loop for swarm services, one worker for each. Its tests run it against the fake swarm of `enginetest`.
- `internal/agent/redact`: takes secrets out of texts, such as the log of a failed task, before they leave the machine.
- `internal/agent/engine`: a client of Docker's API at its unix socket, with only the calls that this needs. It needs Docker 25 or later.
  `engine/enginetest` is the fake Docker of the tests, a swarm with its orchestrator too.
- `internal/agent/wireguard`: a copy of wireguard-go with bounded buffers; its README has the reasons.

A node needs a clock that is right. When it goes back, the other nodes refuse its handshakes until it is ahead again,
as with every WireGuard, and the control service refuses its calls.

The tests need no root and no network: whole agents run on machines in memory (`internal/agent/agenttest`), with the
real service on a test database.
