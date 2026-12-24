package server

import (
	"net/http"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/qits-integrations-golib/apicall"
	"qits.wohlben.eu/qits-integrations-golib/httpx"
)

// PublicPrefix is what the service registers at the public ingress (qits-5016), as in .config/qits/endpoints.yml.
const PublicPrefix = "/join"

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
