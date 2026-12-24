package server

import (
	"net/http"
	"slices"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/qits-integrations-golib/apicall"
	"qits.wohlben.eu/qits-integrations-golib/httpx"
)

// What the service registers at the public ingress (qits-5016). The prefixes are those of
// .config/qits/endpoints.yml. A header that is neither here nor in the list of publicclaim does not arrive: Prefer is
// left out on purpose, see Public.
var (
	PublicPrefixes = []string{"/join", "/nodes/api/agent"}
	// MaxPublicBody is that of a report, the largest.
	MaxPublicBody = int64(maxReport)

	PublicHeaders = []string{"Nodes-Agent-Token"}
)

// publicCalls are all that the internet can call. What a new machine downloads is not here: that is a public artifact. A prefix would let through whatever is added below it later.
var publicCalls = []string{
	"POST /join",
	"GET /nodes/api/agent/peers",
	"PUT /nodes/api/agent/report",
}

// Public answers what comes through the public ingress: publicCalls, and 404 to everything else. No
// operation that needs a sign-in is on its mux, and no credential is read.
//
// Nobody waits here for a change of the list: the ingress runs 16 calls of this service at once, and 4 of one
// address, so waiting agents would take them all. An agent asks again after a while instead.
func Public(d Deps) http.Handler {
	d.public = true
	mux := http.NewServeMux()
	wire := apicall.Options{ContentLength: true}
	apigen.RegisterAgents(signing{mux, d}, d, apicall.Open, d.failed, wire)
	apigen.RegisterJoining(signing{mux, d}, d, apicall.Open, d.failed, wire)
	api := httpx.Middleware(mux)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !slices.Contains(publicCalls, r.Method+" "+r.URL.Path) {
			http.NotFound(w, r)
			return
		}
		r = r.Clone(r.Context())
		r.Header.Del("Prefer")
		api.ServeHTTP(w, r)
	})
}
