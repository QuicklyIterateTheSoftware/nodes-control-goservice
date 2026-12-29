package update

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/service"
)

// world is a machine with a systemd, both processes of the agent and a control service, whose time goes by only while the updater sleeps. The files are
// real ones. A program is a text that names its version, and kind says what is wrong with each version.
type world struct {
	t     testing.TB
	s     service.Service
	now   time.Time
	kind  map[int]string
	procs map[string]*proc
	files map[string]string // the units as systemd has read them
	log   strings.Builder

	// The control service.
	offers    int // the version that it offers, 0 for none
	offeredAt time.Time
	answer    func() (control.UpdateAnswer, error) // instead of all that
	away      func(time.Time) bool
	unheard   func(time.Time) bool // only the two processes have no contact
	asked     []control.UpdateQuestion
	loads     int
	load      func(io.Writer) error

	paused   bool              // the timer of the old VPN
	full     bool              // the disk
	refuses  func(string) bool // systemctl
	busy     func() string
	busyWait time.Duration
	busyPoll time.Duration
	events   map[time.Duration]func()
	begin   time.Time
	pids    int

	// ops counts what the updater does, and it is ended at the one with the number cut: before it, in the middle of it, or after it.
	ops, cut int
	cutWhen  func(op string) bool // instead of the number
	when     string
	power    bool // the machine ends with it
	did      []string
	idle     int // the long pauses that are left
	cancel   context.CancelFunc
}

type proc struct {
	name     string
	active   string
	job      int // that waits
	program  string
	unit     string
	pid      int
	since    time.Time
	restarts int // until since
}

type cutOff struct{}

func version(v int) string { return fmt.Sprintf("2026.1229.%d", v) }

func buildOf(v int) string {
	h := sha256.Sum256([]byte(version(v)))
	return hex.EncodeToString(h[:])
}

func programOf(v int) string {
	return "agent " + strconv.Itoa(v) + "\nnodes-agent-build:" + buildOf(v) + "\n"
}

func unitOf(name string, v int) string {
	for _, u := range units {
		if u.name == name {
			return "# version " + strconv.Itoa(v) + "\n[Service]\nExecStart=" + u.start + "\n"
		}
	}
	return ""
}

// versionIn is the version of a program or a unit, 0 for one that is not whole.
func versionIn(text string) int {
	first, _, _ := strings.Cut(text, "\n")
	v, _ := strconv.Atoi(first[strings.LastIndex(first, " ")+1:])
	for _, whole := range []string{programOf(v), unitOf(service.Unit, v), unitOf(service.DockerUnit, v), unitOf(service.UpdateUnit, v)} {
		if text == whole {
			return v
		}
	}
	return 0
}

func (w *world) read(path string) string { raw, _ := os.ReadFile(path); return string(raw) }

func (w *world) write(path, text string) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		w.t.Fatal(err)
	}
	if err := os.WriteFile(path+".x", []byte(text), 0o755); err != nil {
		w.t.Fatal(err)
	}
	if err := os.Rename(path+".x", path); err != nil {
		w.t.Fatal(err)
	}
}

// newWorld is a node with version 2, which works.
func newWorld(t testing.TB) *world {
	w := &world{t: t, now: time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC), kind: map[int]string{}, procs: map[string]*proc{}, files: map[string]string{},
		away: func(time.Time) bool { return false }, events: map[time.Duration]func(){}, cut: -1}
	w.begin = w.now
	w.offeredAt = w.now
	w.s = service.Service{Root: t.TempDir()}
	w.install(2)
	w.write(w.s.Keeper(), programOf(2))
	w.write(w.s.UnitPath(service.UpdateUnit), unitOf(service.UpdateUnit, 2))
	link := filepath.Join(filepath.Dir(w.s.UnitPath("x")), "multi-user.target.wants", service.UpdateUnit)
	_ = os.MkdirAll(filepath.Dir(link), 0o755)
	_ = os.Symlink("/etc/systemd/system/"+service.UpdateUnit, link)
	w.pass(10 * time.Minute)
	return w
}

// install is somebody who puts a version there, by hand or as the runner.
func (w *world) install(v int) {
	w.write(w.s.Binary(), programOf(v))
	for _, unit := range []string{service.Unit, service.DockerUnit} {
		w.write(w.s.UnitPath(unit), unitOf(unit, v))
	}
	w.reload()
	w.start(service.Unit)
	w.start(service.DockerUnit)
}

func (w *world) reload() {
	for _, unit := range []string{service.Unit, service.DockerUnit, service.UpdateUnit, service.TrialUnit} {
		w.files[unit] = w.read(w.s.UnitPath(unit))
	}
}

func (w *world) start(unit string) {
	w.pids++
	w.procs[unit] = &proc{name: unit, active: "active", program: w.read(w.s.Binary()), unit: w.files[unit], pid: w.pids, since: w.now}
	if p := w.procs[unit]; versionIn(p.program) < versionIn(p.unit) {
		w.t.Errorf("version %d was started with a unit of version %d", versionIn(p.program), versionIn(p.unit))
	}
	w.tell(w.procs[unit])
}

func (w *world) stop(unit string) { w.procs[unit].active = "inactive" }

func (w *world) dir(unit string) string {
	if unit == service.Unit {
		return w.s.RuntimeDir()
	}
	return w.s.DockerRuntimeDir()
}

// tell lets a process do what it has done by now, and writes its status.
func (w *world) tell(p *proc) {
	if p.active == "inactive" {
		return
	}
	kind, runs := w.kind[versionIn(p.program)], w.now.Sub(p.since)
	if kind == "ends" || kind == "ends after 85 s" && runs > 85*time.Second || kind == "docker ends" && p.name == service.DockerUnit {
		p.active, p.restarts, p.pid = "activating", int(runs/(2*time.Second)), 0
		return
	}
	wrote := p.since.Add(runs.Truncate(30 * time.Second)).Add(time.Millisecond)
	called := p.since.Add(runs.Truncate(50 * time.Second)).Add(time.Millisecond)
	if kind == "ends after 85 s" { // and has contact early
		called = p.since.Add(runs.Truncate(20 * time.Second)).Add(time.Millisecond)
	}
	st := map[string]any{"version": version(versionIn(p.program)), "service": "ok", "paths": []map[string]string{{"way": "none"}, {"way": "direct"}}}
	if kind == "old status" {
		st["version"] = version(2)
	}
	if kind == "hangs" {
		wrote, called = p.since.Add(time.Millisecond), p.since
	}
	if kind == "hangs later" && runs > 65*time.Second {
		wrote, called = p.since.Add(time.Minute), p.since.Add(time.Minute)
	}
	if kind == "hangs at last" && runs > 85*time.Second { // after its contact at 75 s, and shortly before the proof could end
		wrote, called = p.since.Add(80*time.Second), p.since.Add(75*time.Second)
	} else if kind == "hangs at last" {
		wrote, called = p.since.Add(runs.Truncate(5*time.Second)).Add(time.Millisecond), p.since.Add(runs.Truncate(25*time.Second)).Add(time.Millisecond)
	}
	if kind == "silent" || kind == "docker silent" && p.name == service.DockerUnit || w.away(called) || w.unheard != nil && w.unheard(called) {
		st["service"], called = "no answer: x", time.Time{}
	}
	if kind == "alone" {
		st["paths"] = []map[string]string{{"way": "none"}}
	}
	st["writtenAt"], st["lastContact"] = wrote, called
	raw, _ := json.Marshal(st)
	if err := os.MkdirAll(w.dir(p.name), 0o755); err != nil {
		w.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(w.dir(p.name), "status.json"), raw, 0o600); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) pass(d time.Duration) {
	before := w.now.Sub(w.begin)
	w.now = w.now.Add(d)
	for at, do := range w.events {
		if at > before && at <= w.now.Sub(w.begin) {
			delete(w.events, at)
			do()
		}
	}
	for _, p := range w.procs {
		w.tell(p)
	}
}

// op is one thing that the updater does. middle leaves what is there when the machine ends during it.
func (w *world) op(name string, middle func(), do func() error) error {
	n := w.ops
	if w.cutWhen != nil && w.cutWhen(name) {
		w.cut = n
	}
	w.ops++
	w.did = append(w.did, name)
	if n == w.cut && w.when == "before" {
		panic(cutOff{})
	}
	if n == w.cut && w.when == "in" && middle != nil {
		middle()
		panic(cutOff{})
	}
	err := do()
	if changes(name) {
		w.fits(name)
	}
	if n == w.cut && w.when != "before" {
		panic(cutOff{})
	}
	return err
}

// fits is true at every moment: the program is whole, and no unit is newer than it.
func (w *world) fits(when string) {
	is := versionIn(w.read(w.s.Binary()))
	if is == 0 {
		w.t.Errorf("after %s no whole program is installed", when)
	}
	if versionIn(w.read(w.s.Keeper())) == 0 && w.s.UpdaterInstalled() {
		w.t.Errorf("after %s the keeper is not whole", when)
	}
	for _, unit := range []string{service.Unit, service.DockerUnit} {
		if text := w.read(w.s.UnitPath(unit)); text != "" && (versionIn(text) == 0 || versionIn(text) > is && is != 1) {
			w.t.Errorf("after %s version %d has the %s of version %d", when, is, unit, versionIn(text))
		}
	}
}

func (w *world) short(path string) string { return strings.TrimPrefix(path, w.s.Root) }

func (w *world) Replace(path string, mode fs.FileMode, content func(io.Writer) error) error {
	half := func() { _ = os.WriteFile(path+".tmp", []byte("agent 3\nxx"), 0o600) }
	return w.op("write "+w.short(path), half, func() error {
		if w.full {
			return errors.New("no space left on device")
		}
		var b strings.Builder
		if err := content(&b); err != nil {
			return err
		}
		_ = os.Remove(path + ".tmp")
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(path+".tmp", []byte(b.String()), mode); err != nil {
			return err
		}
		return os.Rename(path+".tmp", path)
	})
}

func (w *world) Rename(from, to string) error {
	return w.op("rename "+w.short(from), nil, func() error { return os.Rename(from, to) })
}

func (w *world) Remove(path string) error {
	return w.op("remove "+w.short(path), nil, func() error { return disk{}.Remove(path) })
}

func (w *world) systemctl(_ context.Context, args ...string) (out string, err error) {
	line := strings.Join(args, " ")
	err = w.op("systemctl "+line, nil, func() error {
		if w.refuses != nil && w.refuses(line) {
			return errors.New("systemd says no")
		}
		unit := args[len(args)-1]
		switch args[0] {
		case "show":
			p := w.procs[unit]
			if p == nil {
				out = "ActiveState=inactive\nMainPID=0\nNRestarts=0\n"
				return nil
			}
			out = fmt.Sprintf("ActiveState=%s\nMainPID=%d\nNRestarts=%d\n", p.active, p.pid, p.restarts)
			if p.job != 0 {
				out += fmt.Sprintf("Job=%d\n", p.job)
			}
		case "is-active":
			if out = "inactive\n"; w.paused {
				out = "active\n"
			}
		case "daemon-reload":
			w.reload()
		case "restart":
			if w.procs[unit] == nil || w.procs[unit].active == "inactive" {
				w.t.Errorf("%s is started, which somebody had stopped", unit)
			}
			w.pass(time.Second)
			w.start(unit)
		case "reset-failed":
		case "start":
			v := versionIn(w.read(w.s.Staged()))
			if unit != service.TrialUnit || w.files[unit] != string(service.Trial([]byte(unitOf(service.UpdateUnit, v)))) {
				w.t.Errorf("start %s: %q", unit, w.files[unit])
			}
			if w.kind[v] == "updater" {
				w.write(w.s.TrialFile(), "it finds no disk")
				return errors.New("systemctl start: exit status 1")
			}
		case "stop":
			if unit == service.UpdateUnit {
				w.cancel()
			} else if w.files[unit] == "" || !exists(w.s.UnitPath(unit)) {
				w.t.Errorf("%s is stopped without its file", unit)
			}
		default:
			w.t.Errorf("systemctl %s", line)
		}
		return nil
	})
	return out, err
}

func (w *world) program(_ context.Context, path string, args ...string) (out string, code int, err error) {
	line := strings.Join(args, " ")
	err = w.op("program "+line, nil, func() error {
		v := versionIn(w.read(path))
		kind := w.kind[v]
		if v == 0 || kind == "runs nowhere" {
			return errors.New("exec format error")
		}
		switch line {
		case "version":
			if out = version(v) + "\n"; kind == "other version" {
				out = "2026.1.1\n"
			}
		case "unit":
			out = unitOf(service.Unit, v)
		case "unit docker":
			out = unitOf(service.DockerUnit, v)
		case "unit update":
			if out = unitOf(service.UpdateUnit, v); v == 1 || kind == "no updater" {
				out, code = "", 2
			}
		case "update --check":
			if kind == "check" || w.away(w.now) {
				code = 1
			}
		default:
			code = 2
		}
		if kind == "other start of "+line {
			out = strings.Replace(out, "/nodes-agent ", "/nodes-agent --x ", 1)
		}
		return nil
	})
	return out, code, err
}

func (w *world) Update(_ context.Context, q control.UpdateQuestion) (a control.UpdateAnswer, err error) {
	err = w.op("ask", nil, func() error {
		w.asked = append(w.asked, q)
		// The service goes on to the next node on the word of such a question. A full disk keeps an old journal.
		var j struct{ Step string }
		_ = json.Unmarshal([]byte(w.read(w.s.Journal())), &j)
		if q.Proven && (j.Step != "" && !w.full || q.Installed != buildOf(versionIn(w.read(w.s.Keeper())))) {
			w.t.Errorf("a proven question at step %q, with %s", j.Step, q.Installed)
		}
		if w.away(w.now) {
			return errors.New("no answer")
		}
		if w.answer != nil {
			a, err = w.answer()
			return err
		}
		a.State = "current"
		if w.offers != 0 && q.Installed != buildOf(w.offers) {
			a.State, a.Offer = "install", &control.UpdateOffer{Version: version(w.offers), Build: buildOf(w.offers), SHA256: sumOf([]byte(programOf(w.offers))), OfferedAt: w.offeredAt}
		}
		return nil
	})
	return a, err
}

func (w *world) Program(_ context.Context, _ string, to io.Writer) error {
	return w.op("download", nil, func() error {
		w.loads++
		if w.load != nil {
			return w.load(to)
		}
		_, err := io.WriteString(to, programOf(w.offers))
		return err
	})
}

// once runs the updater until it ends: by itself, by the cut, or after the last pause.
func (w *world) once() (cut bool) {
	ctx, cancel := context.WithCancel(w.t.Context())
	defer cancel()
	w.cancel = cancel
	keeper := versionIn(w.read(w.s.Keeper()))
	defer func() {
		switch p := recover(); p.(type) {
		case nil:
		case cutOff:
			cut = true
		default:
			panic(p)
		}
	}()
	var busyFn func(context.Context) string
	if w.busy != nil {
		busyFn = func(context.Context) string { return w.busy() }
	}
	err := Run(ctx, Options{Service: w.s, Version: version(keeper), Log: slog.New(slog.NewTextHandler(&w.log, nil)), Disk: w, Systemctl: w.systemctl, Program: w.program,
		Door: func() (Door, func(), error) { return w, func() {}, nil }, Now: func() time.Time { return w.now },
		Busy: busyFn, BusyWait: w.busyWait, BusyPoll: w.busyPoll,
		Sleep: func(ctx context.Context, d time.Duration) bool {
			if ctx.Err() != nil {
				return false
			}
			if d >= time.Minute {
				if w.idle--; w.idle < 0 {
					cancel()
					return false
				}
			}
			_ = w.op("sleep", nil, func() error { w.pass(d); return nil })
			return ctx.Err() == nil
		},
		Unit: func(name string) []byte { return []byte(unitOf(name, keeper)) }})
	if err != nil {
		w.t.Error(err)
	}
	return false
}

// live lets the updater run, with systemd starting it again and again, until it has had so many long pauses.
func (w *world) live(pauses int) {
	w.idle = pauses
	for starts := 0; w.idle >= 0 && w.s.UpdaterEnabled(); starts++ {
		if starts > 20 {
			w.t.Fatal("the updater does not come to rest")
		}
		if w.once() && w.power {
			w.reload()
			for _, unit := range []string{service.Unit, service.DockerUnit} {
				if w.procs[unit] != nil && w.read(w.s.UnitPath(unit)) != "" {
					w.start(unit) // the machine starts what is enabled
				}
			}
		}
		w.pass(5 * time.Second)
	}
}

// rests checks that all is of one version, and that nothing is left of an update.
func (w *world) rests(v int) (well bool) {
	w.t.Helper()
	well = true
	fail := func(form string, args ...any) { w.t.Helper(); w.t.Errorf(form, args...); well = false }
	for what, text := range map[string]string{"installed": w.read(w.s.Binary()), "keeper": w.read(w.s.Keeper()), "unit": w.read(w.s.UnitPath(service.Unit)),
		"unit for containers": w.read(w.s.UnitPath(service.DockerUnit)), "unit of the updates": w.read(w.s.UnitPath(service.UpdateUnit)),
		"unit in systemd": w.files[service.Unit], "unit for containers in systemd": w.files[service.DockerUnit]} {
		if versionIn(text) != v {
			fail("%s: version %d, not %d", what, versionIn(text), v)
		}
	}
	for _, p := range w.procs {
		if p.active != "inactive" && (versionIn(p.program) != v || versionIn(p.unit) != v) {
			fail("%s runs version %d with the unit of %d", p.name, versionIn(p.program), versionIn(p.unit))
		}
	}
	j := journal{}
	if err := json.Unmarshal([]byte(w.read(w.s.Journal())), &j); err != nil || j.Step != "" {
		fail("the journal: %v, step %q", err, j.Step)
	}
	return w.nothingLeft() && well
}

func (w *world) nothingLeft() (well bool) {
	w.t.Helper()
	well = true
	_ = filepath.WalkDir(w.s.Root, func(p string, d fs.DirEntry, err error) error {
		if err == nil && (slices.Contains([]string{".tmp", ".back"}, filepath.Ext(p)) || filepath.Base(p) == "new" || p == w.s.TrialFile() || filepath.Base(p) == service.TrialUnit) {
			w.t.Errorf("left: %s", w.short(p))
			well = false
		}
		return nil
	})
	return well
}

func (w *world) failure() string {
	if len(w.asked) == 0 || w.asked[len(w.asked)-1].Failed == nil {
		return ""
	}
	f := w.asked[len(w.asked)-1].Failed
	if !f.OfferedAt.Equal(w.offeredAt) {
		w.t.Error("the failure is of another offer")
	}
	return f.Reason
}
