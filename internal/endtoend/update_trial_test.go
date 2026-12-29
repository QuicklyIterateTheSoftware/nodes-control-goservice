package endtoend

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/agenttest"
	"qits.wohlben.eu/nodes-control-goservice/internal/programs"
	"qits.wohlben.eu/nodes-control-goservice/internal/server"
	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

// TestTheUpdateTrial is the control service and the hand at the power switch for docs/trials/update-trial.sh, which starts it. The machine has a real
// systemd and Docker, the agent of this clone, and a second agent that is the other node. The control service is the real one, but for the door of the
// updates and the download: those are played here, so that each case can say what they answer. In the cases real-* those are the real ones, too.
func TestTheUpdateTrial(t *testing.T) {
	dir := os.Getenv("NODES_UPDATE_TRIAL")
	if dir == "" {
		t.Skip("docs/trials/update-trial.sh runs this")
	}
	r := newTrial(t, dir)
	r.boot()
	r.join()
	for _, name := range strings.Fields(os.Getenv("NODES_UPDATE_CASES")) {
		run, ok := cases[name]
		if !ok {
			t.Fatalf("there is no case %s", name)
		}
		since := time.Now()
		ok = t.Run(name, func(t *testing.T) {
			r.t = t
			defer r.keepLogs(name, since)
			run(r)
		})
		r.t = t
		word := "PASS"
		if !ok {
			word = "FAIL"
		}
		r.note("results", "%s %s (%d s)", word, name, int(time.Since(since).Seconds()))
		if !ok {
			t.Fatalf("%s has failed, and the machine may not be fit for the next one", name)
		}
		if time.Since(r.began) > 15*time.Minute {
			t.Log("the time is over; the other cases need another run")
			break
		}
	}
}

type program struct {
	Name, Version, Build, sum, path string
}

type trial struct {
	t     *testing.T
	fail  func(string, ...any) // test hook; nil uses r.t.Fatalf
	poll  time.Duration        // test hook; 0 uses 2 * time.Second
	dir   string
	e     *testkit.Env
	began time.Time
	qemu  *exec.Cmd
	gone  chan struct{} // the machine is off
	guest string

	programs map[string]*program
	inside   *program // what has to be installed now
	cutOff   bool     // the power was cut, and files of the update may be left once

	mu       sync.Mutex
	offered  *program
	offerAt  time.Time
	failed   string // what the machine said of the offer
	asked    []question
	cutShort int64  // the download ends after so many bytes
	atShort  func() // called then
	hold     func() // called at a question about the offered build, before the answer
	away     bool
	insists  bool         // it offers the same again, also after it was told of a failure
	real     http.Handler // the control service, when it answers itself what to do about the updates
	open     map[net.Conn]bool
}

type question struct {
	at        time.Time
	installed string
	failed    string
}

func newTrial(t *testing.T, dir string) *trial {
	r := &trial{t: t, dir: dir, began: time.Now(), programs: map[string]*program{}, open: map[net.Conn]bool{}}
	raw, err := os.ReadFile(filepath.Join(dir, "programs", "list"))
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.Lines(string(raw)) {
		f := strings.Fields(line)
		p := &program{Name: f[0], Version: f[1], Build: f[2], path: filepath.Join(dir, "programs", f[0])}
		content, err := os.ReadFile(p.path)
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(content)
		p.sum = hex.EncodeToString(sum[:])
		r.programs[p.Name] = p
	}
	r.e = testkit.StartLimited(t, server.NewLimits())
	r.e.Clock.Set(time.Now())
	r.e.Nodes.Now, r.e.Nodes.Random = time.Now, rand.Reader
	r.e.Sync(t, "node", "peer")

	to, err := url.Parse(r.e.URL)
	if err != nil {
		t.Fatal(err)
	}
	certificate := agenttest.Certificate(t, "nodes."+testkit.Domain)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	r.e.Nodes.OwnUpdates = true
	r.e.Store.Real = func(string) (programs.Program, bool) {
		r.mu.Lock()
		p := r.offered
		r.mu.Unlock()
		if p == nil {
			p = r.programs["base"]
		}
		content, err := os.ReadFile(p.path)
		return programs.Program{Version: p.Version, SHA256: p.sum, Build: p.Build, Content: content}, err == nil // also for linux-arm64, which has to be there
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /nodes/api/agent/update", r.door)
	mux.HandleFunc("GET /join/nodes-agent/linux-amd64", r.download)
	proxy := &httputil.ReverseProxy{Rewrite: func(p *httputil.ProxyRequest) { p.SetURL(to) }, FlushInterval: -1, ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) { w.WriteHeader(http.StatusBadGateway) }}
	if strings.Contains(os.Getenv("NODES_UPDATE_CASES"), "real-") {
		r.real = proxy
	}
	mux.Handle("/", proxy)
	srv := &http.Server{Handler: mux, TLSConfig: &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12}, ErrorLog: nil}
	srv.ConnState = func(c net.Conn, state http.ConnState) {
		r.mu.Lock()
		defer r.mu.Unlock()
		switch {
		case state == http.StateNew && r.away:
			_ = c.Close()
		case state == http.StateNew:
			r.open[c] = true
		case state == http.StateClosed || state == http.StateHijacked:
			delete(r.open, c)
		}
	}
	go func() { _ = srv.ServeTLS(ln, "", "") }()
	t.Cleanup(func() { _ = srv.Close() })

	seed := filepath.Join(dir, "seed")
	write := func(name, content string) {
		if err := os.WriteFile(filepath.Join(seed, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("ca.pem", string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certificate.Certificate[0]})))
	write("port", strconv.Itoa(ln.Addr().(*net.TCPAddr).Port))
	write("token-node", r.e.Token(t, "node")+"\n")
	write("token-peer", r.e.Token(t, "peer")+"\n")
	t.Cleanup(func() { r.off() })
	return r
}

// note writes a line to the test's log and to a file that stays.
func (r *trial) note(file, format string, args ...any) {
	line := time.Now().UTC().Format(time.TimeOnly) + " " + fmt.Sprintf(format, args...)
	r.t.Log(line)
	f, err := os.OpenFile(filepath.Join(r.dir, file+".txt"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err == nil {
		_, _ = f.WriteString(line + "\n")
		_ = f.Close()
	}
}

func (r *trial) say(format string, args ...any) { r.note("notes", "    "+format, args...) }

// ---- the control service

func (r *trial) door(w http.ResponseWriter, q *http.Request) {
	var body struct {
		Platform, Installed string
		Failed              *struct {
			OfferedAt time.Time
			Reason    string
		}
	}
	raw, _ := io.ReadAll(io.LimitReader(q.Body, 1<<16))
	if json.Unmarshal(raw, &body) != nil || body.Platform != "linux-amd64" || len(body.Installed) != 64 {
		r.say("A QUESTION THAT CANNOT BE READ: %s", raw)
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	r.mu.Lock()
	asked := question{at: time.Now(), installed: body.Installed}
	if body.Failed != nil {
		asked.failed = body.Failed.Reason
	}
	r.asked = append(r.asked, asked)
	o, at := r.offered, r.offerAt
	var hold func()
	if o != nil && body.Installed == o.Build {
		hold, r.hold = r.hold, nil
	}
	if o != nil && body.Failed != nil && (r.real != nil || body.Failed.OfferedAt.Equal(at)) {
		r.failed = body.Failed.Reason
	}
	failed := r.failed
	if r.insists {
		failed = ""
	}
	r.mu.Unlock()
	if hold != nil {
		hold()
	}
	if r.real != nil {
		q.Body = io.NopCloser(bytes.NewReader(raw))
		heard := httptest.NewRecorder()
		r.real.ServeHTTP(heard, q)
		r.say("asked: %s -> %d %s", raw, heard.Code, strings.TrimSpace(heard.Body.String()))
		for k, v := range heard.Header() {
			w.Header()[k] = v
		}
		w.WriteHeader(heard.Code)
		_, _ = w.Write(heard.Body.Bytes())
		return
	}
	answer := map[string]any{"state": "current"}
	switch {
	case o == nil || body.Installed == o.Build:
	case failed != "":
		answer = map[string]any{"state": "wait", "reason": "the offer has failed"}
	default:
		answer = map[string]any{"state": "install", "version": o.Version, "build": o.Build, "sha256": o.sum, "offeredAt": at}
	}
	r.say("asked: installed %.8s, failed %q -> %s", body.Installed, asked.failed, answer["state"])
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(answer)
}

func (r *trial) download(w http.ResponseWriter, q *http.Request) {
	r.mu.Lock()
	real := r.real
	o, short, then := r.offered, r.cutShort, r.atShort
	r.mu.Unlock()
	if real != nil {
		real.ServeHTTP(w, q)
		return
	}
	if o == nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	f, err := os.Open(o.path)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	defer f.Close()
	if short > 0 {
		info, _ := f.Stat()
		w.Header().Set("Content-Length", strconv.FormatInt(info.Size(), 10))
		_, _ = io.CopyN(w, f, short)
		r.say("the download was cut after %d of %d bytes", short, info.Size())
		if then != nil {
			_ = http.NewResponseController(w).Flush()
			time.Sleep(2 * time.Second) // so that some of it is written there
			then()
			<-q.Context().Done()
		}
		panic(http.ErrAbortHandler)
	}
	_, _ = io.Copy(w, f)
}

// offer lets the control service offer a program, as a new offer; nil for none.
func (r *trial) offer(name string) *program {
	p := r.programs[name]
	r.mu.Lock()
	r.offered, r.offerAt, r.failed, r.asked = p, time.Now().UTC().Truncate(time.Millisecond), "", nil
	r.mu.Unlock()
	return p
}

// service makes the control service go away, with every connection, or come back.
func (r *trial) service(away bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.away = away
	if away {
		for c := range r.open {
			_ = c.Close()
		}
	}
}

func (r *trial) toldFailure() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.failed
}

// ---- the machine

func (r *trial) boot() {
	r.t.Helper()
	before := r.on(true)
	since := time.Now()
	r.untilOr(r.broken, "the machine starts", 6*time.Minute, func() bool {
		// Without KVM this kernel now and then ends in the first seconds of its start, before systemd: that is the emulator.
		if strings.Contains(r.console(before), "Kernel panic") {
			r.say("the kernel did not start in the emulator; once more")
			r.off()
			r.boot()
			return true
		}
		_, err := r.sh("systemctl is-active trial-net")
		return err == nil
	})
	r.say("the machine runs after %d s", int(time.Since(since).Seconds()))
	r.must(watch)
}

// console is what the machine has said there since that place.
func (r *trial) console(since int64) string {
	raw, _ := os.ReadFile(filepath.Join(r.dir, "console.txt"))
	return string(raw[min(since, int64(len(raw))):])
}

// on starts the machine, also one without any network card, and gives the place in the console where that begins.
func (r *trial) on(card bool) (console int64) {
	r.t.Helper()
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		r.t.Fatal(err)
	}
	port := free.Addr().(*net.TCPAddr).Port
	_ = free.Close()
	r.guest = fmt.Sprintf("http://127.0.0.1:%d/run", port)
	q := filepath.Join(r.dir, "qemu")
	log, err := os.OpenFile(filepath.Join(r.dir, "console.txt"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		r.t.Fatal(err)
	}
	defer log.Close()
	console, _ = log.Seek(0, io.SeekEnd)
	nic := "none"
	if card {
		nic = "user,model=virtio,mac=52:54:00:00:01:01,hostfwd=tcp:127.0.0.1:" + strconv.Itoa(port) + "-:9999"
	}
	r.qemu = exec.Command(q+"/usr/bin/qemu-system-x86_64", "-L", q+"/usr/share/qemu", "-L", q+"/usr/share/seabios",
		"-accel", "tcg,thread=multi,tb-size=96", "-cpu", "qemu64", "-smp", "2", "-m", "768", "-nodefaults", "-no-reboot", "-display", "none", "-vga", "std",
		"-serial", "stdio",
		"-drive", "file="+filepath.Join(r.dir, "disk.qcow2")+",if=virtio,cache=unsafe",
		"-drive", "file.driver=vvfat,file.dir="+filepath.Join(r.dir, "seed")+",file.label=CIDATA,format=raw,if=virtio,read-only=on",
		"-nic", nic)
	r.qemu.Env = append(os.Environ(), "LD_LIBRARY_PATH="+q+"/usr/lib/x86_64-linux-gnu:"+q+"/lib/x86_64-linux-gnu")
	r.qemu.Stdout, r.qemu.Stderr = log, log
	if err := r.qemu.Start(); err != nil {
		r.t.Fatal(err)
	}
	gone, cmd := make(chan struct{}), r.qemu
	r.gone = gone
	go func() { _ = cmd.Wait(); close(gone) }()
	return console
}

// off is the power switch.
func (r *trial) off() {
	if r.qemu != nil {
		_ = r.qemu.Process.Kill()
		<-r.gone
	}
}

// sh runs a script in the machine.
func (r *trial) sh(script string) (string, error) {
	c := &http.Client{Timeout: 5 * time.Minute, Transport: &http.Transport{DisableKeepAlives: true}}
	res, err := c.Post(r.guest, "text/plain", strings.NewReader(script))
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	out, err := io.ReadAll(res.Body)
	if err == nil && res.StatusCode != http.StatusOK {
		err = fmt.Errorf("it failed: %s", out)
	}
	return strings.TrimSpace(string(out)), err
}

type noAnswerError struct{ err error }

func (e noAnswerError) Error() string { return e.err.Error() }
func (e noAnswerError) Unwrap() error { return e.err }

func isNoAnswer(err error) bool {
	return err != nil && !strings.HasPrefix(err.Error(), "it failed")
}

func (r *trial) must(script string) string {
	r.t.Helper()
	out, err := r.sh(script)
	if isNoAnswer(err) {
		r.broken("the machine does not answer to %q: %v", script, err)
	}
	if err != nil {
		r.t.Fatalf("%s: %v", script, err)
	}
	return out
}

func (r *trial) fatal(format string, args ...any) {
	r.t.Helper()
	if r.fail != nil {
		r.fail(format, args...)
		return
	}
	r.t.Fatalf(format, args...)
}

// broken ends a case for a reason that is not the agent's: the machine, or this script. Nothing is said of the agent then.
func (r *trial) broken(format string, args ...any) {
	r.t.Helper()
	r.fatal("BROKEN: "+format, args...)
}

// proof writes down that the case did what its name says; without such a line a pass does not count (docs/trials/update-trial.sh).
func (r *trial) proof(ok bool, format string, args ...any) {
	r.t.Helper()
	if !ok {
		r.broken("no proof: "+format, args...)
	}
	r.say("PROOF: "+format, args...)
}

func (r *trial) until(what string, most time.Duration, is func() bool) time.Duration {
	r.t.Helper()
	return r.untilOr(r.t.Fatalf, what, most, is)
}

func (r *trial) untilOr(fail func(string, ...any), what string, most time.Duration, is func() bool) time.Duration {
	r.t.Helper()
	since := time.Now()
	for !is() {
		if time.Since(since) > most {
			fail("not so within %s: %s", most, what)
		}
		time.Sleep(time.Second)
	}
	return time.Since(since)
}

type look struct {
	Boot, Installed, Keeper, Units string
	Active, Restarts               map[string]string
	Left                           []string
	Life                           struct{ Starts int }
	Journal                        struct {
		Step, Reason string
		Cuts, Tries  int
		Failed       *struct{ Reason string }
		Unreadable   bool
	}
	Network, Docker struct {
		Version, Service       string
		LastContact, WrittenAt time.Time
		Paths                  []struct{ Way string }
	}
}

func (r *trial) look() (l look, err error) {
	out, err := r.sh("/seed/guest look")
	if isNoAnswer(err) {
		return l, noAnswerError{err}
	}
	if err == nil {
		err = json.Unmarshal([]byte(out), &l)
	}
	return l, err
}

// lacks says what is not as it has to be when p is installed, works, and nothing is going on. Both processes had contact after since.
// silent is true when the machine did not answer the look request.
func (r *trial) lacks(p *program, since time.Time) (string, bool) {
	l, err := r.look()
	if err != nil {
		var silent noAnswerError
		return err.Error(), errors.As(err, &silent)
	}
	reached := 0
	for _, w := range l.Network.Paths {
		if w.Way != "" && w.Way != "none" {
			reached++
		}
	}
	var out []string
	is := func(ok bool, format string, args ...any) {
		if !ok {
			out = append(out, fmt.Sprintf(format, args...))
		}
	}
	is(l.Installed == p.Build, "installed is %.8s and not %s", l.Installed, p.Name)
	is(l.Keeper == p.Build, "the keeper is %.8s and not %s", l.Keeper, p.Name)
	is(l.Units == "", "other units: %s", l.Units)
	for unit, active := range l.Active {
		is(active == "active", "%s is %s", unit, active)
	}
	is(len(l.Left) == 0, "left: %v", l.Left)
	is(l.Journal.Step == "" && !l.Journal.Unreadable, "the journal says %q", l.Journal.Step)
	is(l.Network.Version == p.Version && l.Network.Service == "ok" && l.Network.LastContact.After(since), "network: %s %s %s", l.Network.Version, l.Network.Service, l.Network.LastContact)
	is(l.Docker.Version == p.Version && l.Docker.Service == "ok" && l.Docker.LastContact.After(since), "docker: %s %s %s", l.Docker.Version, l.Docker.Service, l.Docker.LastContact)
	is(reached > 0, "no other node is reached")
	return strings.Join(out, "; "), false
}

// settles waits until p works and nothing is going on.
func (r *trial) settles(p *program, most time.Duration) {
	r.t.Helper()
	since, why, silent := time.Now(), "", false
	var only time.Time // since when nothing is wrong but files that are left
	late := false
	poll := r.poll
	if poll <= 0 {
		poll = 2 * time.Second
	}
	for {
		if why, silent = r.lacks(p, since); why == "" {
			break
		}
		if !strings.HasPrefix(why, "left: ") || strings.Contains(why, "; ") {
			only = time.Time{}
		} else if only.IsZero() {
			only = time.Now()
		} else if r.inside != nil && r.inside.Name == "before" && r.cutOff && time.Since(only) > 40*time.Second {
			r.say("KNOWN FAULT: %s works, both processes have contact, but files are %s", p.Name, why)
			r.cutOff, only = false, time.Time{}
			r.ask()
		}
		if !silent && r.inside != nil && r.inside.Name == "before" && !late && time.Since(since) > time.Minute && !strings.Contains(why, "installed is") && !strings.Contains(why, "network: ") && !strings.Contains(why, "docker: ") && !strings.Contains(why, "no other node") {
			// The start line gives each systemctl 6.7 s, and this machine is slow (nodes-99). The agent has to work, and one more start has to bring the updater.
			if said := r.must(`journalctl --no-pager -b -o short-monotonic -u nodes-agent | awk '/Starting nodes-agent.service/ { all = "" } { all = all $0 "\n" } END { printf "%s", all }' | grep -E 'nodes-agent: .*systemctl .*signal: killed' || true`); said != "" {
				r.say("KNOWN FAULT nodes-99: %s works, both processes have contact, but %s; the start line said: %s", p.Name, why, said)
				late, since = true, time.Now()
				r.must("systemctl restart nodes-agent")
				continue
			}
		}
		if time.Since(since) > most {
			if silent {
				r.broken("%s does not work within %s: %s", p.Name, most, why)
			} else {
				r.fatal("%s does not work within %s: %s", p.Name, most, why)
			}
			return
		}
		time.Sleep(poll)
	}
	r.inside, r.cutOff = p, false
	if !only.IsZero() {
		r.say("MEASURED: files were left for %d s, and went by themselves", int(time.Since(only).Seconds()))
	}
	r.say("%s is installed, kept and works, both processes, after %d s", p.Name, int(time.Since(since).Seconds()))
}

// ask lets the updater begin anew, so that it asks in ten seconds and not in five minutes.
func (r *trial) ask() { r.must("systemctl restart nodes-agent-update") }

func (r *trial) journal() string {
	out, _ := r.sh("journalctl -o short-precise --no-pager -u nodes-agent-update -b | tail -n 60")
	return out
}

// says waits for a line of the updater since the case began.
func (r *trial) says(line string, most time.Duration) {
	r.t.Helper()
	r.until("the updater says: "+line, most, func() bool {
		_, err := r.sh("journalctl --no-pager -u nodes-agent-update --since \"$(cat /run/trial/since)\" | grep -qF " + "'" + line + "'")
		return err == nil
	})
	r.say("the updater says: %s", line)
}

func (r *trial) mark() { r.must("date '+%Y-%m-%d %H:%M:%S' > /run/trial/since") }

func (r *trial) keepLogs(name string, since time.Time) {
	out, err := r.sh(fmt.Sprintf(`journalctl -o short-precise --no-pager --since "@%d" -u nodes-agent -u nodes-agent-docker -u nodes-agent-update -u nodes-agent-update-trial -u "nodes-agent-update-install*" -u trial-peer -u init.scope | tail -n 2500; echo; cat /root/watch.txt; echo; /seed/guest look; systemctl --no-pager status nodes-agent nodes-agent-docker nodes-agent-update; df /`, since.Unix()-5))
	if err != nil {
		out += "\n" + err.Error()
	}
	_ = os.MkdirAll(filepath.Join(r.dir, "logs"), 0o755)
	_ = os.WriteFile(filepath.Join(r.dir, "logs", name+".txt"), []byte(out), 0o644)
	_, _ = r.sh(": > /root/watch.txt")
}

func (r *trial) join() {
	base := r.programs["base"]
	since := time.Now()
	// The other node has no updater, as its program has no unit. Its version is a later one, so the control service does not wait for it.
	r.must("mkdir -p /etc/systemd/system/trial-peer.service.d; printf '[Service]\nExecStart=\nExecStart=/seed/peer run\n' > /etc/systemd/system/trial-peer.service.d/later.conf; systemctl daemon-reload; systemctl restart trial-peer; systemctl start docker")
	// As soon as there are both, they find each other.
	go func() {
		for range 90 {
			if status, _, _ := r.e.Call(r.t, testkit.Admin, "PUT", "/nodes/api/direct-connections/node/peer", map[string]any{"address": "192.168.78.2"}); status < 300 {
				return
			}
			time.Sleep(time.Second)
		}
	}()
	out, err := r.sh("cp /seed/base /root/joining && /root/joining join --url https://nodes.example.org --token-file /seed/token-node 2>&1")
	r.say("join: %s", out)
	if err != nil && !strings.Contains(out, "REACHES NO OTHER NODE") {
		r.t.Fatal("the machine does not join")
	}
	r.settles(base, 4*time.Minute)
	r.say("the machine is a node after %d s", int(time.Since(since).Seconds()))
}
