package server

import (
	"net/http"
	"slices"
	"strings"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/programs"
	"qits.wohlben.eu/qits-integrations-golib/apicall"
	"qits.wohlben.eu/qits-integrations-golib/httpx"
)

// PublicPrefix is the join of a machine at the public ingress (qits-5016).
const PublicPrefix = "/join"

// PublicPrefixes are what the service registers at the public ingress, as in .config/qits/endpoints.yml: the join, and
// the join script and the agent below it, which the ingress lets through only with a download key (nodes-3). Each has a
// route of its own, so the ingress shows it live. /join/probe is registered only for the live check of qits-5263 and
// answers 404 (nodes-21); nodes-22 takes it out again.
var PublicPrefixes = []string{PublicPrefix, "/join/sh", "/join/nodes-agent", "/join/probe"}

// MaxPublicBody is that of a join.
const MaxPublicBody = maxBody

// Public answers what comes through the public ingress: the join of a machine, the script and the agent for it, and 404
// to everything else. The public ingress lets the script and the agent through only with the download key of a join
// token (.config/qits/endpoints.yml). A machine that has joined is inside, and needs no public address.
func Public(d Deps) http.Handler {
	mux := http.NewServeMux()
	apigen.RegisterJoining(signing{mux, d}, d, apicall.Open, d.failed, apicall.Options{ContentLength: true})
	files := http.NewServeMux()
	registerPrograms(files, d)
	api, downloads := httpx.Middleware(mux), httpx.Middleware(files)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == PublicPrefix:
			api.ServeHTTP(w, r)
		case r.Method == http.MethodGet && (r.URL.Path == PublicPrefix+"/sh" || isProgramPath(r.URL.Path)):
			downloads.ServeHTTP(w, r)
		default:
			http.NotFound(w, r)
		}
	})
}

// isProgramPath is the path of the agent for a platform.
func isProgramPath(path string) bool {
	platform, ok := strings.CutPrefix(path, PublicPrefix+"/nodes-agent/")
	return ok && slices.Contains(programs.Platforms, platform)
}
