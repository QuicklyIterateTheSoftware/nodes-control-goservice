package main

import (
	"context"
	"crypto/ed25519"
	"log/slog"
	"os"
	"slices"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/door"
	"qits.wohlben.eu/nodes-control-goservice/internal/nodes"
	"qits.wohlben.eu/nodes-control-goservice/internal/server"
	"qits.wohlben.eu/public-ingress-golib"
	"qits.wohlben.eu/qits-integrations-golib/trust"
)

// publicWait bounds the last public calls when the service stops: they may take publicDrain, and a task has 30 s.
const publicWait = 25 * time.Second

// publicDrain is what a join or a download under way gets when the public join closes: as long as publicingress lets any
// request run, so none is cut.
const publicDrain = publicingress.DefaultMaxRequestDuration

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

// newDoor opens the public join while an invitation for a machine outside needs it. servePublic runs it.
func newDoor(network *nodes.Nodes, log *slog.Logger) *door.Door {
	return &door.Door{Until: network.OutsideUntil, TellEnded: network.TellEnded, Now: network.Now, Log: log}
}

// servePublic runs the door until ctx ends: while it is open, what is public is registered at the public ingress. A
// failure is only logged: the private network has the service without it. The channel closes when the last call is
// answered.
func servePublic(ctx context.Context, entrance *door.Door, d server.Deps, issuer *publicingress.Issuer, tokens trust.TokenSource, log *slog.Logger) <-chan struct{} {
	done := make(chan struct{})
	if os.Getenv(publicingress.EnvEndpointHost) == "" {
		log.Info("no public endpoint: the deployer named no public host", "variable", publicingress.EnvEndpointHost)
		close(done)
		return done
	}
	// The certificate is there before a session needs it: its first failed attempt is repeated only after 30 s, which is
	// longer than an invitation waits.
	workload := &trust.Workload{URL: trust.WorkloadURL(), Tokens: tokens}
	go workload.Run(ctx)
	opts := publicingress.Options{
		Prefixes: slices.Clone(server.PublicPrefixes), Handler: server.Public(d), Workload: workload, Log: log,
		MaxBodyBytes: server.MaxPublicBody, DrainTimeout: publicDrain, Issuer: issuer,
	}
	publicOptions(&opts)
	entrance.Serve = func(ctx context.Context) error { return publicingress.Serve(ctx, opts) }
	go func() {
		defer close(done)
		entrance.Run(ctx)
	}()
	return done
}
