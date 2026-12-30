package main

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/door"
	"qits.wohlben.eu/nodes-control-goservice/internal/server"
	"qits.wohlben.eu/public-ingress-golib"
)

type noToken struct{}

func (noToken) Token(context.Context) (string, error) { return "", errors.New("no token") }

// held is a door that is open.
func held(log *slog.Logger) *door.Door {
	d := &door.Door{Until: func(context.Context) (time.Time, error) { return time.Time{}, nil }, TellEnded: func(context.Context) error { return nil }, Now: time.Now, Log: log}
	d.Hold()
	return d
}

// The service registers at the host that the deployer names, and only there; without one nothing is public.
func TestTheRegistrationAtThePublicIngress(t *testing.T) {
	t.Setenv("QITS_WORKLOAD_CERTIFICATE_URL", "https://127.0.0.1:1/x")
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	heard := make(chan string, 100)
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{GetConfigForClient: func(h *tls.ClientHelloInfo) (*tls.Config, error) {
		heard <- h.ServerName + " " + strings.Join(h.SupportedProtos, ",")
		return nil, errors.New("heard enough")
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { _ = c.(*tls.Conn).Handshake(); _ = c.Close() }()
		}
	}()
	var got publicingress.Options
	publicOptions = func(o *publicingress.Options) { o.Address, got = ln.Addr().String(), *o }
	defer func() { publicOptions = func(*publicingress.Options) {} }()

	ends := func(done <-chan struct{}) {
		t.Helper()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("the registration did not end")
		}
	}
	issuer := &publicingress.Issuer{PublicKeys: []ed25519.PublicKey{ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize)).Public().(ed25519.PublicKey)}}
	for host, port := range map[string]string{"": "", "nodes.public.example.test": ""} { // none, and half of one
		t.Setenv(publicingress.EnvEndpointHost, host)
		t.Setenv(publicingress.EnvEndpointPort, port)
		ctx, stop := context.WithCancel(t.Context())
		if host != "" {
			time.AfterFunc(100*time.Millisecond, stop) // the door tries again, until the service stops
		}
		ends(servePublic(ctx, held(quiet), server.Deps{}, issuer, noToken{}, quiet))
		stop()
	}
	t.Setenv(publicingress.EnvEndpointHost, "nodes.public.example.test")
	t.Setenv(publicingress.EnvEndpointPort, "8443")
	ctx, stop := context.WithCancel(t.Context())
	done := servePublic(ctx, held(quiet), server.Deps{}, issuer, noToken{}, quiet)
	select {
	case hello := <-heard:
		if hello != "nodes.public.example.test public-ingress/1" {
			t.Error(hello)
		}
	case <-time.After(10 * time.Second):
		t.Error("it dials nobody")
	}
	stop()
	ends(done)
	if strings.Join(got.Prefixes, " ") != "/join /join/sh /join/nodes-agent /join/public-ingress" || got.MaxBodyBytes != 4<<10 || len(got.ExtraHeaders) != 0 || got.Issuer != issuer ||
		got.DrainTimeout != publicingress.DefaultMaxRequestDuration { // so no request is cut when the door closes
		t.Errorf("%+v", got)
	}
}
