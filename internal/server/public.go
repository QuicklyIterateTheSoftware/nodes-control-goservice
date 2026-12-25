package server

import (
	"net/http"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/qits-integrations-golib/apicall"
	"qits.wohlben.eu/qits-integrations-golib/httpx"
)

// PublicPrefix is the join of a machine at the public ingress (qits-5016).
const PublicPrefix = "/join"

// PublicPrefixes are what the service registers at the public ingress, as in .config/qits/endpoints.yml: the join, and
// the join script and the agent below it, which the ingress lets through only with a download key (nodes-3). Each has a
// route of its own, so the ingress shows it live.
var PublicPrefixes = []string{PublicPrefix, "/join/sh", "/join/nodes-agent"}

// MaxPublicBody is that of a join.
const MaxPublicBody = maxBody

// Public answers what comes through the public ingress: the join of a machine, and 404 to everything else. A machine that
// has joined is inside, and needs no public address.
func Public(d Deps) http.Handler {
	mux := http.NewServeMux()
	apigen.RegisterJoining(signing{mux, d}, d, apicall.Open, d.failed, apicall.Options{ContentLength: true})
	api := httpx.Middleware(mux)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != PublicPrefix {
			http.NotFound(w, r)
			return
		}
		api.ServeHTTP(w, r)
	})
}
