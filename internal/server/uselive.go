package server

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/coder/websocket"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/nodes"
	"qits.wohlben.eu/nodes-control-goservice/internal/terminals"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/live"
)

// maxUseMessage holds the largest list that is taken, of 200 subjects.
const maxUseMessage = 160 << 10

// useReaders are those of getContainerUsage at qits-observability, which has the same figures.
var useReaders = []string{"qits:admin", "qits:admin-agent", "qits:desk-admin", "qits:agent"}

// seesAllUse says whether the caller sees what is no deployment's. It is the rule of getContainerUsage: who is bound to a project, which is everybody but
// these, is told of deployments only. A role that nobody thought of is bound too.
func seesAllUse(claims *auth.Claims) bool {
	return slices.ContainsFunc([]string{"qits:admin", "qits:admin-agent", "qits:system"}, claims.HasRole)
}

// useSocket is a WebSocket for the hub, which knows no library.
type useSocket struct{ conn *websocket.Conn }

func (s useSocket) Read(ctx context.Context) ([]byte, error) {
	kind, message, err := s.conn.Read(ctx)
	if err == nil && kind != websocket.MessageText {
		return nil, nil // no list: it is refused
	}
	return message, err
}

func (s useSocket) Write(ctx context.Context, message []byte) error {
	return s.conn.Write(ctx, websocket.MessageText, message)
}

// StreamUse answers GET /nodes/api/use/live (nodes-153).
func (d Deps) StreamUse(w http.ResponseWriter, r *http.Request) {
	claims := auth.ClaimsFrom(r.Context())
	switch {
	case !isWebSocketRequest(r):
		w.Header().Set("Upgrade", "websocket")
		problem(w, http.StatusUpgradeRequired, apigen.Problem{Code: "invalid-request", Message: "this is only a WebSocket"})
		return
	case !terminals.OriginAllowed(r, d.Nodes.Domain):
		http.Error(w, "origin not allowed", http.StatusForbidden)
		return
	}
	left, err := d.Nodes.OpenUse(claims.Subject)
	if err != nil {
		problem(w, http.StatusServiceUnavailable, apigen.Problem{Code: "unavailable", Message: err.Error()})
		return
	}
	defer left()
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify: true, // the origin is checked above
		Subprotocols:       []string{auth.WebSocketBearerMarker},
	})
	if err != nil {
		return // it is answered
	}
	defer conn.CloseNow() //nolint:errcheck // closed below, or broken
	conn.SetReadLimit(maxUseMessage)
	var until time.Time
	if claims.ExpiresAt != nil {
		until = claims.ExpiresAt.Time
	}
	all := seesAllUse(claims)
	err = d.Nodes.UseLive(r.Context(), useSocket{conn}, func(kind string) bool {
		return all || kind == nodes.OwnerDeployment || kind == nodes.OwnerNode
	}, until)
	code, reason, refusal := websocket.StatusNormalClosure, "", (*nodes.Refusal)(nil)
	switch {
	case err == nil:
	case errors.As(err, &refusal):
		code, reason = websocket.StatusPolicyViolation, refusal.Message
	case errors.Is(err, live.ErrNothingAsked):
		code, reason = websocket.StatusPolicyViolation, err.Error()
	case errors.Is(err, live.ErrTooMany):
		code, reason = websocket.StatusTryAgainLater, err.Error()
	case errors.Is(err, live.ErrClosed):
		code, reason = websocket.StatusServiceRestart, err.Error()
	default:
		_ = d.failed(r, err)
		code, reason = websocket.StatusInternalError, "internal error"
	}
	_ = conn.Close(code, reason)
}
