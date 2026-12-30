package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/nodes"
)

func (d Deps) ListCleanups(ctx context.Context, _ apigen.ListCleanupsCall) (none apigen.ListCleanupsAnswer, _ error) {
	overview, err := d.Nodes.Cleanups(ctx)
	if err != nil {
		return none, err
	}
	return apigen.ListCleanups200(overview), nil
}

func (d Deps) GetNodeCleanup(ctx context.Context, call apigen.GetNodeCleanupCall) (apigen.GetNodeCleanupAnswer, error) {
	node, err := d.Nodes.Cleanup(ctx, call.Node())
	if err != nil {
		return refused(err, problems[apigen.GetNodeCleanupAnswer]{404: apigen.GetNodeCleanup404})
	}
	return apigen.GetNodeCleanup200(node), nil
}

func (d Deps) ListCleanupRuns(ctx context.Context, call apigen.ListCleanupRunsCall) (apigen.ListCleanupRunsAnswer, error) {
	runs, err := d.Nodes.CleanupRuns(ctx, call.Node())
	if err != nil {
		return refused(err, problems[apigen.ListCleanupRunsAnswer]{404: apigen.ListCleanupRuns404})
	}
	return apigen.ListCleanupRuns200(runs), nil
}

func (d Deps) RunCleanup(ctx context.Context, call apigen.RunCleanupCall) (apigen.RunCleanupAnswer, error) {
	body, err := call.Body(maxBody)
	var run apigen.CleanupRunDetails
	if err != nil {
		err = unreadable(err)
	} else {
		if body == nil {
			body = &apigen.CleanupRunRequest{} // a dry run
		}
		run, err = d.Nodes.RunCleanup(ctx, call.Node(), *body, by(ctx))
	}
	if err != nil {
		return refused(err, problems[apigen.RunCleanupAnswer]{400: apigen.RunCleanup400, 404: apigen.RunCleanup404, 409: apigen.RunCleanup409, 503: apigen.RunCleanup503})
	}
	return apigen.RunCleanup200(run), nil
}

// plainRun refuses what the door of a clean-up would not notice: a field that it does not know, and an empty unusedFor. Both would mean the hour of the default, and what goes then is gone.
// Everything else that is wrong is for the door.
func plainRun(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
		if err != nil {
			raw = []byte("?") // no JSON: a 400
		}
		r.Body = io.NopCloser(bytes.NewReader(raw))
		var fields map[string]json.RawMessage
		if json.Unmarshal(raw, &fields) == nil {
			for name, value := range fields {
				switch {
				case name != "dryRun" && name != "unusedFor":
					err = nodes.Invalid("%.40q is no field of this operation: it takes dryRun and unusedFor", name)
				case name == "unusedFor" && string(value) == `""`:
					err = nodes.Invalid("unusedFor is empty: give a duration from 10 minutes to 30 days, or leave it out for 1h")
				default:
					continue
				}
				answer, _ := refused(err, problems[apigen.Problem]{400: func(p apigen.Problem) apigen.Problem { return p }})
				problem(w, http.StatusBadRequest, answer)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}
