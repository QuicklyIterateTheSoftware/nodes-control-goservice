# nodes-agent for a machine whose services all run in Docker: one static Go binary on UBI minimal.
#
#     docker build -f docker/agent.Dockerfile --build-arg QITS_DOMAIN=<domain> --build-arg QITS_VERSION=<release> ...
#
# It runs with the network of the host, or of the one container that shall be the node, and one right:
#
#     docker run --detach --restart always --network host --cap-drop ALL --cap-add NET_ADMIN \
#       --security-opt no-new-privileges --read-only --tmpfs /run/nodes-agent --device /dev/net/tun \
#       --memory 128m --volume nodes-agent:/var/lib/nodes-agent \
#       --volume <file with the join token>:/run/join-token:ro \
#       --env NODES_AGENT_URL=https://nodes.<domain> --env NODES_AGENT_TOKEN_FILE=/run/join-token <image>
#
# The agent is root there without root's rights: Docker gives a right only to root.

ARG QITS_DOMAIN=wohlben.eu

# --- build: the static binary -----------------------------------------------------------------
FROM registry.qits.${QITS_DOMAIN}/hub/library/golang:1.27 AS build
ARG QITS_DOMAIN
ARG GOPROXY
ARG GONOSUMDB
ENV CGO_ENABLED=0 GOTOOLCHAIN=local
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=secret,id=qits-client-id \
    --mount=type=secret,id=qits-client-secret \
    set -eu; \
    GOPROXY="${GOPROXY:-https://registry.qits.$QITS_DOMAIN/artifacts/go/go,https://registry.qits.$QITS_DOMAIN/artifacts/go/golang,off}"; \
    GONOSUMDB="${GONOSUMDB:-qits.$QITS_DOMAIN}"; \
    export GOPROXY GONOSUMDB; \
    id="$(cat /run/secrets/qits-client-id 2>/dev/null || true)"; \
    secret="$(cat /run/secrets/qits-client-secret 2>/dev/null || true)"; \
    if [ -n "$secret" ]; then \
      NETRC=/tmp/qits-netrc; export NETRC; \
      (umask 077; printf 'machine registry.qits.%s login %s password %s\n' \
        "$QITS_DOMAIN" "$id" "$secret" > "$NETRC"); \
    fi; \
    status=0; \
    go mod download || status=$?; \
    rm -f /tmp/qits-netrc; \
    exit "$status"
COPY . .
ARG QITS_VERSION=dev
RUN GOPROXY=off go build -trimpath -ldflags "-s -w -X main.version=$QITS_VERSION" -o /out/nodes-agent ./cmd/nodes-agent

# --- runtime ------------------------------------------------------------------------------------
FROM registry.qits.${QITS_DOMAIN}/redhat/ubi9/ubi-minimal:9.6
COPY --from=build /out/nodes-agent /usr/local/bin/nodes-agent
VOLUME /var/lib/nodes-agent
HEALTHCHECK --interval=1m CMD ["/usr/local/bin/nodes-agent", "status"]
ENTRYPOINT ["/usr/local/bin/nodes-agent", "run"]
