package main

import (
	"context"
	"log/slog"
	"net"
	"os"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/server"
	"qits.wohlben.eu/qits-integrations-golib/publicclaim"
	"qits.wohlben.eu/qits-integrations-golib/trust"
)

// publicStreams are the calls served at once for the public ingress. It forwards 16 on one session; a call that it has
// just given up may still end here.
const publicStreams = 32

// publicWait is longer than publicclaim takes to release (1 s) and to drain (20 s), and shorter than a task has to
// stop (30 s).
const publicWait = 25 * time.Second

// publicOptions is for tests.
var publicOptions = func(*publicclaim.Options) {}

// publicURL is where the public ingress serves this service, as the deployer says it: https://nodes.public.<domain>:8443.
// It is empty without a public endpoint.
func publicURL() string {
	host, port := os.Getenv(publicclaim.EnvEndpointHost), os.Getenv(publicclaim.EnvEndpointPort)
	if host == "" {
		return ""
	}
	if port != "" && port != "443" {
		host = net.JoinHostPort(host, port)
	}
	return "https://" + host
}

// servePublic registers what is public at the public ingress until ctx ends. A failure is only logged: the private
// network has the service without it. The channel closes when the last call is answered.
func servePublic(ctx context.Context, d server.Deps, tokens trust.TokenSource, log *slog.Logger) <-chan struct{} {
	done := make(chan struct{})
	url := publicURL()
	if url == "" {
		log.Info("no public endpoint: the deployer named no public host", "variable", publicclaim.EnvEndpointHost)
		close(done)
		return done
	}
	workload := &trust.Workload{URL: trust.WorkloadURL(), Tokens: tokens}
	go workload.Run(ctx)
	opts := publicclaim.Options{
		Prefixes: server.PublicPrefixes, Handler: server.Public(d, url), Workload: workload, Log: log,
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
