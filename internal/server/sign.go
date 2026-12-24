package server

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"time"
)

const signatureHeader = "Answer-Signature"

// signing puts signed around each route.
type signing struct {
	Mux
	d Deps
}

func (s signing) Handle(pattern string, h http.Handler) { s.Mux.Handle(pattern, s.d.signed(h)) }

// signed signs the peer list that answers a join, together with the very request: the public ingress ends the TLS, and
// could give a new machine a list of its own. A refusal is not signed.
func (d Deps) signed(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
		if err != nil {
			asked = nil // no JSON: a 400
		}
		r.Body = io.NopCloser(bytes.NewReader(asked))
		answer := &held{header: w.Header(), status: http.StatusOK}
		next.ServeHTTP(answer, r)
		if answer.status == http.StatusOK {
			ctx, stop := context.WithTimeout(context.WithoutCancel(r.Context()), 2*time.Second)
			defer stop()
			signature, err := d.Nodes.SignJoin(ctx, asked, answer.body.Bytes())
			if err != nil { // the machine makes the same join again
				d.Log.WarnContext(ctx, "the answer to a join cannot be signed", "error", err)
				clear(w.Header())
				problem(w, http.StatusServiceUnavailable, unavailable)
				return
			}
			w.Header().Set(signatureHeader, signature)
		}
		w.WriteHeader(answer.status)
		_, _ = w.Write(answer.body.Bytes())
	})
}

// held keeps an answer until it can be signed.
type held struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (h *held) Header() http.Header         { return h.header }
func (h *held) WriteHeader(status int)      { h.status = status }
func (h *held) Write(b []byte) (int, error) { return h.body.Write(b) }
