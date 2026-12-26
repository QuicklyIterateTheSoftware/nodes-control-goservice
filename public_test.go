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

	"qits.wohlben.eu/nodes-control-goservice/internal/server"
	"qits.wohlben.eu/qits-integrations-golib/publicclaim"
)

type noToken struct{}

func (noToken) Token(context.Context) (string, error) { return "", errors.New("no token") }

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
	var got publicclaim.Options
	publicOptions = func(o *publicclaim.Options) { o.Address, got = ln.Addr().String(), *o }
	defer func() { publicOptions = func(*publicclaim.Options) {} }()

	ends := func(done <-chan struct{}) {
		t.Helper()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("the registration did not end")
		}
	}
	issuer := &publicclaim.Issuer{PublicKeys: []ed25519.PublicKey{ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize)).Public().(ed25519.PublicKey)}}
	for host, port := range map[string]string{"": "", "nodes.public.example.test": ""} { // none, and half of one
		t.Setenv(publicclaim.EnvEndpointHost, host)
		t.Setenv(publicclaim.EnvEndpointPort, port)
		ends(servePublic(t.Context(), server.Deps{}, issuer, noToken{}, quiet))
	}
	t.Setenv(publicclaim.EnvEndpointHost, "nodes.public.example.test")
	t.Setenv(publicclaim.EnvEndpointPort, "8443")
	ctx, stop := context.WithCancel(t.Context())
	done := servePublic(ctx, server.Deps{}, issuer, noToken{}, quiet)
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
	if strings.Join(got.Prefixes, " ") != "/join /join/sh /join/nodes-agent /join/probe" || got.MaxBodyBytes != 4<<10 || len(got.ExtraHeaders) != 0 || got.Issuer != issuer {
		t.Errorf("%+v", got)
	}
}
