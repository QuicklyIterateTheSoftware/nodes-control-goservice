// Package mirror runs the mirror of a node for git, packages and images (qits-mirror-node-godaemon) when the control service wants that of the agent, and says how the mirror does,
// whoever runs it. docs/contract.md, "The mirror of a node", has the agreement with the runner of qits-system, which runs it else.
//
// There is one mirror at a time: it writes its volumes, and listens at addresses that containers have in their environment from their start. So a new one takes the place of the
// old one, which is only stopped until the new one serves. Which is which is in the names of the containers, so nothing is lost when this process ends in between:
//
//	<name>          the mirror
//	<name>-next     the one to come. It is made, and does not run
//	<name>-before   the one that was. It is stopped, and comes back when the new one does not serve
package mirror

import (
	"cmp"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/containers"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
)

const (
	lookEvery = 15 * time.Second
	lookSoon  = 2 * time.Second

	// idleWait is how long what runs may keep a mirror of which only the image is to change: the old one serves as well. changeWait is the same for other changes: the old one may
	// have a client or an address that is no longer good. The numbers are those of the runner (hold.go there, measured in qits-5199 and qits-5569).
	idleWait   = 2 * time.Hour
	changeWait = 10 * time.Minute
	// drainMax is how long no step begins after that, until what runs has ended.
	drainMax = 10 * time.Minute
	// holdMax is how long steps wait for a swap at most when nobody takes the wait back.
	holdMax = 5 * time.Minute

	// trialMax is how long a new mirror may take to serve. Each failure in a row doubles it, up to trialPause, which is also how long one that failed is not tried again.
	trialMax   = 90 * time.Second
	trialPause = time.Hour

	stopTimeout  = 10 * time.Second
	probeTimeout = 3 * time.Second
	pullAgain    = time.Minute
	helperOld    = 15 * time.Minute
)

// Host is what the loop needs of the process around it.
type Host interface {
	Log() *slog.Logger
	Now() time.Time
	StateDir() string
	Changed()
	Open(c *control.WantedContainer) (containers.Secrets, error)
}

// Options are for tests; the zero value is the real thing.
type Options struct {
	Docker *engine.Client
	// Tick is how often the loop looks at the clock, and Poll how often it asks while something takes a moment.
	Tick, Poll time.Duration
	// Ready asks the mirror whether a part of it is ready.
	Ready func(ctx context.Context, url string) bool
}

// New makes the loop for containers.Join.
func New(o Options) func(*containers.Process) containers.Mirrors {
	return func(p *containers.Process) containers.Mirrors { return newLoop(p, o) }
}

// Loop is the loop.
type Loop struct {
	o      Options
	host   Host
	log    *slog.Logger
	docker *engine.Client
	dir    string
	wake   chan struct{}

	mu     sync.Mutex // the next three
	wanted *control.WantedMirror
	node   string
	report *control.ReportedMirror

	// The rest is only Run's.
	nextLook time.Time
	notes    *notes
	told     told
	held     bool // there may be a volume that holds builds
	pulling  *pulling
	// since is when the wait for an idle moment began, zero for none; waits is what for.
	since time.Time
	// pending is the change that waits, and since when.
	pending struct {
		stamp string
		since time.Time
	}
	replacement *control.MirrorReplacement
	resetWaits  string
	said        string // the problem that was logged last
}

func newLoop(h Host, o Options) *Loop {
	if o.Docker == nil {
		o.Docker = &engine.Client{}
	}
	if o.Ready == nil {
		o.Ready = ready
	}
	o.Tick, o.Poll = cmp.Or(o.Tick, time.Second), cmp.Or(o.Poll, 100*time.Millisecond)
	return &Loop{o: o, host: h, log: h.Log(), docker: o.Docker, dir: filepath.Join(h.StateDir(), "mirror"), wake: make(chan struct{}, 1), held: true}
}

// Run is of containers.Mirrors.
func (l *Loop) Run(ctx context.Context) error {
	tick := time.NewTicker(l.o.Tick)
	defer tick.Stop()
	defer l.stopPull()
	l.nextLook = time.Time{}
	for {
		if !l.host.Now().Before(l.nextLook) {
			l.look(ctx)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-l.wake:
			l.nextLook = time.Time{}
		case <-tick.C:
		}
	}
}

// Take is of containers.Mirrors.
func (l *Loop) Take(list *control.WantedList) {
	l.mu.Lock()
	if l.node != list.Network.ID {
		l.report = nil
	}
	l.wanted, l.node = list.Mirror, list.Network.ID
	l.mu.Unlock()
	select {
	case l.wake <- struct{}{}:
	default:
	}
}

// Add is of containers.Mirrors.
func (l *Loop) Add(r *control.ContainersReport) {
	l.mu.Lock()
	defer l.mu.Unlock()
	r.Mirror = l.report
}

// asked is what is wanted now.
func (l *Loop) asked() (*control.WantedMirror, string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.wanted, l.node
}

// look is one pass: it brings the mirror a step nearer to what is wanted, and says how it is.
func (l *Loop) look(ctx context.Context) {
	w, node := l.asked()
	l.nextLook = l.host.Now().Add(lookEvery)
	if node == "" {
		return
	}
	err := l.load(node)
	if err == nil {
		err = l.work(ctx, w, node)
	}
	if ctx.Err() != nil {
		return
	}
	l.shows(l.sees(ctx, node, err))
	problem := ""
	if err != nil {
		problem = err.Error()
	}
	if problem != l.said {
		if l.said = problem; problem != "" {
			l.log.Warn("the mirror of the node", "problem", problem)
		}
	}
}

// shows puts a new report in the place of the last one.
func (l *Loop) shows(r *control.ReportedMirror) {
	l.mu.Lock()
	news := l.report == nil || !same(l.report, r)
	l.report = r
	l.mu.Unlock()
	if news {
		l.host.Changed()
	}
}

// ready asks the mirror whether a part is ready.
func ready(ctx context.Context, url string) bool {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return false
	}
	res, err := probes.Do(req)
	if err != nil {
		return false
	}
	defer res.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 1<<16))
	return res.StatusCode/100 == 2
}

var probes = &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// serves asks all parts at once.
func (l *Loop) serves(ctx context.Context, g gateways) (p control.MirrorParts) {
	if !g.main.IsValid() {
		return p
	}
	at := "http://" + netip.AddrPortFrom(g.main, port).String()
	var wg sync.WaitGroup
	for part, into := range map[string]*bool{"git": &p.Git, "artifacts": &p.Packages, "images": &p.Images} {
		wg.Go(func() { *into = l.o.Ready(ctx, at+"/ready/"+part) })
	}
	wg.Wait()
	return p
}

// how is what a mirror does for its readers. alive is what Docker's health check says, which asks no other service. serves is whether all its parts were ready once, and it is alive:
// the part for git is not ready while the event stream is broken, and goes on serving, which is no reason to stop a step or a build (README of the mirror, "Git mirrors").
type how struct{ alive, serves bool }

func (l *Loop) how(ctx context.Context, c *engine.Container, g gateways) how {
	if !runs(c) || strings.Contains(c.Status, "(unhealthy)") {
		return how{}
	}
	h := how{alive: strings.Contains(c.Status, "(healthy)"), serves: l.notes.Served == c.ID}
	if !h.serves && l.serves(ctx, g).All() {
		h.serves = l.hasServed(c.ID) == nil
	}
	h.alive = h.alive || h.serves
	return h
}

// hasServed notes that all parts of a mirror were ready.
func (l *Loop) hasServed(id string) error { return l.write(func(n *notes) { n.Served = id }) }

// sees is the mirror as it is now, for the report.
func (l *Loop) sees(ctx context.Context, node string, problem error) *control.ReportedMirror {
	o := objectsOf(node)
	r := &control.ReportedMirror{Manager: control.MirrorNobody, State: control.MirrorUnknown, Container: o.base, StatusVolume: o.told, Directory: directory,
		Replacement: l.replacement, ResetWaits: text(l.resetWaits)}
	if l.notes != nil {
		r.Resets = l.notes.Resets
		if f := l.notes.Failed; f != nil {
			r.Failed = &control.MirrorFailure{Image: f.Image, Until: f.Until.UTC(), Why: *text(f.Why)}
		}
	}
	defer func() {
		if problem != nil {
			r.Problem = text(problem.Error())
		}
	}()
	v, err := l.view(ctx, node, o)
	if err != nil {
		problem = cmp.Or(problem, err)
		return r
	}
	if v.main == nil {
		r.State = control.MirrorAbsent
		return r
	}
	switch {
	case mine(v.main):
		r.Manager, r.Client = control.MirrorAgent, text(v.main.Labels[labelClient])
	case ofTheRunner(v.main):
		r.Manager = control.MirrorRunner
	default:
		r.Manager = control.MirrorForeign
	}
	d, err := l.docker.Inspect(ctx, v.main.ID)
	if err != nil {
		problem = cmp.Or(problem, err)
		return r
	}
	r.Image, r.State = &d.Image, control.MirrorDown
	g, err := l.gateways(ctx, o)
	if err != nil {
		problem = cmp.Or(problem, err)
	}
	r.Addresses = g.addresses()
	if !d.State.Running {
		return r
	}
	started := d.State.StartedAt.UTC()
	r.StartedAt = &started
	switch r.Serves = l.serves(ctx, g); {
	case r.Serves.All():
		r.State = control.MirrorServes
	case r.Serves.Any():
		r.State = control.MirrorPartly
	case l.host.Now().Sub(started) < trialMax:
		r.State = control.MirrorStarting
	}
	return r
}

// text is one line of at most control.MaxMirrorText characters, nil for none.
func text(s string) *string {
	if s == "" {
		return nil
	}
	all := []rune(strings.Join(strings.Fields(s), " "))
	if len(all) > control.MaxMirrorText {
		all = append(all[:control.MaxMirrorText-1], '…')
	}
	s = string(all)
	return &s
}

// pulling is the pull of an image, beside the looks: the mirror that runs is looked after meanwhile.
type pulling struct {
	image  string
	cancel context.CancelFunc
	done   chan struct{}
	err    error // once done is closed
	ended  time.Time
}

func (l *Loop) stopPull() {
	if l.pulling != nil {
		l.pulling.cancel()
		<-l.pulling.done
		l.pulling = nil
	}
}

// here is whether an image is on this machine. When it is not, its pull begins, or goes on; one that failed is tried again a minute later.
func (l *Loop) here(ctx context.Context, image string, login *containers.Login) (bool, error) {
	if p := l.pulling; p != nil && p.image != image {
		l.stopPull()
	}
	p := l.pulling
	if p != nil {
		select {
		case <-p.done:
			if p.err != nil && l.host.Now().Sub(p.ended) < pullAgain {
				return false, p.err
			}
			l.pulling = nil
		default:
			return false, nil
		}
	}
	_, err := l.docker.Image(ctx, image)
	if err == nil || !engine.IsNotFound(err) {
		return err == nil, err
	}
	var with *engine.Login
	if login != nil {
		with = &engine.Login{Username: login.Username, Password: login.Password}
	}
	l.log.Info("the image of the mirror is pulled; the mirror that runs stays until it is here", "image", image)
	mine, cancel := context.WithCancel(ctx)
	p = &pulling{image: image, cancel: cancel, done: make(chan struct{})}
	l.pulling = p
	go func() {
		defer close(p.done)
		defer cancel()
		p.err = l.docker.Pull(mine, image, with, func(engine.Progress) {})
		p.ended = l.host.Now()
		select {
		case l.wake <- struct{}{}:
		default:
		}
	}()
	return false, nil
}

// waits lets time pass, and is false when the process ends.
func (l *Loop) waits(ctx context.Context) bool { return agent.Wait(ctx, l.o.Poll) }

// same is whether two reports say the same.
func same(a, b *control.ReportedMirror) bool { return reflect.DeepEqual(a, b) }
