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
	"errors"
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
	// watchEvery is how often a mirror that is said to serve is asked whether it does, also in the middle of the work. staleAfter is how long its last answer counts.
	watchEvery = 5 * time.Second
	staleAfter = 20 * time.Second

	// idleWait is how long what runs may keep a mirror of which only the image is to change: the old one serves as well. changeWait is the same for other changes: the old one may
	// have a client or an address that is no longer good. The numbers are those of the runner (hold.go there, measured in qits-5199 and qits-5569).
	idleWait   = 2 * time.Hour
	changeWait = 10 * time.Minute
	// resetWait is the same for a reset: the mirror serves meanwhile, and no build or push of an image takes longer (ResetMax there).
	resetWait = time.Hour
	// drainMax is how long no step begins after that, until what runs has ended.
	drainMax = 10 * time.Minute
	// holdMax is how long steps wait for a swap at most when nobody takes the wait back.
	holdMax = 5 * time.Minute
	// refillHold is how far ahead the wait of the steps ends from the stop for a reset until the mirror is full again, and refillLeast when it is moved on. Nobody moves it on while the
	// machine is off or suspended, and after that the steps can be sooner than this process. So an hour of that has to fit in it, and the start of the machine. It is also how long the
	// steps wait at most when the agent never comes back, so it is not longer (docs/contract.md, section 23.3).
	refillHold  = 90 * time.Minute
	refillLeast = 75 * time.Minute
	// buildsHold and buildsLeast are the same for image builds: the runner believes no hold that ends later (HoldAhead there).
	buildsHold  = 15 * time.Minute
	buildsLeast = 12 * time.Minute

	// trialMax is how long a new mirror may take to serve. Each failure in a row doubles it, up to trialPause, which is also how long one that failed is not tried again.
	trialMax   = 90 * time.Second
	trialPause = time.Hour
	// endsMost is how often one may end by itself before it is given up. Docker has started it that often after less than a second beside its own runs.
	endsMost = 3
	// resetPause is how long a reset that failed is not tried again: each try stops the mirror. It doubles as well, up to trialPause.
	resetPause = time.Minute
	// stallMax is how long the mirror may bring no further repository after a reset, and fillMax how long all of it may take. 79 repositories took 88 s (qits-5511). The mirror itself
	// gives up a clone that stands still after 5 minutes and tries again after 30 s, so a second try is within stallMax.
	stallMax = 10 * time.Minute
	fillMax  = time.Hour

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
	// Ready asks the mirror whether a part of it is ready, and why not.
	Ready func(ctx context.Context, url string) (ok bool, why string)
	// Readers counts the connections to the mirror at an address.
	Readers func(at netip.Addr) int
	// Stale takes the place of staleAfter.
	Stale time.Duration
	// SrvRoot overrides /srv for mirror directories in tests.
	SrvRoot string
	// Fchown overrides unix.Fchown for mirror directories in tests.
	Fchown func(fd, uid, gid int) error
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

	mu     sync.Mutex // the next four
	wanted *control.WantedMirror
	node   string
	// report is only written by Run's goroutine, also in the middle of the work, so what it has is the newest. heard is when the mirror was last asked for it.
	report *control.ReportedMirror
	heard  time.Time

	// doubt tells of a report that has become too old.
	doubt *time.Timer

	// The rest is only Run's.
	dirsEnsured bool
	nextLook    time.Time
	notes    *notes
	told     told
	// routed is what leads workspaces, nil when this process has not written it or somebody else may have.
	routed *routes
	// g is where the mirror of this look listens, and env the environment of the container that was read last.
	g   gateways
	env struct {
		id     string
		values map[string]string
	}
	held bool // there may be a volume that holds builds
	// heldUntil is the end of a hold of this process.
	heldUntil time.Time
	// unready is why the mirror was not ready when it was last asked.
	unready string
	filling filling
	pulling *pulling
	// looksAt is the node of this look, at where its mirror listens, and watched when it was last asked.
	looksAt string
	at      gateways
	watched time.Time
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
	if o.Readers == nil {
		o.Readers = readers
	}
	o.Tick, o.Poll, o.Stale = cmp.Or(o.Tick, time.Second), cmp.Or(o.Poll, 100*time.Millisecond), cmp.Or(o.Stale, staleAfter)
	doubt := time.AfterFunc(o.Stale, h.Changed)
	doubt.Stop()
	return &Loop{doubt: doubt, o: o, host: h, log: h.Log(), docker: o.Docker, dir: filepath.Join(h.StateDir(), "mirror"), wake: make(chan struct{}, 1), held: true}
}

// Run is of containers.Mirrors.
func (l *Loop) Run(ctx context.Context) error {
	tick := time.NewTicker(l.o.Tick)
	defer tick.Stop()
	defer l.stopPull()
	defer l.doubt.Stop()
	l.nextLook = time.Time{}
	for {
		if !l.host.Now().Before(l.nextLook) {
			l.look(ctx)
		} else if l.watch(ctx) {
			l.nextLook = time.Time{}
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
	if r.Mirror != nil && r.Mirror.Serves.Any() && time.Since(l.heard) > l.o.Stale { // the loop waits for something, such as a Docker that does not answer
		old := *l.report
		old.State, old.Serves = control.MirrorUnknown, control.MirrorParts{}
		r.Mirror = &old
	}
}

// asked is what is wanted now.
func (l *Loop) asked() (*control.WantedMirror, string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.wanted, l.node
}

// overtaken is whether something else is wanted by now than what this look began with. Resets do not count: they never end a wait.
func (l *Loop) overtaken(w *control.WantedMirror) bool {
	now, node := l.asked()
	if node != l.looksAt || now == nil || w == nil {
		return node != l.looksAt || now != w
	}
	a, b := *now, *w
	a.Resets, b.Resets = control.MirrorResets{}, control.MirrorResets{}
	return !reflect.DeepEqual(a, b)
}

// look is one pass: it brings the mirror a step nearer to what is wanted, and says how it is.
func (l *Loop) look(ctx context.Context) {
	w, node := l.asked()
	l.nextLook = l.host.Now().Add(lookEvery)
	if node == "" {
		return
	}
	l.looksAt = node
	err := l.load(node)
	if l.last() == nil { // the work may take long
		l.shows(l.sees(ctx, node, err))
	}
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

func (l *Loop) last() *control.ReportedMirror {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.report
}

// shows puts a new report in the place of the last one. Only Run's goroutine calls it.
func (l *Loop) shows(r *control.ReportedMirror) {
	l.mu.Lock()
	news := l.node == l.looksAt && (l.report == nil || !same(l.report, r))
	if news {
		l.report = r
	}
	l.mu.Unlock()
	if news {
		l.host.Changed()
	}
}

// marks changes the last report in the middle of the work, which can take minutes. The end of the look sees everything anew.
func (l *Loop) marks(change func(r *control.ReportedMirror)) {
	was := l.last()
	if was == nil {
		return
	}
	r := *was
	r.Replacement, r.ResetWaits = l.replacement, text(l.resetWaits)
	change(&r)
	l.shows(&r)
}

// marksStop is right before a mirror is stopped: nobody is sent to it from here on.
func (l *Loop) marksStop() {
	l.marks(func(r *control.ReportedMirror) {
		r.State, r.Serves, r.StartedAt = control.MirrorDown, control.MirrorParts{}, nil
	})
}

// marksStart is right after another one was started.
func (l *Loop) marksStart(c *engine.Container) {
	now := l.host.Now().UTC()
	l.marks(func(r *control.ReportedMirror) {
		r.Manager, r.Client = holder(c)
		r.Image, r.State, r.Serves, r.StartedAt = &c.Image, control.MirrorStarting, control.MirrorParts{}, &now
	})
}

func holder(c *engine.Container) (manager string, client *string) {
	switch {
	case mine(c):
		return control.MirrorAgent, text(c.Labels[labelClient])
	case ofTheRunner(c):
		return control.MirrorRunner, nil
	}
	return control.MirrorForeign, nil
}

// watch asks a mirror that is said to serve whether it still does, now and then. It is true when the answer is another one.
func (l *Loop) watch(ctx context.Context) bool {
	r := l.last()
	if r == nil || !r.Serves.Any() || l.host.Now().Sub(l.watched) < watchEvery {
		return false
	}
	return l.serves(ctx, l.at) != r.Serves && ctx.Err() == nil
}

// ready asks the mirror whether a part is ready. When it is not, it says why in a line, such as "not ready: initial sync: 40 of 79 repositories held".
func ready(ctx context.Context, url string) (ok bool, why string) {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return false, err.Error()
	}
	res, err := probes.Do(req)
	if err != nil {
		return false, "it does not answer"
	}
	defer res.Body.Close()
	if res.StatusCode/100 == 2 {
		return true, ""
	}
	said, _ := io.ReadAll(io.LimitReader(res.Body, 512))
	return false, cmp.Or(strings.TrimPrefix(strings.TrimSpace(string(said)), "not ready: "), res.Status)
}

var probes = &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// serves asks all parts at once, and has the report say it. The mirror that is asked is the one of the report.
func (l *Loop) serves(ctx context.Context, g gateways) control.MirrorParts {
	p := l.asks(ctx, g)
	if ctx.Err() == nil {
		l.marks(func(r *control.ReportedMirror) { r.Serves, r.State = p, l.state(p, r.StartedAt) })
	}
	return p
}

func (l *Loop) state(p control.MirrorParts, started *time.Time) string {
	switch {
	case p.All():
		return control.MirrorServes
	case p.Any():
		return control.MirrorPartly
	case started != nil && l.host.Now().Sub(*started) < trialMax:
		return control.MirrorStarting
	}
	return control.MirrorDown
}

func (l *Loop) asks(ctx context.Context, g gateways) (p control.MirrorParts) {
	if !g.main.IsValid() {
		return p
	}
	l.at, l.watched = g, l.host.Now()
	began := time.Now()
	defer func() {
		if ctx.Err() != nil {
			return
		}
		l.mu.Lock()
		doubted := l.report != nil && l.report.Serves.Any() && time.Since(l.heard) > l.o.Stale
		l.heard = began
		l.mu.Unlock()
		l.doubt.Stop()
		if p.Any() {
			l.doubt.Reset(l.o.Stale + time.Millisecond)
		}
		if doubted {
			l.host.Changed()
		}
	}()
	at := "http://" + netip.AddrPortFrom(g.main, port).String()
	var wg sync.WaitGroup
	all := []struct {
		path, name string
		ready      *bool
		why        string
	}{{"git", "git", &p.Git, ""}, {"artifacts", "packages", &p.Packages, ""}, {"images", "images", &p.Images, ""}}
	for i := range all {
		wg.Go(func() { *all[i].ready, all[i].why = l.o.Ready(ctx, at+"/ready/"+all[i].path) })
	}
	wg.Wait()
	var not []string
	for _, one := range all {
		if !*one.ready {
			not = append(not, one.name+": "+one.why)
		}
	}
	l.unready = strings.Join(not, "; ")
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
	r.Manager, r.Client = holder(v.main)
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
	r.Serves = l.asks(ctx, g)
	r.State = l.state(r.Serves, r.StartedAt)
	if l.notes != nil && l.notes.Short != "" { // a reset has ended without the mirror
		if r.Serves.All() {
			_ = l.write(func(n *notes) { n.Short = "" }) // else at the next look
		} else {
			problem = cmp.Or(problem, errors.New(l.notes.Short+": "+l.unready))
		}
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

// waits lets time pass in the middle of the work, and is false when the process ends.
func (l *Loop) waits(ctx context.Context) bool {
	l.watch(ctx)
	return agent.Wait(ctx, l.o.Poll)
}

// same is whether two reports say the same.
func same(a, b *control.ReportedMirror) bool { return reflect.DeepEqual(a, b) }
