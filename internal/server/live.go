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
// of a person or an agent, as a token that was exchanged for one.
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
	err := d.Nodes.ServeLive(w, r, only, until)
	switch {
	case err == nil:
	case errors.Is(err, live.ErrTooMany), errors.Is(err, live.ErrClosed):
		problem(w, http.StatusServiceUnavailable, apigen.Problem{Code: "unavailable", Message: err.Error()})
	default: // the state cannot be read
		_ = d.failed(r, err)
		problem(w, http.StatusServiceUnavailable, apigen.Problem{Code: "unavailable", Message: "the containers cannot be read now"})
	}
}
