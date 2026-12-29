package main

import (
	"context"
	"crypto/ed25519"
	"log/slog"
	"os"
	"slices"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/nodes"
	"qits.wohlben.eu/nodes-control-goservice/internal/server"
	"qits.wohlben.eu/public-ingress-golib"
	"qits.wohlben.eu/qits-integrations-golib/trust"
)

// publicWait is longer than publicingress takes to release (1 s) and to drain (20 s), and shorter than a task has to
// stop (30 s).
const publicWait = 25 * time.Second

// publicOptions is for tests.
var publicOptions = func(*publicingress.Options) {}

// newIssuer makes the service the issuer of the download keys in its join tokens: the public ingress learns the public
// key, and which keys have ended.
func newIssuer(ctx context.Context, network *nodes.Nodes) (*publicingress.Issuer, error) {
	key, err := network.IssuerKey(ctx)
	if err != nil {
		return nil, err
	}
	return &publicingress.Issuer{PublicKeys: []ed25519.PublicKey{key}, Ended: func(ctx context.Context) ([]publicingress.Ended, error) {
		keys, err := network.EndedKeys(ctx)
		if err != nil {
			return nil, err
		}
		out := make([]publicingress.Ended, len(keys))
		for i, k := range keys {
			out[i] = publicingress.Ended{ID: k.ID, Until: k.Until}
		}
		return out, nil
	}}, nil
}

// servePublic registers what is public at the public ingress until ctx ends. A failure is only logged: the private
// network has the service without it. The channel closes when the last call is answered.
func servePublic(ctx context.Context, d server.Deps, issuer *publicingress.Issuer, tokens trust.TokenSource, log *slog.Logger) <-chan struct{} {
	done := make(chan struct{})
	if os.Getenv(publicingress.EnvEndpointHost) == "" {
		log.Info("no public endpoint: the deployer named no public host", "variable", publicingress.EnvEndpointHost)
		close(done)
		return done
	}
	workload := &trust.Workload{URL: trust.WorkloadURL(), Tokens: tokens}
	go workload.Run(ctx)
	opts := publicingress.Options{
		Prefixes: slices.Clone(server.PublicPrefixes), Handler: server.Public(d), Workload: workload, Log: log,
		MaxBodyBytes: server.MaxPublicBody, Issuer: issuer,
	}
	publicOptions(&opts)
	go func() {
		defer close(done)
		if err := publicingress.Serve(ctx, opts); err != nil {
			log.Error("nothing is public: the registration at the public ingress did not start", "error", err)
		}
	}()
	return done
}
