package containers

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/live"
)

// ErrNotSupported is the reason Follow gives Lost while nodes-control is older than its live stream. It is asked again each
// minute.
var ErrNotSupported = live.ErrNotSupported

const (
	kindContainer = "container"
	kindNode      = "node"
	kindService   = "service"

	// The wait before a container is asked for again doubles from the first to the last.
	missedFirst = time.Second
	missedLast  = 30 * time.Second
	// missedTimeout bounds one such question.
	missedTimeout = 10 * time.Second
)

// FollowOptions configure Follow. No two of the functions run at once. They hold the stream up while they run: hand long work
// to a goroutine.
type FollowOptions struct {
	// Service is the address of nodes-control, without a path.
	Service string
	// HTTP calls it with the bearer of this service: httpx.NewClient(tokens).
	HTTP *http.Client
	// Container gets a container as it is now: each one of this service after every connect, then each one that changed.
	// States in between may be left out, the last one never. The same state may come twice. It or SwarmService is needed.
	Container func(Container)
	// Gone gets the id of a container that was given up and of which nothing is left, also when that was while there was no
	// connection. A container that only ended is not gone: it comes through Container, with its exit code. Optional.
	Gone func(id string)
	// Held answers the ids of the containers that this service believes to exist. It is asked after each connect, so that Gone
	// has one too that this stream never named, as after a restart of the service. Optional.
	Held func() []string
	// SwarmService, SwarmServiceGone and HeldSwarmServices are for the swarm services of this service what Container, Gone and
	// Held are for its containers. A nodes-control from before nodes-73 says nothing of them, without an error: ask as before for
	// each one that did not come through SwarmService since the last connect. The answer to a request comes through it too.
	SwarmService      func(SwarmService)
	SwarmServiceGone  func(id string)
	HeldSwarmServices func() []string
	// Node gets the free memory of each node after every connect, then of each one where it changed: after no-space, ask again
	// once Refusal.MayFit is true. Optional.
	Node func(Node)
	// Ready is called after each connect, once Container, SwarmService and Node had everything. Optional.
	Ready func()
	// Lost is called when the connection ends or cannot be made, with the reason: until the next Ready, use another way to
	// learn of changes. ErrNotSupported: nodes-control has no such stream yet. It is also called, with io.EOF, each time the
	// token expires or nodes-control is deployed; the stream is back a second later. Optional.
	Lost func(error)
	// Log defaults to slog.Default().
	Log *slog.Logger
}

// Follow tells every change of this service's containers and swarm services as it happens until ctx ends, and connects again whenever the stream
// breaks. It returns nil after ctx ended, or at once an error for options that cannot work. No function of opts runs after it
// returned.
func Follow(ctx context.Context, opts FollowOptions) error {
	if opts.Container == nil && opts.SwarmService == nil || opts.HTTP == nil {
		return errors.New("containers: FollowOptions needs HTTP, and Container or SwarmService")
	}
	if opts.Log == nil {
		opts.Log = slog.Default()
	}
	opts.Service = strings.TrimSuffix(opts.Service, "/")
	ctx, cancel := context.WithCancel(ctx)
	f := &follower{opts: opts, stop: func() {}, rows: []*rows{
		{kind: kindContainer, path: "/nodes/api/containers/", unknown: "unknown-container", known: map[string]bool{}, gone: opts.Gone, held: opts.Held},
		{kind: kindService, path: "/nodes/api/services/", unknown: "unknown-service", known: map[string]bool{}, gone: opts.SwarmServiceGone, held: opts.HeldSwarmServices},
	}}
	defer f.questions.Wait()
	defer cancel()
	return live.Listen(ctx, live.ListenOptions{
		URL: opts.Service + "/nodes/api/live", HTTP: opts.HTTP, Log: opts.Log,
		Frame: f.frame,
		Ready: func(s live.State) { f.ready(ctx, s) },
		Lost:  f.lost,
	})
}

type follower struct {
	opts      FollowOptions
	questions sync.WaitGroup

	mu   sync.Mutex // held while a function of opts runs
	rows []*rows
	stop context.CancelFunc
}

// rows are the containers, or the swarm services.
type rows struct {
	kind, path string
	unknown    string          // the code of the 404 for one that is gone
	known      map[string]bool // those that gone was not called for
	gone       func(id string) // can be nil, as held
	held       func() []string
}

// named is one of them.
type named struct {
	of *rows
	id string
}

// row reads a row of one of the kinds into v and hands it on, or its end. f.mu is held.
func row[T any](f *follower, r *rows, m live.Message, id func(T) string, tell func(T)) {
	if m.Gone {
		r.end(m.ID)
		return
	}
	var v T
	if err := json.Unmarshal(m.Row, &v); err != nil || id(v) == "" {
		f.opts.Log.Error("a row on the live stream of nodes-control is not readable", "kind", m.Kind, "id", m.ID, "error", err)
		return
	}
	r.known[id(v)] = true
	if tell != nil {
		tell(v)
	}
}

func (f *follower) frame(m live.Message) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch m.Kind {
	case kindContainer:
		row(f, f.rows[0], m, func(c Container) string { return c.ID }, f.opts.Container)
	case kindService:
		row(f, f.rows[1], m, func(s SwarmService) string { return s.ID }, f.opts.SwarmService)
	case kindNode:
		var n Node
		if f.opts.Node == nil || m.Gone {
			return
		}
		if err := json.Unmarshal(m.Row, &n); err != nil || n.ID == "" {
			f.opts.Log.Error("a node on the live stream of nodes-control is not readable", "node", m.ID, "error", err)
			return
		}
		f.opts.Node(n)
	}
}

// end needs the mu of the follower.
func (r *rows) end(id string) {
	delete(r.known, id)
	if r.gone != nil {
		r.gone(id)
	}
}

func (f *follower) ready(ctx context.Context, state live.State) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var unsure []named
	for _, r := range f.rows {
		for id := range r.known {
			if state.Has(r.kind, id) {
				continue
			}
			if r.kind == kindService { // it is gone, or this is a nodes-control from before nodes-73, which came back
				unsure = append(unsure, named{r, id})
				continue
			}
			r.end(id) // it was there before this state was read
		}
		if r.held == nil || r.gone == nil {
			continue
		}
		for _, id := range r.held() {
			if id != "" && !state.Has(r.kind, id) && !slices.Contains(unsure, named{r, id}) { // it is gone, or was requested just now
				unsure = append(unsure, named{r, id})
			}
		}
	}
	if f.opts.Ready != nil {
		f.opts.Ready()
	}
	if len(unsure) > 0 {
		ctx, stop := context.WithCancel(ctx)
		f.stop = stop
		f.questions.Go(func() { f.ask(ctx, unsure) })
	}
}

func (f *follower) lost(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stop() // the next ready finds what is still missing
	f.stop = func() {}
	if f.opts.Lost != nil {
		f.opts.Lost(err)
	}
}

// ask asks for them until each question was answered or the connection is lost.
func (f *follower) ask(ctx context.Context, all []named) {
	for wait := missedFirst; ; wait = min(2*wait, missedLast) {
		var open []named
		for _, one := range all {
			there, err := f.exists(ctx, one)
			f.mu.Lock()
			switch {
			case ctx.Err() != nil:
				f.mu.Unlock()
				return
			case err != nil:
				f.opts.Log.Warn("nobody knows whether it is gone; it is asked again", "kind", one.of.kind, "id", one.id, "error", err)
				open = append(open, one)
			case !there:
				one.of.end(one.id)
			}
			f.mu.Unlock()
		}
		if all = open; len(all) == 0 {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

func (f *follower) exists(ctx context.Context, one named) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, missedTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.opts.Service+one.of.path+url.PathEscape(one.id), nil)
	if err != nil {
		return false, err
	}
	res, err := f.opts.HTTP.Do(req)
	if err != nil {
		return false, err
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	var problem struct{ Code string }
	switch {
	case res.StatusCode == http.StatusOK:
		return true, nil
	case err == nil && res.StatusCode == http.StatusNotFound && json.Unmarshal(raw, &problem) == nil && problem.Code == one.of.unknown:
		return false, nil // and no 404 of something else on the way
	}
	return false, errors.New("nodes-control answered " + res.Status)
}
