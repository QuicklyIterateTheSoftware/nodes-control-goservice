package main

import (
	"context"
	"log/slog"
	"os"
	"slices"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/server"
	"qits.wohlben.eu/qits-integrations-golib/publicclaim"
	"qits.wohlben.eu/qits-integrations-golib/trust"
)

// publicWait is longer than publicclaim takes to release (1 s) and to drain (20 s), and shorter than a task has to
// stop (30 s).
const publicWait = 25 * time.Second

// publicOptions is for tests.
var publicOptions = func(*publicclaim.Options) {}

// servePublic registers what is public at the public ingress until ctx ends. A failure is only logged: the private
// network has the service without it. The channel closes when the last call is answered.
func servePublic(ctx context.Context, d server.Deps, tokens trust.TokenSource, log *slog.Logger) <-chan struct{} {
	done := make(chan struct{})
	if os.Getenv(publicclaim.EnvEndpointHost) == "" {
		log.Info("no public endpoint: the deployer named no public host", "variable", publicclaim.EnvEndpointHost)
		close(done)
		return done
	}
	workload := &trust.Workload{URL: trust.WorkloadURL(), Tokens: tokens}
	go workload.Run(ctx)
	opts := publicclaim.Options{
		Prefixes: slices.Clone(server.PublicPrefixes), Handler: server.Public(d), Workload: workload, Log: log,
		MaxBodyBytes: server.MaxPublicBody,
	}
	publicOptions(&opts)
	go func() {
		defer close(done)
		if err := publicclaim.ServeIngress(ctx, opts); err != nil {
			log.Error("nothing is public: the registration at the public ingress did not start", "error", err)
		}
	}()
	return done
}
