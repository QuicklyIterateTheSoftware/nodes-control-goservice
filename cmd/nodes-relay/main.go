// Command nodes-relay takes the packets of other nodes into the shared network of this one (nodes-15). The agent for containers makes it a container; the
// program is in the agent's own. See internal/relay.
package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"qits.wohlben.eu/nodes-control-goservice/internal/relay"
	"qits.wohlben.eu/nodes-control-goservice/internal/relay/kerneltcp"
	"qits.wohlben.eu/nodes-control-goservice/internal/relay/memlimit"
	"qits.wohlben.eu/nodes-control-goservice/internal/relay/wire"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	hard, soft := memlimit.Apply("/sys/fs/cgroup")
	log.Info("the relay starts", "memoryBytes", hard, "softLimitBytes", soft)
	if err := relay.Run(ctx, relay.Options{SocketDir: wire.SocketDir, ShareDir: wire.ShareDir, StatusDir: wire.StatusDir, Log: log, Kernel: kerneltcp.Open}); err != nil {
		log.Error("the relay ends", "error", err)
		os.Exit(1)
	}
}
