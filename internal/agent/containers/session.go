package containers

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/statefile"
)

// answerWithin is how long the service waits for a page of logs.
const answerWithin = 20 * time.Second

// session are the calls as one node, with one key.
type session struct {
	p         *Process
	c         *control.Client
	wg        sync.WaitGroup
	inspect   chan control.Inspects // what the last answer to a report asks for
	answering chan struct{}         // the questions that are worked on
}

func wantedFile(dir string) string { return filepath.Join(dir, "wanted.list") }

// loadWanted reads the last good list of a node: the first line is its ETag, and the rest the document as it came. Nobody
// waits for its questions any more.
func loadWanted(dir, node string) (*control.WantedList, string, error) {
	raw, err := statefile.Read(wantedFile(dir), 17<<20)
	if err != nil {
		return nil, "", err
	}
	etag, document, ok := bytes.Cut(raw, []byte("\n"))
	if !ok {
		return nil, "", errors.New("its file is damaged")
	}
	l, err := control.ParseWanted(document, node)
	if err != nil {
		return nil, "", err
	}
	l.Logs, l.ServiceLogs, l.Comparisons, l.Terminals, l.WatchUntil = nil, nil, nil, nil, time.Time{}
	return l, string(etag), nil
}

// follow asks for the wanted list for ever, as the agent asks for the peer list, and hands on each new one after it is saved.
func (s *session) follow(ctx context.Context) {
	p := s.p
	seen := map[string]bool{} // the questions about logs and definitions
	pause, patience := time.Duration(0), time.Duration(0)
	said := ""
	for ctx.Err() == nil {
		asked := time.Now()
		raw, etag, err := s.c.Containers(ctx, p.etag, patience)
		if ctx.Err() != nil {
			return
		}
		var l *control.WantedList
		if err == nil && raw != nil {
			l, err = control.ParseWanted(raw, p.node)
		}
		if patience = control.MaxWait; err != nil {
			patience = 0
		}
		said = s.called(err, said)
		if d := agent.PauseAfter(err, &pause); d > 0 {
			agent.Wait(ctx, d)
			continue
		}
		if l == nil { // unchanged. A service that does not wait is not asked all the time.
			p.upToDate()
			if time.Since(asked) < control.MaxWait-agent.EarlyPause && !agent.Wait(ctx, agent.EarlyPause) {
				return
			}
			continue
		}
		same := etag == "" || etag == p.etag // nothing to wait with: what stands between has changed the answer
		// While somebody looks at the figures the list changes once a minute by that alone. Two versions of the service, each with people who look, must not make this a race.
		same = same || !l.WatchUntil.IsZero() && l.Revision == p.revision && len(l.Logs)+len(l.ServiceLogs)+len(l.Comparisons)+len(l.Terminals) == 0
		p.etag = etag
		if err := statefile.Write(wantedFile(p.o.StateDir), []byte(etag+"\n"), raw); err != nil {
			p.o.Log.Error("the list of containers cannot be saved; after a restart the last one counts", "error", err)
		}
		questions, serviceLogs, comparisons, terms := l.Logs, l.ServiceLogs, l.Comparisons, l.Terminals
		l.Logs, l.ServiceLogs, l.Comparisons, l.Terminals = nil, nil, nil, nil
		p.o.Log.Info("new list of containers", "revision", l.Revision, "containers", len(l.Containers), "services", len(l.Services), "removals", len(l.Removals))
		older := l.Revision < p.revision
		s.watch(l)
		p.take(l)
		p.upToDate()
		if older {
			// The service has an older database, or an empty one. Until it knows what is here, it gives a container that is
			// requested again to another node.
			p.Changed()
		}
		before := seen
		seen = map[string]bool{}
		for _, q := range questions {
			seen[q.ID] = true
			if !before[q.ID] {
				s.wg.Go(func() { s.answer(ctx, q) })
			}
		}
		for _, q := range serviceLogs {
			seen[q.ID] = true
			if !before[q.ID] {
				s.wg.Go(func() { s.answerServiceLogs(ctx, q) })
			}
		}
		for _, q := range comparisons {
			seen[q.ID] = true
			if !before[q.ID] {
				s.wg.Go(func() { s.compare(ctx, q) })
			}
		}
		for _, t := range terms {
			seen[t.ID] = true
			if !before[t.ID] {
				s.wg.Go(func() { s.serveTerminal(ctx, t) })
			}
		}
		if same {
			agent.Wait(ctx, agent.EarlyPause)
		}
	}
}

// called notes how a question for the list went, and logs what is new.
func (s *session) called(err error, before string) string {
	refused := control.Is(err, http.StatusUnauthorized, control.AgentRefused)
	now := "ok"
	switch {
	case err == nil:
		s.p.reached()
	case refused:
		now = "refused: this machine is not in the network any more, or another one has joined in its place. Join again with a new token. The containers stay as they are until then."
	default:
		now = "no answer: " + err.Error()
	}
	if now != before {
		switch {
		case refused:
			s.p.o.Log.Error("the control service refuses this node: join again with a new token (nodes-agent join). The containers stay as they are", "error", err)
		case err != nil:
			s.p.o.Log.Warn("no new list of containers; the last one counts", "error", err)
		case before != "":
			s.p.o.Log.Info("the control service answers again")
		}
	}
	s.p.says(now)
	return now
}

// report says how things are: at the start, at once after each change, and now and then. While the service is away nothing is
// kept: the loop is asked anew before each try.
func (s *session) report(ctx context.Context) {
	p := s.p
	var bad [sha256.Size]byte // the one that was refused as wrong
	refused, said := false, ""
	pause := time.Duration(0)
	limit := rate.NewLimiter(reportsPerSecond, reportsAtOnce)
	for limit.Wait(ctx) == nil {
		select { // what came until now is in this one
		case <-p.poke:
		default:
		}
		r, ok := p.loop.Report()
		if ok {
			r.AgentVersion, r.SealingKey, r.Directories, r.Abilities = p.o.Version, p.key.name(), true, control.ContainerAbilities()
			ok = !refused || digest(r) != bad
		}
		if ok {
			inspect, err := s.c.PutContainersReport(ctx, r)
			if ctx.Err() != nil {
				return
			}
			if err == nil {
				refused, said = false, ""
				p.reached()
				select { // the newest answer counts
				case <-s.inspect:
				default:
				}
				s.inspect <- inspect
				p.writeStatus()
			} else if err.Error() != said {
				said = err.Error()
				p.o.Log.Warn("the report about the containers did not arrive; the newest one is sent later", "error", err)
			}
			var refusal *control.Refusal
			if errors.As(err, &refusal) && refusal.Status == http.StatusBadRequest {
				refused, bad, err = true, digest(r), nil
			}
			if d := agent.PauseAfter(err, &pause); d > 0 {
				agent.Wait(ctx, d)
				continue
			}
		}
		again := time.NewTimer(repeated)
		select {
		case <-ctx.Done():
		case <-again.C:
		case <-p.poke:
		}
		again.Stop()
	}
}

// watch passes on until when somebody looks at what containers use.
func (s *session) watch(l *control.WantedList) {
	if u, ok := s.p.loop.(UsageLoop); ok && u.Usage() != nil {
		until := l.WatchUntil
		if !until.IsZero() {
			until = until.Add(-s.c.Skew()) // the time is of the service's clock
		}
		u.Usage().Watch(until)
	}
}

// sendUsage sends what containers use, whenever there is something. It is told of nothing else: a control service from before nodes-146 refuses it.
func (s *session) sendUsage(ctx context.Context, u Usage) {
	failing := false
	limit := rate.NewLimiter(rate.Every(time.Second), 3) // many containers that end at once are few calls
	for {
		select {
		case <-ctx.Done():
			return
		case <-u.Due():
		}
		if limit.Wait(ctx) != nil {
			return
		}
		r, arrived := u.Report()
		if r == nil {
			continue
		}
		err := s.c.PutContainersUsage(ctx, *r)
		if control.Is(err, http.StatusBadRequest, control.InvalidRequest) { // the same again is refused again, and everything after it too
			s.p.o.Log.Error("the control service cannot read what the containers use; this report is dropped", "error", err)
			err = nil
		}
		arrived(err == nil)
		if err != nil && !failing && ctx.Err() == nil {
			s.p.o.Log.Info("what the containers use did not arrive; it is sent again with the next report", "error", err)
		}
		failing = err != nil
	}
}

func digest(r control.ContainersReport) [sha256.Size]byte {
	h := sha256.New()
	_ = json.NewEncoder(h).Encode(r)
	return [sha256.Size]byte(h.Sum(nil))
}

// sendInspects sends the documents that the service asks for, one after the other, and leaves most of the limit of calls to
// the reports. What fails is asked for again with the next report.
func (s *session) sendInspects(ctx context.Context) {
	limit := rate.NewLimiter(1, 8)
	refused := map[document]string{} // the hashes of what the service does not take
	for {
		var asked control.Inspects
		select {
		case <-ctx.Done():
			return
		case asked = <-s.inspect:
		}
		var all []document
		for _, id := range asked.Containers {
			all = append(all, document{id: id})
		}
		for _, id := range asked.Services {
			all = append(all, document{id: id, service: true})
		}
		before := refused
		refused = map[document]string{}
		for _, d := range all {
			if hash, ok := before[d]; ok {
				refused[d] = hash
			}
		}
		for _, d := range all {
			if len(s.inspect) > 0 {
				break // there is a newer answer
			}
			content, hash, err := s.read(ctx, d)
			if old, ok := refused[d]; err != nil || ok && old == hash {
				continue // it is gone by now, perhaps
			}
			if limit.Wait(ctx) != nil {
				return
			}
			put := s.c.PutInspect
			if d.service {
				put = s.c.PutServiceInspect
			}
			err = put(ctx, d.id, hash, content)
			if ctx.Err() != nil {
				return
			}
			var refusal *control.Refusal
			switch {
			case err == nil:
				continue
			case errors.Is(err, control.ErrTooLarge), errors.As(err, &refusal) && (refusal.Status == http.StatusBadRequest || refusal.Status == http.StatusNotFound || refusal.Status == http.StatusRequestEntityTooLarge):
				refused[d] = hash
				s.p.o.Log.Warn("the control service does not take an inspect document", "of", d.id, "service", d.service, "error", err)
				continue
			}
			break // the service is away
		}
	}
}

// document names an inspect document: that of a container, or of a swarm service.
type document struct {
	id      string
	service bool
}

func (s *session) read(ctx context.Context, d document) ([]byte, string, error) {
	if !d.service {
		return s.p.loop.Inspect(ctx, d.id)
	}
	if l, ok := s.p.loop.(ServiceInspector); ok {
		return l.InspectService(ctx, d.id)
	}
	return nil, "", errors.New("this agent knows no services")
}

// answer reads the page of logs that somebody waits for, and sends it while there is somebody.
func (s *session) answer(ctx context.Context, q control.LogQuestion) {
	ctx, cancel := context.WithTimeout(ctx, answerWithin)
	defer cancel()
	select {
	case s.answering <- struct{}{}:
		defer func() { <-s.answering }()
	case <-ctx.Done():
		return
	}
	a := s.p.loop.Logs(ctx, q)
	if s.send(ctx, "logs of the container "+q.Container, func() error { return s.c.PutLogs(ctx, q.ID, a) }) {
		problem := "the page is too large: ask for fewer lines"
		a = control.LogAnswer{Problem: &problem}
		s.send(ctx, "logs of the container "+q.Container, func() error { return s.c.PutLogs(ctx, q.ID, a) })
	}
}

// answerServiceLogs reads the end of the log of a swarm service, and sends it while somebody waits.
func (s *session) answerServiceLogs(ctx context.Context, q control.ServiceLogQuestion) {
	ctx, cancel := context.WithTimeout(ctx, answerWithin)
	defer cancel()
	l, ok := s.p.loop.(ServiceLogger)
	if !ok {
		return
	}
	select {
	case s.answering <- struct{}{}:
		defer func() { <-s.answering }()
	case <-ctx.Done():
		return
	}
	a := l.ServiceLogs(ctx, q)
	if s.send(ctx, "logs of the service "+q.Service, func() error { return s.c.PutServiceLogs(ctx, q.ID, a) }) {
		problem := "the logs are too large: ask for fewer lines"
		a = control.ServiceLogAnswer{Tasks: []control.ServiceLogTask{}, Lines: []control.ServiceLogLine{}, Problem: &problem}
		s.send(ctx, "logs of the service "+q.Service, func() error { return s.c.PutServiceLogs(ctx, q.ID, a) })
	}
}

// compare finds out what a definition would change, and says so while somebody waits.
func (s *session) compare(ctx context.Context, q control.ServiceQuestion) {
	ctx, cancel := context.WithTimeout(ctx, answerWithin)
	defer cancel()
	l, ok := s.p.loop.(ServiceComparer)
	if !ok {
		return
	}
	select {
	case s.answering <- struct{}{}:
		defer func() { <-s.answering }()
	case <-ctx.Done():
		return
	}
	a := l.Compare(ctx, q)
	if s.send(ctx, "comparison of the service "+q.Service.Name, func() error { return s.c.PutComparison(ctx, q.ID, a) }) {
		problem := "the comparison is too large"
		a = control.ServiceComparison{Problem: &problem}
		s.send(ctx, "comparison of the service "+q.Service.Name, func() error { return s.c.PutComparison(ctx, q.ID, a) })
	}
}

func (s *session) serveTerminal(ctx context.Context, w control.WantedTerminal) {
	ts, ok := s.p.loop.(TerminalServer)
	if !ok {
		return
	}
	ts.ServeTerminal(ctx, s.c, s.p.OpenLogin, w)
}

// send puts an answer until it has arrived or nobody waits for it any more. tooLarge: the control service never takes it.
func (s *session) send(ctx context.Context, what string, put func() error) (tooLarge bool) {
	for ctx.Err() == nil {
		err := put()
		var refusal *control.Refusal
		wait := time.Second
		switch {
		case err == nil:
			return false
		case errors.Is(err, control.ErrTooLarge):
			return true
		case errors.As(err, &refusal) && refusal.Status < 500 && refusal.Status != http.StatusTooManyRequests:
			if refusal.Status != http.StatusNotFound { // else nobody waits any more
				s.p.o.Log.Warn("the control service does not take an answer", "answer", what, "error", err)
			}
			return false
		case refusal != nil:
			wait = max(wait, refusal.RetryAfter)
		}
		agent.Wait(ctx, wait)
	}
	return false
}
