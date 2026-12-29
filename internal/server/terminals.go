package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/nodes"
	"qits.wohlben.eu/qits-integrations-golib/auth"
)

// isTerminalOperator reports whether the caller is a person (never a platform service client,
// including qits:system) holding one of the operator roles allowed to open, attach to, or close
// a terminal. Matches qits-system's terminal operator rule while keeping platform services out
// of container execution (nodes-13, nodes-20).
func isTerminalOperator(claims *auth.Claims) bool {
	if claims == nil || claims.PlainServiceClient() {
		return false
	}
	return claims.HasRole("qits:admin") || claims.HasRole("qits:admin-agent") || claims.HasRole("qits:desk-admin")
}

func isWebSocketRequest(r *http.Request) bool {
	return strings.EqualFold(strings.TrimSpace(r.Header.Get("Upgrade")), "websocket")
}

func (d Deps) OpenTerminal(ctx context.Context, call apigen.OpenTerminalCall) (apigen.OpenTerminalAnswer, error) {
	if !isTerminalOperator(auth.ClaimsFrom(ctx)) {
		return apigen.OpenTerminal403(), nil
	}
	body, err := call.Body(maxBody)
	if err != nil {
		return refused(unreadable(err), problems[apigen.OpenTerminalAnswer]{400: apigen.OpenTerminal400})
	}
	view, fresh, err := d.Nodes.OpenTerminal(ctx, call.Node(), body, by(ctx))
	if err != nil {
		return refused(err, problems[apigen.OpenTerminalAnswer]{
			400: apigen.OpenTerminal400,
			404: apigen.OpenTerminal404,
			409: apigen.OpenTerminal409,
			503: apigen.OpenTerminal503,
		})
	}
	if fresh {
		return apigen.OpenTerminal201(view).With("Cache-Control", "no-store"), nil
	}
	return apigen.OpenTerminal200(view).With("Cache-Control", "no-store"), nil
}

func (d Deps) ListTerminals(ctx context.Context, call apigen.ListTerminalsCall) (apigen.ListTerminalsAnswer, error) {
	list, err := d.Nodes.ListTerminals(ctx, call.Node())
	if err != nil {
		return refused(err, problems[apigen.ListTerminalsAnswer]{404: apigen.ListTerminals404})
	}
	return apigen.ListTerminals200(list).With("Cache-Control", "no-store"), nil
}

// GetTerminal returns the terminal view on normal HTTP GET, or upgrades to a WebSocket carrying
// the interactive terminal stream (strictly requiring isTerminalOperator).
func (d Deps) GetTerminal(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("terminal")
	if isWebSocketRequest(r) {
		if !isTerminalOperator(auth.ClaimsFrom(r.Context())) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		d.Nodes.ServeTerminalWebSocket(w, r, id)
		return
	}
	view, err := d.Nodes.GetTerminal(id)
	if err != nil {
		var refusal *nodes.Refusal
		if errors.As(err, &refusal) {
			problem(w, status[refusal.Code], apigen.Problem{Code: refusal.Code, Message: refusal.Message})
			return
		}
		_ = d.failed(r, err)
		problem(w, http.StatusInternalServerError, apigen.Problem{Code: "internal", Message: "internal error"})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(view)
}

func (d Deps) CloseTerminal(ctx context.Context, call apigen.CloseTerminalCall) (apigen.CloseTerminalAnswer, error) {
	if !isTerminalOperator(auth.ClaimsFrom(ctx)) {
		return apigen.CloseTerminal403(), nil
	}
	if err := d.Nodes.CloseTerminal(call.Terminal(), by(ctx)); err != nil {
		return refused(err, problems[apigen.CloseTerminalAnswer]{404: apigen.CloseTerminal404})
	}
	return apigen.CloseTerminal204(), nil
}

// OpenAgentTerminal handles POST /nodes/api/agent/terminals/{terminal}, authenticating the node's
// docker agent via Nodes-Agent-Token and bridging the bidirectional binary frame stream.
func (d Deps) OpenAgentTerminal(w http.ResponseWriter, r *http.Request) {
	agent, err := d.dockerAgent(r.Context(), r.Header.Get("Nodes-Agent-Token"))
	if err != nil {
		var refusal *nodes.Refusal
		if errors.As(err, &refusal) {
			code := status[refusal.Code]
			p := apigen.Problem{Code: refusal.Code, Message: refusal.Message}
			if refusal.Code == nodes.ErrClockSkew.Code {
				now := d.Nodes.Now().UTC().Truncate(time.Second)
				p.ServerTime = &now
			}
			if code == http.StatusTooManyRequests {
				w.Header().Set("Retry-After", "5")
			}
			problem(w, code, p)
			return
		}
		_ = d.failed(r, err)
		problem(w, http.StatusInternalServerError, apigen.Problem{Code: "internal", Message: "internal error"})
		return
	}
	if !d.Nodes.ServeAgentTerminal(w, r, agent, r.PathValue("terminal")) {
		problem(w, http.StatusNotFound, apigen.Problem{Code: nodes.ErrUnknownTerminal.Code, Message: nodes.ErrUnknownTerminal.Message})
	}
}
