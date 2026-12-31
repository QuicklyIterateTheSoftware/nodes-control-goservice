// Command nodes-control-goservice is the control service of the project nodes: which machines are in
// the WireGuard network, with which key, address and name, and how a machine joins it.
package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"go.opentelemetry.io/otel"

	"qits.wohlben.eu/nodes-control-goservice/internal/bus"
	"qits.wohlben.eu/nodes-control-goservice/internal/certificate"
	"qits.wohlben.eu/nodes-control-goservice/internal/config"
	"qits.wohlben.eu/nodes-control-goservice/internal/figures"
	"qits.wohlben.eu/nodes-control-goservice/internal/idp"
	"qits.wohlben.eu/nodes-control-goservice/internal/ingress"
	"qits.wohlben.eu/nodes-control-goservice/internal/nodes"
	"qits.wohlben.eu/nodes-control-goservice/internal/programs"
	"qits.wohlben.eu/nodes-control-goservice/internal/release"
	"qits.wohlben.eu/nodes-control-goservice/internal/server"
	"qits.wohlben.eu/nodes-control-goservice/internal/system"
	"qits.wohlben.eu/nodes-control-goservice/migrations"
	"qits.wohlben.eu/public-ingress-golib"
	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-integrations-golib/health"
	"qits.wohlben.eu/qits-integrations-golib/httpx"
	"qits.wohlben.eu/qits-integrations-golib/telemetry"
	"qits.wohlben.eu/qits-integrations-golib/tlscert"
	"qits.wohlben.eu/qits-integrations-golib/tlsserve"
)

const appName = "nodes-control-goservice"

// agentBuild is where docker/Dockerfile puts the build of the agent. A variable for the tests.
var agentBuild = "/work/agent-build"

func main() { os.Exit(start()) }

func start() int {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	stopHangups := ignoreHangups(slog.Default())
	err := runService(ctx, nil)
	stopHangups()
	stop()
	if err != nil {
		fmt.Fprintf(os.Stderr, "nodes-control-goservice stopped: %v\n", err)
		slog.Error("nodes-control-goservice stopped", "error", err)
		return 1
	}
	return 0
}

func ignoreHangups(log *slog.Logger) func() {
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range hup {
			log.Warn("ignored a SIGHUP: only SIGINT and SIGTERM stop this service")
		}
	}()
	return func() {
		signal.Stop(hup)
		close(hup)
		<-done
	}
}

func runService(ctx context.Context, listening func(plain, secure net.Addr)) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	own, err := programs.BuildIn(agentBuild)
	if err != nil {
		return fmt.Errorf("the build of the agent: %w", err)
	}
	tokens, err := auth.FromEnv()
	if err != nil {
		return err
	}
	var holder *tlscert.Holder
	if cfg.TLS {
		if holder, err = certificate.FromEnv(tlscert.Options{Tokens: tokens}); err != nil {
			return err
		}
	}
	shutdownTel, err := telemetry.Setup(ctx, telemetry.Options{Tokens: tokens})
	switch {
	case errors.Is(err, telemetry.ErrNoEndpoint):
		shutdownTel = func(context.Context) error { return nil }
	case err != nil:
		return err
	}
	defer func() { _ = shutdownTel(context.Background()) }()

	log := telemetry.Logger(appName)
	slog.SetDefault(log)

	pool, err := db.OpenFromEnv(ctx)
	if err != nil {
		return fmt.Errorf("open the database: %w", err)
	}
	defer pool.Close()
	if _, err := db.Migrate(ctx, pool, migrations.FS, db.MigrateOptions{}); err != nil {
		return fmt.Errorf("migrate the database: %w", err)
	}
	events, err := openEvents(ctx)
	if err != nil {
		return err
	}
	defer events.Close()

	idpClient := &idp.Client{Base: cfg.IdpURL, ID: os.Getenv("QITS_RESOURCE_IDP_CLIENT_ID"), Secret: os.Getenv("QITS_RESOURCE_IDP_CLIENT_SECRET"), HTTP: systemHTTP(nil)}
	network := nodes.New(&nodes.Nodes{
		Pool:    pool,
		Targets: &system.Client{Base: cfg.SystemURL, HTTP: systemHTTP(tokens)},
		Network: nodes.Default,
		Domain:  cfg.Domain,
		Now:     time.Now,
		Random:  rand.Reader,
		Log:     log,

		OrphanVolumesFor: cfg.OrphanVolumesFor,
		RemoveUnused:     cfg.RemoveUnused,
		OwnUpdates:       cfg.OwnUpdates,
		UnusedImagesFor:  cfg.UnusedImagesFor,
		Core:             nodes.CoreServices{Owner: cfg.Deployer(), Names: strings.Split(cfg.CoreServices, ",")},
		Orchestrator:     cfg.Orchestrator(),

		MirrorVersion:   config.MirrorVersion(),
		MirrorClients:   idpClient,
		LeafIssuer:      &certificate.LeafClient{Base: cfg.CertificatesURL, HTTP: systemHTTP(tokens)},
		TrustAnchorsPEM: cfg.MgmtCAPEM,
		GlancesImage:    cfg.GlancesImage,
		ImagePullTokens: idpClient,
	})
	listeners := bus.Listeners(network, cfg.Environment, log)
	if holder != nil {
		listeners = append(listeners, certificate.Listener(holder))
	}
	stream, err := eventstream.New(eventstream.Options{
		Tokens:        tokens,
		Client:        httpx.NewClient(nil),
		DB:            events,
		Causation:     func(ctx context.Context) string { return httpx.From(ctx).CausationID },
		WithCausation: httpx.WithCausation,
		OnBehalfOf:    func(ctx context.Context) string { return httpx.From(ctx).OnBehalfOf },
		Logger:        telemetry.Logger("eventstream"),
		Publisher:     appName,
		Listeners:     listeners,
	})
	if err != nil {
		return err
	}
	network.Announce, network.DeviceRemoved = bus.Announce(stream, log), bus.Removed(stream)
	network.Happened = bus.Happened(stream)
	issuer, err := newIssuer(ctx, network)
	if err != nil {
		return fmt.Errorf("the key of the download keys: %w", err)
	}
	network.EndKey = issuer.End
	if usage := figures.New(tokens, log); usage != nil {
		network.Usage = usage.Send
	}
	go stream.Run(ctx)
	network.StartLive(ctx)
	go network.Watch(ctx, 250*time.Millisecond) // a limit is known within a second also while two tasks run (nodes-68)
	go network.KeepTelling(ctx, time.Second)
	go network.KeepWatchingContacts(ctx, 10*time.Second)
	if own == "" {
		log.Info("this service does not know which agent was built with it, so it offers the newest release", "file", agentBuild)
	} else {
		log.Info("this service offers the agent that was built with it, and no other", "build", own)
	}
	if cfg.OwnUpdates {
		log.Info("the agents update themselves")
	} else {
		log.Info("the runners of qits-system update the agents")
	}
	agents := &programs.Programs{Own: own, Base: cfg.StoreURL, HTTP: artifactsHTTP(tokens), Log: log}
	go agents.Keep(ctx, 5*time.Minute)
	go network.KeepSynced(ctx, cfg.SyncEvery, 15*time.Second)
	go network.KeepEnding(ctx, 30*time.Second)
	go network.KeepCleaningUp(ctx, time.Minute)
	go network.KeepDiskHistoryPruned(ctx, time.Hour)
	go network.KeepUsageSeriesPruned(ctx, time.Hour)
	go network.KeepMaintenance(ctx, time.Second)
	go network.KeepMirrorClients(ctx, 10*time.Second)
	go network.KeepBackupStoreCert(ctx, 10*time.Second)
	go network.Terminals.RunReaper(ctx)
	defer network.Terminals.CloseAll()

	if _, err := network.RegisterMetrics(otel.Meter("nodes-control/nodes"), nil); err != nil {
		log.Warn("node resource gauges unavailable", "error", err)
	}

	var probes health.Registry
	probes.AddReadiness("database", pool.Ping)
	probes.AddReadiness("eventstream database", events.Ping)
	if holder != nil {
		probes.AddReadiness("public-certificate", func(context.Context) error {
			if !holder.Ready() {
				return errors.New("no public certificate yet")
			}
			return nil
		})
	}

	validator := auth.NewValidator()
	entrance := newDoor(network, log)
	outside := server.NewOutside(os.Getenv(publicingress.EnvEndpointHost), os.Getenv(publicingress.EnvEndpointPort))
	releaseClient := &release.Client{Base: cfg.ReleaseURL, HTTP: systemHTTP(tokens)}
	deps := server.Deps{Auth: validator, Nodes: network, Limits: server.NewLimits(), Programs: agents, SigningKeys: releaseClient, MgmtCAPEM: cfg.MgmtCAPEM, Outside: outside, Hold: entrance.Hold, Probes: &probes, Log: log, Environment: cfg.Environment}
	handler := ingress.Wrap(server.New(deps), ingressOptions(cfg, holder, validator, tokens, log))

	plain, err := net.Listen("tcp", cfg.Addr)
	if err != nil {
		return err
	}
	opts := tlsserve.Options{
		PlainListener: plain,
		Log:           log,
		Linger:        30 * time.Second,
		ShutdownDelay: -1,
	}
	var secure net.Addr
	if holder != nil {
		tl, err := net.Listen("tcp", cfg.TLSAddr)
		if err != nil {
			plain.Close()
			return err
		}
		opts.Source, opts.TLSListener, opts.ShutdownDelay, secure = holder, tl, 0, tl.Addr()
	}
	log.Info("nodes-control-goservice listening",
		"addr", plain.Addr().String(),
		"tls", secure != nil,
		"gate", holder != nil && cfg.Gate)
	if listening != nil {
		listening(plain.Addr(), secure)
	}
	publicCtx, stopPublic := context.WithCancel(ctx)
	defer stopPublic()
	public := servePublic(publicCtx, entrance, deps, issuer, tokens, log)
	err = tlsserve.Serve(ctx, handler, opts)
	stopPublic()
	select {
	case <-public:
	case <-time.After(publicWait):
		log.Warn("the public calls did not end in time")
	}
	return err
}

// openEvents is the eventstream's own database, migrated.
func openEvents(ctx context.Context) (*db.Pool, error) {
	cfg, err := db.ConfigFromPrefix("QITS_RESOURCE_EVENTSTREAM")
	if err != nil {
		return nil, fmt.Errorf("the eventstream database: %w", err)
	}
	pool, err := db.Open(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("open the eventstream database: %w", err)
	}
	if _, err := db.Migrate(ctx, pool, eventstream.Migrations, db.MigrateOptions{}); err != nil {
		pool.Close()
		return nil, fmt.Errorf("migrate the eventstream database: %w", err)
	}
	return pool, nil
}

// artifactsHTTP has time for a program of 8 MB on a slow day.
func artifactsHTTP(tokens httpx.TokenSource) *http.Client {
	client := httpx.NewClient(tokens)
	client.Timeout = 2 * time.Minute
	return client
}

func systemHTTP(tokens httpx.TokenSource) *http.Client {
	client := httpx.NewClient(tokens)
	client.Timeout = 10 * time.Second
	return client
}

func ingressOptions(
	cfg config.Config,
	holder *tlscert.Holder,
	validator *auth.Validator,
	tokens *auth.ClientCredentials,
	log *slog.Logger,
) ingress.Options {
	if holder == nil {
		return ingress.Options{}
	}
	o := ingress.Options{CORS: cfg.CORS, Domain: cfg.Domain}
	if cfg.Gate {
		o = o.Gated(validator, tokens, log)
	}
	return o
}
