package server

import (
	"errors"
	"net/http"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/live"
)

// StreamLive answers GET /nodes/api/live. A service gets what it requested itself. So does any other caller that has no role
// of a person or an agent, as a token that was exchanged for one. With of=nodes everybody gets the ids of the nodes that change.
func (d Deps) StreamLive(w http.ResponseWriter, r *http.Request) {
	claims := auth.ClaimsFrom(r.Context())
	only := claims.Subject
	if !claims.PlainServiceClient() {
		for _, role := range readers {
			if claims.HasRole(role) {
				only = ""
			}
		}
	}
	var until time.Time
	if claims.ExpiresAt != nil {
		until = claims.ExpiresAt.Time
	}
	what, serve := "containers", func() error { return d.Nodes.ServeLive(w, r, only, until) }
	if of, given := r.URL.Query()["of"]; given {
		if len(of) != 1 || of[0] != "nodes" {
			problem(w, http.StatusBadRequest, apigen.Problem{Code: "invalid-request", Message: "of can only be nodes"})
			return
		}
		what, serve = "nodes", func() error { return d.Nodes.ServeChanges(w, r, until) }
	}
	err := serve()
	switch {
	case err == nil:
	case errors.Is(err, live.ErrTooMany), errors.Is(err, live.ErrClosed):
		problem(w, http.StatusServiceUnavailable, apigen.Problem{Code: "unavailable", Message: err.Error()})
	default: // the state cannot be read
		_ = d.failed(r, err)
		problem(w, http.StatusServiceUnavailable, apigen.Problem{Code: "unavailable", Message: "the " + what + " cannot be read now"})
	}
}
