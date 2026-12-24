package server

import (
	"net/http"
	"slices"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/qits-integrations-golib/apicall"
	"qits.wohlben.eu/qits-integrations-golib/httpx"
)

// clientHeader is the public ingress's name for the client of a request, a pseudonym of its address. The ingress
// removes a client's own.
const clientHeader = "Public-Ingress-Client"

// What the service registers at the public ingress (qits-5016). The prefixes are those of
// .config/qits/endpoints.yml. A header that is neither here nor in the list of publicclaim does not arrive: Prefer is
// left out on purpose, see Public.
var (
	PublicPrefixes = []string{"/join", "/nodes/api/agent"}
	// MaxPublicBody is that of a report, the largest.
	MaxPublicBody = int64(maxReport)

	PublicHeaders = []string{"Nodes-Agent-Token", clientHeader}
)

// publicCalls are all that the internet can call. A prefix would let through whatever is added below it later.
var publicCalls = []string{
	"GET /join/sh",
	"GET /join/nodes-agent/linux-amd64",
	"GET /join/nodes-agent/linux-arm64",
	"POST /join",
	"GET /nodes/api/agent/peers",
	"PUT /nodes/api/agent/report",
}

// Public answers what comes through the public ingress, at url: publicCalls, and 404 to everything else. No
// operation that needs a sign-in is on its mux, and no credential is read.
//
// Nobody waits here for a change of the list: the ingress runs 16 calls of this service at once, and 4 of one
// address, so waiting agents would take them all. An agent asks again after a while instead.
func Public(d Deps, url string) http.Handler {
	d.public = url
	mux := http.NewServeMux()
	wire := apicall.Options{ContentLength: true}
	apigen.RegisterAgents(signing{mux, d}, d, apicall.Open, d.failed, wire)
	apigen.RegisterJoining(signing{mux, d}, d, apicall.Open, d.failed, wire)
	registerPrograms(mux, d)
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

// url is where the caller reaches the service, and what the script goes on with.
func (d Deps) url() string {
	if d.public != "" {
		return d.public
	}
	return "https://nodes." + d.Nodes.Domain
}

// mayDownload lets a download run until done is called, or says no.
func (d Deps) mayDownload(r *http.Request) (done func(), ok bool) {
	if d.public != "" {
		return d.Limits.publicDownload(r.Header.Get(clientHeader))
	}
	return func() {}, d.Limits.download()
}
