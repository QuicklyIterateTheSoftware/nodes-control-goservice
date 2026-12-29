package containers

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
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
	// States in between may be left out, the last one never. The same state may come twice.
	Container func(Container)
	// Gone gets the id of a container that was given up and of which nothing is left, also when that was while there was no
	// connection. A container that only ended is not gone: it comes through Container, with its exit code. Optional.
	Gone func(id string)
	// Held answers the ids of the containers that this service believes to exist. It is asked after each connect, so that Gone
	// has one too that this stream never named, as after a restart of the service. Optional.
	Held func() []string
	// Node gets the free memory of each node after every connect, then of each one where it changed: after no-space, ask again
	// once Refusal.MayFit is true. Optional.
	Node func(Node)
	// Ready is called after each connect, once Container and Node had everything. Optional.
	Ready func()
	// Lost is called when the connection ends or cannot be made, with the reason: until the next Ready, use another way to
	// learn of changes. ErrNotSupported: nodes-control has no such stream yet. It is also called, with io.EOF, each time the
	// token expires or nodes-control is deployed; the stream is back a second later. Optional.
	Lost func(error)
	// Log defaults to slog.Default().
	Log *slog.Logger
}

// Follow tells every change of this service's containers as it happens until ctx ends, and connects again whenever the stream
// breaks. It returns nil after ctx ended, or at once an error for options that cannot work. No function of opts runs after it
// returned.
func Follow(ctx context.Context, opts FollowOptions) error {
	if opts.Container == nil || opts.HTTP == nil {
		return errors.New("containers: FollowOptions needs Container and HTTP")
	}
	if opts.Log == nil {
		opts.Log = slog.Default()
	}
	opts.Service = strings.TrimSuffix(opts.Service, "/")
	ctx, cancel := context.WithCancel(ctx)
	f := &follower{opts: opts, known: map[string]bool{}, stop: func() {}}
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

	mu    sync.Mutex      // held while a function of opts runs
	known map[string]bool // the containers that Gone was not called for
	stop  context.CancelFunc
}

func (f *follower) frame(m live.Message) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch m.Kind {
	case kindContainer:
		if m.Gone {
			f.gone(m.ID)
			return
		}
		var c Container
		if err := json.Unmarshal(m.Row, &c); err != nil || c.ID == "" {
			f.opts.Log.Error("a container on the live stream of nodes-control is not readable", "container", m.ID, "error", err)
			return
		}
		f.known[c.ID] = true
		f.opts.Container(c)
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

// gone needs mu.
func (f *follower) gone(id string) {
	delete(f.known, id)
	if f.opts.Gone != nil {
		f.opts.Gone(id)
	}
}

func (f *follower) ready(ctx context.Context, state live.State) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for id := range f.known {
		if !state.Has(kindContainer, id) { // it was there before this state was read
			f.gone(id)
		}
	}
	var unsure []string
	if f.opts.Held != nil && f.opts.Gone != nil {
		for _, id := range f.opts.Held() {
			if id != "" && !state.Has(kindContainer, id) { // it is gone, or was requested just now
				unsure = append(unsure, id)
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

// ask asks for the containers until each question was answered or the connection is lost.
func (f *follower) ask(ctx context.Context, ids []string) {
	for wait := missedFirst; ; wait = min(2*wait, missedLast) {
		var open []string
		for _, id := range ids {
			there, err := f.exists(ctx, id)
			f.mu.Lock()
			switch {
			case ctx.Err() != nil:
				f.mu.Unlock()
				return
			case err != nil:
				f.opts.Log.Warn("nobody knows whether a container is gone; it is asked again", "container", id, "error", err)
				open = append(open, id)
			case !there:
				f.gone(id)
			}
			f.mu.Unlock()
		}
		if ids = open; len(ids) == 0 {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

func (f *follower) exists(ctx context.Context, id string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, missedTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.opts.Service+"/nodes/api/containers/"+url.PathEscape(id), nil)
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
	case err == nil && res.StatusCode == http.StatusNotFound && json.Unmarshal(raw, &problem) == nil && problem.Code == "unknown-container":
		return false, nil // and no 404 of something else on the way
	}
	return false, errors.New("nodes-control answered " + res.Status)
}
