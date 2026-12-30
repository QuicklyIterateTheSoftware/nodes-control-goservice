// Package ingress puts the platform edge's CORS rules, browser session gate and credential check in
// front of the service.
package ingress

import (
	"log/slog"
	"net/http"

	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/cors"
)

// OpenPaths are the only paths that answer without a credential, on an exact match: the deployer's
// health probes, the names (they go into the public DNS zone), the join (its token is the proof) with the
// agent that a new machine downloads for it (a program that is no secret), and
// the calls of the agents (each carries a signed token of its own). Those that are operations are the ones that
// docs/openapi.yml marks with x-qits-open.
var OpenPaths = []string{
	"/nodes/q/health",
	"/nodes/q/health/live",
	"/nodes/q/health/ready",
	"/nodes/q/health/started",
	"/nodes/api/names",
	"/join",
	"/join/sh",
	"/join/nodes-agent/linux-amd64",
	"/join/nodes-agent/linux-arm64",
	"/nodes/api/agent/peers",
	"/nodes/api/agent/report",
	"/nodes/api/agent/resources",
	"/nodes/api/agent/container-usage",
	"/nodes/api/agent/update",
}

// OpenPrefixes are the versioned script and agent downloads, and the calls of the agents about containers and services,
// most of which have an id in their path. They and all below them are open in the same way: each agent call checks its
// token itself.
var OpenPrefixes = []string{
	"/join/sh/",
	"/join/nodes-agent/",
	"/nodes/api/agent/containers",
	"/nodes/api/agent/container-logs",
	"/nodes/api/agent/service-comparisons",
	"/nodes/api/agent/service-logs",
	"/nodes/api/agent/services",
	"/nodes/api/agent/terminals",
}

// SessionPaths are what a browser may read with a qits-session cookie.
var SessionPaths = []string{"/nodes/q/openapi"}

// Options configure Wrap.
type Options struct {
	Session *auth.SessionGate
	Gate    *auth.Normalizer
	CORS    bool
	Domain  string
}

// Gated is o with the credential check and the browser's session.
func (o Options) Gated(validator *auth.Validator, client *auth.ClientCredentials, log *slog.Logger) Options {
	o.Gate = &auth.Normalizer{Validator: validator, Client: client, Domain: o.Domain, Log: log}
	o.Session = &auth.SessionGate{Client: client, Log: log}
	return o
}

// Wrap puts them in front of h.
func Wrap(h http.Handler, o Options) http.Handler {
	if o.Gate != nil {
		o.Gate.HealthPaths, o.Gate.AnonymousPaths = OpenPaths, OpenPrefixes
		h = o.Gate.Middleware(h)
	}
	if o.Session != nil {
		o.Session.Paths = SessionPaths
		h = o.Session.Middleware(h)
	}
	if o.CORS {
		h = cors.Middleware(o.Domain)(h)
	}
	return h
}
