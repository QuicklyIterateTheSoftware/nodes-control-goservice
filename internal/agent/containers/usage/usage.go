// Package usage measures what every container of the machine uses, whoever made it: memory, processor and disk (nodes-146).
//
// It reads the cgroup v2 files of each running container every 5 s, which asks Docker nothing. Docker is asked for the list once a minute, and for one
// container when it says that this one started or ended. A report leaves once a minute, and at once when a container has ended: its cgroup goes with it,
// so the last reading is all that is left, up to 5 s old. While
// somebody looks at the figures, each reading is sent, marked as live (nodes-153): that changes nothing of the reports of each minute. What cannot be read is nil and never 0.
//
// The figures are those of qits-system's sampler (memory.current, memory.peak, memory.stat anon and file, memory.events), so that the two can be compared.
package usage

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/containers"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/statefile"
	"qits.wohlben.eu/qits-integrations-golib/cgroupmem"
)

const (
	readEvery   = 5 * time.Second
	lookEvery   = time.Minute
	reportEvery = time.Minute
	seriesEvery = 15 * time.Second
	// endedFor is how long after its end a container that was killed for memory is still told of when this process has not seen it run.
	endedFor = 24 * time.Hour
	// maxClosing bounds the closing records that wait while the control service is away. The oldest go first.
	maxClosing = 1000
	// maxSeriesPoints bounds buffered 5 s points per managed container while the control service is away.
	maxSeriesPoints = 500
)

const (
	labelContainer   = "qits.nodes.id"
	labelConsumer    = "qits.nodes.consumer"
	labelApplication = "qits.platform.deployments.app-name"
)

// Host is what the loop needs of the process.
type Host interface {
	Log() *slog.Logger
	Now() time.Time
	StateDir() string
}

// Options are for tests; the zero value is this machine.
type Options struct {
	Docker *engine.Client
	// Cgroup, Proc and Sys are where Linux has its files.
	Cgroup, Proc, Sys string
	Read              time.Duration
	Sleep             func(ctx context.Context, d time.Duration) bool
}

// New makes the loop for containers.Join.
func New(o Options) func(*containers.Process) containers.Usage {
	return func(p *containers.Process) containers.Usage { return newLoop(p, o) }
}

// Loop measures.
type Loop struct {
	o       Options
	host    Host
	log     *slog.Logger
	docker  *engine.Client
	changed chan string   // the ids of containers that started or ended
	due     chan struct{} // there is something to send
	disk    bool          // the kernel counts the disk use of a container
	said    map[string]bool

	mu             sync.Mutex
	known          map[string]*container
	closing        []control.ContainerUsage
	closingSeries  []control.ContainerUsageSeries
	past           map[string]past // of all containers here that have ended once, which a restart of this process must not lose
	reported       time.Time
	seriesReported time.Time
	watched        time.Time // until when each reading is sent
}

// past is what ended runs of a container leave: the kernel's counters begin anew when the same container starts again.
type past struct {
	counters
	// Ended is the last end that was dealt with, so that no kill counts twice.
	Ended time.Time `json:"ended,omitzero"`
}

type container struct {
	is                        control.ContainerUsage // who it is
	dir                       string
	last                      reading
	highestAnon, highestInUse *int64
	pendingAnon, pendingInUse *int64 // of a report that is under way
	series                    []control.ContainerUsagePoint
	pendingSeries             []control.ContainerUsagePoint
	cores                     *int
	nodeMemoryBytes           *int64
}

func newLoop(h Host, o Options) *Loop {
	if o.Docker == nil {
		o.Docker = &engine.Client{}
	}
	if o.Sleep == nil {
		o.Sleep = agent.Wait
	}
	o.Cgroup, o.Proc, o.Sys = cmp.Or(o.Cgroup, "/sys/fs/cgroup"), cmp.Or(o.Proc, "/proc"), cmp.Or(o.Sys, "/sys")
	o.Read = cmp.Or(o.Read, readEvery)
	l := &Loop{o: o, host: h, log: h.Log(), docker: o.Docker, changed: make(chan string, 256), due: make(chan struct{}, 1), said: map[string]bool{},
		known: map[string]*container{}, past: map[string]past{}}
	if raw, err := statefile.Read(l.file(), 1<<20); err == nil {
		_ = json.Unmarshal(raw, &l.past)
	}
	if l.past == nil {
		l.past = map[string]past{}
	}
	return l
}

func (l *Loop) file() string { return filepath.Join(l.host.StateDir(), "usage.state") }

// Run measures until ctx ends.
func (l *Loop) Run(ctx context.Context) error {
	if !cgroup2(l.o.Cgroup) {
		l.log.Error("this machine has no cgroup v2: what its containers use is not measured", "root", l.o.Cgroup)
		<-ctx.Done()
		return nil
	}
	var wg sync.WaitGroup
	defer wg.Wait()
	wg.Go(func() { l.follow(ctx) })
	tick := time.NewTicker(l.o.Read)
	defer tick.Stop()
	var looked time.Time
	placed := false
	for {
		if now := l.host.Now(); looked.IsZero() || now.Sub(looked) >= lookEvery || now.Before(looked) {
			if !placed { // until Docker has answered, no disk use is known
				placed = l.place(ctx)
			}
			l.look(ctx)
			looked = now
		}
		l.read(ctx)
		select {
		case <-ctx.Done():
			return nil
		case id := <-l.changed:
			l.inspect(ctx, id)
		case <-tick.C:
		}
	}
}

// place finds out whether the kernel counts what containers read and write where Docker has them.
func (l *Loop) place(ctx context.Context) bool {
	info, err := l.docker.Info(ctx)
	if err != nil {
		return false
	}
	counts := countsDisk(cmp.Or(info.DockerRootDir, "/var/lib/docker"))
	if !counts {
		l.log.Info("the disk use of containers is not known on this machine: its file system does it outside of them")
	}
	l.mu.Lock()
	l.disk = counts
	l.mu.Unlock()
	return true
}

func cgroup2(root string) bool {
	_, err := os.Stat(filepath.Join(root, "cgroup.controllers"))
	return err == nil
}

// follow hears of containers that start and end, so that a short one between two looks is measured too.
func (l *Loop) follow(ctx context.Context) {
	for ctx.Err() == nil {
		stream, err := l.docker.Events(ctx, engine.EventFilter{Types: []string{"container"}, Actions: []string{"start", "die"}})
		for err == nil {
			var e engine.Event
			if e, err = stream.Next(); err == nil {
				select {
				case l.changed <- e.ID:
				default: // the next look finds it
				}
			}
		}
		if stream != nil {
			stream.Close()
		}
		if !l.o.Sleep(ctx, time.Second) {
			return
		}
	}
}

func (l *Loop) once(key, message string, args ...any) {
	if !l.said[key] {
		l.said[key] = true
		l.log.Warn(message, args...)
	}
}

// look compares what is known with Docker's list.
func (l *Loop) look(ctx context.Context) {
	all, err := l.docker.Containers(ctx)
	if err != nil {
		return // the files are read all the same
	}
	listed := map[string]bool{}
	for _, c := range all {
		listed[c.ID] = true
		l.mu.Lock()
		k := l.known[c.ID]
		_, dealt := l.past[c.ID]
		missing := k != nil && k.dir == ""
		l.mu.Unlock()
		runs := c.State == engine.StateRunning || c.State == engine.StatePaused
		if runs && k == nil || missing || !runs && (k != nil || !dealt) {
			l.inspect(ctx, c.ID)
		}
		if missing {
			l.unread(c)
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for id, k := range l.known {
		if !listed[id] { // removed before anybody could ask how it ended
			l.end(k, l.host.Now().UTC(), nil, false)
		}
	}
	before := len(l.past)
	maps.DeleteFunc(l.past, func(id string, _ past) bool { return !listed[id] })
	if len(l.past) != before {
		l.save()
	}
}

// unread says once that a container is not measured, when a look has not found its cgroup twice.
func (l *Loop) unread(c engine.Container) {
	l.mu.Lock()
	k := l.known[c.ID]
	missing := k != nil && k.dir == ""
	l.mu.Unlock()
	if missing {
		l.once("cgroup", "a container has no cgroup that can be read; it is not measured", "container", strings.Join(c.Names, " "))
	}
}

// inspect asks Docker about one container that started or ended.
func (l *Loop) inspect(ctx context.Context, id string) {
	d, err := l.docker.Inspect(ctx, id)
	l.mu.Lock()
	defer l.mu.Unlock()
	k := l.known[id]
	if err != nil {
		var refusal *engine.Error
		if k != nil && errors.As(err, &refusal) && refusal.Status == 404 {
			l.end(k, l.host.Now().UTC(), nil, false)
		}
		return
	}
	s, now := d.State, l.host.Now().UTC()
	runs := s.Running && !s.Restarting
	if k != nil && (!runs || !k.is.StartedAt.Equal(s.StartedAt)) {
		var code *int
		if !runs {
			code = &s.ExitCode
		}
		ended := s.FinishedAt
		if ended.IsZero() || ended.After(now) {
			ended = now
		}
		l.end(k, ended, code, s.OOMKilled && !runs)
		if k = nil; !runs {
			return
		}
	}
	switch {
	case runs && k == nil:
		k = &container{is: identity(d)}
		l.known[id] = k
	case !runs && !l.past[id].Ended.Equal(s.FinishedAt) || !runs && s.FinishedAt.IsZero():
		// It ended while this process did not run. Only a kill is known of it then.
		p := l.past[id]
		p.Ended = s.FinishedAt
		if s.OOMKilled && now.Sub(s.FinishedAt) < endedFor {
			p.Kills++
			c := identity(d)
			c.At, c.EndedAt, c.ExitCode = s.FinishedAt, &s.FinishedAt, &s.ExitCode
			c.Memory.Kills, c.Memory.LimitHits, c.Memory.OutEvents = p.Kills, p.LimitHits, p.Out
			l.close(c)
		}
		l.past[id] = p
		l.save()
	}
	if runs && k.dir == "" {
		k.dir = cgroupmem.Locate(l.o.Cgroup, id, "")
	}
}

// end makes the closing record of a container that ran.
func (l *Loop) end(k *container, at time.Time, code *int, killed bool) {
	delete(l.known, k.is.ID)
	defer l.save()
	p := l.past[k.is.ID]
	p.Ended = at
	defer func() { l.past[k.is.ID] = p }()
	if k.is.Container != nil {
		m := l.machine(at)
		pts := slices.Clone(k.series)
		k.series = nil
		if !k.last.at.IsZero() && (len(pts) == 0 || !pts[len(pts)-1].At.Equal(at)) {
			pts = append(pts, usagePoint(at, k.last, m))
		}
		ended := at
		l.closeSeries(control.ContainerUsageSeries{
			Container:       *k.is.Container,
			Consumer:        k.is.Consumer,
			StartedAt:       k.is.StartedAt,
			EndedAt:         &ended,
			Cores:           cmp.Or(m.Cores, k.cores),
			NodeMemoryBytes: cmp.Or(m.MemoryBytes, k.nodeMemoryBytes),
			DiskMeasured:    l.disk,
			Points:          pts,
		})
	}
	if k.last.at.IsZero() && !killed {
		return // too short for one reading: nothing is known of it
	}
	if killed && k.last.events.Kills < 1 {
		k.last.events.Kills = 1 // its cgroup went with it before the kill could be read
	}
	c := l.usageOf(k)
	c.EndedAt, c.ExitCode = &at, code
	if c.At.IsZero() {
		c.At = at
	}
	l.close(c)
	p.counters = p.plus(k.last.events)
}

func (l *Loop) close(c control.ContainerUsage) {
	l.closing = append(l.closing, c)
	if over := len(l.closing) - maxClosing; over > 0 {
		l.closing = slices.Delete(l.closing, 0, over)
	}
	l.wake()
}

func (l *Loop) closeSeries(s control.ContainerUsageSeries) {
	l.closingSeries = append(l.closingSeries, s)
	if over := len(l.closingSeries) - maxClosing; over > 0 {
		l.closingSeries = slices.Delete(l.closingSeries, 0, over)
	}
	l.wake()
}

func usagePoint(at time.Time, r reading, m *control.MachineUsage) control.ContainerUsagePoint {
	p := control.ContainerUsagePoint{
		At:           at,
		CPUMs:        r.cpuMs,
		MemoryBytes:  r.inUse,
		WaitCPUMs:    r.waitCpuMs,
		WaitDiskMs:   r.waitDiskMs,
		WaitMemoryMs: r.waitMemoryMs,
	}
	if r.disk != nil {
		rb, wb := r.disk.ReadBytes, r.disk.WriteBytes
		p.ReadBytes, p.WriteBytes = &rb, &wb
	}
	if m != nil {
		p.NodeCPUMs = m.CPUMs
		p.NodeMemoryBytes = m.UsedBytes
		p.NodeReadBytes = m.ReadBytes
		p.NodeWriteBytes = m.WriteBytes
		p.NodeWaitCPUMs = m.WaitCPUMs
		p.NodeWaitDiskMs = m.WaitDiskMs
		p.NodeWaitMemoryMs = m.WaitMemoryMs
	}
	return p
}

func (l *Loop) save() {
	raw, err := json.Marshal(l.past)
	if err == nil {
		err = statefile.Write(l.file(), raw)
	}
	if err != nil {
		l.once("save", "the counters of restarted containers cannot be saved", "error", err)
	}
}

func (l *Loop) wake() {
	select {
	case l.due <- struct{}{}:
	default:
	}
}

// read reads the files of all running containers.
func (l *Loop) read(ctx context.Context) {
	at := l.host.Now().UTC()
	l.mu.Lock()
	m := l.machine(at)
	var gone []string
	hasSeries := false
	for id, k := range l.known {
		if k.dir == "" {
			continue
		}
		r, ok := readCgroup(k.dir, l.o.Sys, l.disk)
		if !ok {
			k.dir = ""
			gone = append(gone, id)
			continue
		}
		r.at = at
		k.last, k.highestAnon, k.highestInUse = r, higher(k.highestAnon, r.anon), higher(k.highestInUse, r.inUse)
		if k.is.Container != nil {
			k.cores, k.nodeMemoryBytes = m.Cores, m.MemoryBytes
			k.series = append(k.series, usagePoint(at, r, m))
			if over := len(k.series) - maxSeriesPoints; over > 0 {
				k.series = slices.Delete(k.series, 0, over)
			}
			hasSeries = true
		}
	}
	if at.Sub(l.reported) >= reportEvery || at.Before(l.reported) || at.Before(l.watched) ||
		hasSeries && (at.Sub(l.seriesReported) >= seriesEvery || at.Before(l.seriesReported)) {
		l.wake()
	}
	l.mu.Unlock()
	for _, id := range gone {
		l.inspect(ctx, id)
	}
}

func higher(a, b *int64) *int64 {
	if a == nil || b != nil && *b > *a {
		return b
	}
	return a
}

// Watch has each reading sent until then.
func (l *Loop) Watch(until time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.host.Now()
	fresh := !now.Before(l.watched) && now.Before(until)
	if l.watched = until; fresh {
		l.wake() // whoever just came does not wait for the next reading
	}
}

// Due tells when there is something to send.
func (l *Loop) Due() <-chan struct{} { return l.due }

// Report is what to send now, nil when that is nothing: once a minute all containers, and in between closing records, or all while somebody looks. arrived has to be called with
// whether it did: what did not is in the next one.
func (l *Loop) Report() (u *control.ContainersUsage, arrived func(bool)) {
	now := l.host.Now().UTC()
	l.mu.Lock()
	defer l.mu.Unlock()
	u = &control.ContainersUsage{Containers: slices.Clone(l.closing), Series: slices.Clone(l.closingSeries)}
	closing, closingSeries := len(l.closing), len(l.closingSeries)
	l.closing, l.closingSeries = nil, nil
	all := now.Sub(l.reported) >= reportEvery || now.Before(l.reported)
	var sent, seriesSent []*container
	if all {
		u.Node = l.machine(now)
		for _, id := range slices.Sorted(maps.Keys(l.known)) {
			if k := l.known[id]; !k.last.at.IsZero() {
				u.Containers = append(u.Containers, l.usageOf(k))
				k.pendingAnon, k.pendingInUse, k.highestAnon, k.highestInUse = k.highestAnon, k.highestInUse, nil, nil
				sent = append(sent, k)
			}
		}
		l.reported = now // a failure waits for the next minute as well
	}
	seriesDue := all || closing > 0 || closingSeries > 0 || now.Sub(l.seriesReported) >= seriesEvery || now.Before(l.seriesReported)
	if seriesDue {
		for _, id := range slices.Sorted(maps.Keys(l.known)) {
			if k := l.known[id]; k.is.Container != nil && len(k.series) > 0 {
				u.Series = append(u.Series, control.ContainerUsageSeries{
					Container:       *k.is.Container,
					Consumer:        k.is.Consumer,
					StartedAt:       k.is.StartedAt,
					Cores:           k.cores,
					NodeMemoryBytes: k.nodeMemoryBytes,
					DiskMeasured:    l.disk,
					Points:          k.series,
				})
				k.pendingSeries, k.series = k.series, nil
				seriesSent = append(seriesSent, k)
			}
		}
		if len(u.Series) > 0 {
			l.seriesReported = now
		}
	}
	watched := now.Before(l.watched)
	switch {
	case all:
	case len(u.Containers) > 0 || len(u.Series) > 0: // what ended or buffered series goes on to the control service, so it is no live report
		if watched {
			l.wake()
		}
	case watched:
		// The highest readings are those since the last report of all, and stay for the next one.
		live := &control.ContainersUsage{Node: l.machine(now), Containers: l.runs(), Live: true}
		return live, func(bool) {}
	default:
		return nil, func(bool) {}
	}
	return u, func(ok bool) {
		l.mu.Lock()
		defer l.mu.Unlock()
		for _, k := range sent {
			if !ok {
				k.highestAnon, k.highestInUse = higher(k.pendingAnon, k.highestAnon), higher(k.pendingInUse, k.highestInUse)
			}
			k.pendingAnon, k.pendingInUse = nil, nil
		}
		for _, k := range seriesSent {
			if !ok {
				k.series = append(k.pendingSeries, k.series...)
				if over := len(k.series) - maxSeriesPoints; over > 0 {
					k.series = slices.Delete(k.series, 0, over)
				}
			}
			k.pendingSeries = nil
		}
		if !ok {
			l.closing = append(u.Containers[:closing:closing], l.closing...)
			if over := len(l.closing) - maxClosing; over > 0 {
				l.closing = slices.Delete(l.closing, 0, over)
			}
			l.closingSeries = append(u.Series[:closingSeries:closingSeries], l.closingSeries...)
			if over := len(l.closingSeries) - maxClosing; over > 0 {
				l.closingSeries = slices.Delete(l.closingSeries, 0, over)
			}
		}
	}
}

// runs are the containers that were read.
func (l *Loop) runs() (out []control.ContainerUsage) {
	for _, id := range slices.Sorted(maps.Keys(l.known)) {
		if k := l.known[id]; !k.last.at.IsZero() {
			out = append(out, l.usageOf(k))
		}
	}
	return out
}

// usageOf is a container with its last reading.
func (l *Loop) usageOf(k *container) control.ContainerUsage {
	c, r := k.is, k.last
	events := l.past[c.ID].plus(r.events)
	c.At, c.CPUMs, c.Disk = r.at, r.cpuMs, r.disk
	c.WaitCPUMs, c.WaitDiskMs, c.WaitMemoryMs = r.waitCpuMs, r.waitDiskMs, r.waitMemoryMs
	c.Memory = control.MemoryUse{CurrentBytes: r.current, AnonBytes: r.anon, FileBytes: r.file, InUseBytes: r.inUse, PeakBytes: r.peak, LimitBytes: r.limit,
		HighestAnonBytes: higher(higher(k.pendingAnon, k.highestAnon), r.anon), HighestInUseBytes: higher(higher(k.pendingInUse, k.highestInUse), r.inUse),
		Kills: events.Kills, LimitHits: events.LimitHits, OutEvents: events.Out}
	return c
}

// identity is who a container is. Of its environment only the names of the deployment are read, which every record of its service has too.
func identity(d engine.Details) control.ContainerUsage {
	c := control.ContainerUsage{ID: d.ID, Name: d.Name, StartedAt: d.State.StartedAt, Container: filled(d.Labels[labelContainer]), Consumer: filled(d.Labels[labelConsumer]),
		Application: filled(d.Labels[labelApplication]), Service: filled(d.Labels[engine.LabelServiceName])}
	for _, part := range []string{"mirror", "relay", "terminal"} {
		if d.Labels["qits.nodes."+part] != "" {
			c.Part = filled(part)
		}
	}
	if c.Application == nil {
		return c
	}
	var doc struct{ Config struct{ Env []string } }
	_ = json.Unmarshal(d.Raw, &doc)
	named := map[string]string{}
	for _, variable := range []string{"OTEL_RESOURCE_ATTRIBUTES", "QUARKUS_OTEL_RESOURCE_ATTRIBUTES"} { // the second one wins
		for _, e := range doc.Config.Env {
			text, ok := strings.CutPrefix(e, variable+"=")
			if !ok {
				continue
			}
			for pair := range strings.SplitSeq(text, ",") {
				if name, v, ok := strings.Cut(strings.TrimSpace(pair), "="); ok && v != "" {
					named[name] = v
				}
			}
		}
	}
	c.Version = filled(cmp.Or(named["service.version"], tag(d.Image)))
	c.Environment, c.Instance = filled(named["deployment.environment.name"]), filled(named["service.instance.id"])
	return c
}

func filled(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// tag is that of an image such as registry/name:tag@sha256:...
func tag(image string) string {
	image, _, _ = strings.Cut(image, "@")
	if colon := strings.LastIndex(image, ":"); colon > strings.LastIndex(image, "/") {
		return image[colon+1:]
	}
	return ""
}
