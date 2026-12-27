`nodes-relay.gz` is put here before the agent is built, for the same architecture (`docker/Dockerfile`):

    CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /tmp/nodes-relay ./cmd/nodes-relay
    gzip -n9 < /tmp/nodes-relay > internal/agent/containers/relays/program/nodes-relay.gz

It is not committed. An agent that was built without it shares no network, and says so.
