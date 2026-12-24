package main

import (
	"context"
	"log/slog"
	"os"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/server"
	"qits.wohlben.eu/qits-integrations-golib/publicclaim"
	"qits.wohlben.eu/qits-integrations-golib/trust"
)

// publicStreams are the calls served at once for the public ingress. It has at most 32 open on one session, 16
// that run and those that are ending. One ends here a moment later than there, so this is more: a refused one is a 502.
const publicStreams = 48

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
		Prefixes: server.PublicPrefixes, Handler: server.Public(d), Workload: workload, Log: log,
		ExtraHeaders: server.PublicHeaders, MaxBodyBytes: server.MaxPublicBody, MaxStreams: publicStreams,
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
