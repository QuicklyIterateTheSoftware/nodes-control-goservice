`nodes-backup-store.gz` is put here before the agent is built, for the same architecture (`docker/Dockerfile`):

    CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /tmp/nodes-backup-store ./cmd/nodes-backup-store
    gzip -n9 < /tmp/nodes-backup-store > internal/agent/containers/backupstore/program/nodes-backup-store.gz

It is not committed. An agent that was built without it reports an error when configured as the backup host.
