# nodes-control-goservice

The control service of the project `nodes`, at `https://nodes.<domain>` (qits-5011): which machines
are in the WireGuard network `100.97.0.0/24`, with which key, address and name, and how a machine
joins. It moves no packet: the agents on the nodes do that, from the peer list they read here.

[docs/contract.md](docs/contract.md) is the contract with the agents and qits-dns.
`docs/openapi.yml` has every operation and who may call it.

- **A node is a target of qits-system**, by the target's id. Every target is listed, joined or not.
  The targets are read at the start, every three minutes, after a `TargetRenamed`, and when a token is
  made for an unknown one. `TargetDeleted` deletes the node. While qits-system is away, everything known
  stays as it is.
- **Its name is the target's.** A name that is no DNS label, or that another node still has, gives no
  name: the node says so in `nameProblem`, and a warning is logged. It works without one.
- **Joining.** An admin makes a token for one target: one use, an hour by default, and only its sha256
  is stored. A new token replaces an open one. A join replaces the node's keys and keeps its address. The
  same token with the same keys answers again until it expires, for a machine that lost the answer.
- **Agents** sign each call with an Ed25519 key of their own, whose public half came with the join. Such a
  token lives two minutes at most and works once. `internal/nodes/agent.go` has the checks.
- **Gateways** are nodes with a recorded public address, up to 46. None is special, and the network starts
  without one.
- **Agents report** their machine's addresses, their port and the way to each peer (`internal/nodes/report.go`).
  A node shows the last report.
- **Direct connections** (`internal/nodes/direct.go`): a node calls another at an address, and the pair needs no
  gateway. Every role that may read may define one, as it opens no port; only the admin roles may use an address
  that the called node does not report, and replace or delete such a connection.
- **Suggestions** (`internal/nodes/suggest.go`): agents test the addresses that others report, where that can work, and
  a direct connection that passed in one direction is suggested. The same roles accept or dismiss it. Every write
  works out the tests and the open suggestions again.
- **Private keys** never come here.
- **The memory of an agent** is a setting of its node, 128 MiB unless a join token or an admin says
  otherwise.
- **Removing** a node takes its keys, address, allowed ports, memory limit and token. Its public
  addresses stay: they say where the machine is. So do its direct connections.
- **Names** for qits-dns: `<node>.nodes.<domain>` and `public.<node>.nodes.<domain>`. It reads them
  every three minutes.
- **Two tasks can run at once**, as during a deployment. Each write locks the one row of `network`.
- **One event,** `NodeDirectConnectionSuggested`, for a new suggestion, at most once a day for a pair at one
  address.

`POST /join` and `/nodes/api/agent` answer without a sign-in and have rate limits (`internal/server/limits.go`),
but are reachable from the private network only. qits-5016 makes them public.

## Settings

| Variable | Default |
| --- | --- |
| `QITS_NODES_SYNC_EVERY` | `3m`, how often the targets are read without an event |
| `QITS_NODES_SYSTEM_URL` | `https://system.qits.<domain>/system` |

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
have fixed names there: `Bearer contract-qits-agent` is somebody with the role `qits:agent`, and
`contract-agent-of-laptop` stands for a new token that the agent of the node `laptop` signs.
