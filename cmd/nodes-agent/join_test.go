package main

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/service"
	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

const atPrompt = "NODES_AGENT_TEST_ROOT"

func TestMain(m *testing.M) {
	if root := os.Getenv(atPrompt); root != "" { // the program itself, for a terminal
		os.Exit(run([]string{"join", "--url", "https://nodes.example.org"}, os.Stdin, os.Stdout, os.Stderr,
			service.Service{Root: root, Systemctl: func(...string) error { return nil }}))
	}
	if root := os.Getenv(atStart); root != "" { // the program itself, as systemd calls it before the network
		if d, err := time.ParseDuration(os.Getenv(atRetryTimeout)); err == nil && d > 0 {
			retryCallTimeout = d
		}
		if d, err := time.ParseDuration(os.Getenv(atRetryDelay)); err == nil && d > 0 {
			retryBackoff = []time.Duration{d, d, d}
		}
		args := os.Args[1:]
		if len(args) == 0 {
			args = []string{"update", "--install"}
		}
		os.Exit(run(args, nil, os.Stdout, os.Stderr, service.Service{Root: root}))
	}
	look = quiet
	testkit.Main(m)
}

// place is a machine with systemd, which here only writes down what it is told.
type place struct {
	service.Service
	runs  bool
	fail  func(command string) bool
	calls []string
}

func newPlace(t *testing.T) *place {
	p := &place{}
	p.Root = t.TempDir()
	for _, dir := range []string{"run/systemd/system", "dev/net", "etc/systemd/system", "usr/local/bin"} {
		if err := os.MkdirAll(filepath.Join(p.Root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(p.Root, "dev/net/tun"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	p.Systemctl = func(args ...string) error {
		p.calls = append(p.calls, args[0])
		if p.fail != nil && p.fail(args[0]) {
			return errors.New("systemctl " + args[0] + " failed")
		}
		switch args[0] {
		case "start", "restart":
			p.runs = true
			raw := `{"version":"dev","service":"ok","names":{"1":"laptop"},"writtenAt":"` + time.Now().Add(time.Hour).Format(time.RFC3339) + `"}`
			_ = os.MkdirAll(p.RuntimeDir(), 0o755)
			_ = os.WriteFile(agent.StatusFile(p.RuntimeDir()), []byte(raw), 0o600)
		case "stop", "disable":
			p.runs = false
		}
		return nil
	}
	return p
}

type toService struct{ to string }

func (s toService) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	u, _ := url.Parse(s.to)
	r.URL.Scheme, r.URL.Host = u.Scheme, u.Host
	return http.DefaultTransport.RoundTrip(r)
}

// Whatever goes wrong after the running agent was stopped: it runs again, as it was, and the message says so.
func TestAFailedJoinLeavesTheNodeAsItWas(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "laptop")
	client = &http.Client{Transport: toService{e.URL}}
	t.Cleanup(func() { client = nil })
	join := func(p *place) (int, string) {
		var out bytes.Buffer
		code := run([]string{"join", "--url", "https://nodes." + testkit.Domain}, strings.NewReader(e.Token(t, "laptop")+"\n"), &out, &out, p.Service)
		return code, out.String()
	}
	once := func(command string) func(string) bool { // it fails the first time only
		done := false
		return func(c string) bool { was := done; done = done || c == command; return c == command && !was }
	}

	p := newPlace(t)
	if code, out := join(p); code != 0 || !p.runs || !strings.Contains(out, "THIS NODE WORKS") {
		t.Fatalf("%d %s", code, out)
	}
	unit := filepath.Join(p.Root, "etc/systemd/system", service.Unit)
	read := func(file string) string { raw, _ := os.ReadFile(file); return string(raw) }
	_ = os.WriteFile(p.Binary(), []byte("the program before"), 0o755)
	_ = os.WriteFile(unit, []byte("the unit before"), 0o644)
	state := read(agent.File(p.StateDir()))
	control := read(p.ControlFile())
	if control == "" {
		t.Fatal("join did not write control.json")
	}

	for name, fail := range map[string]func(){
		"the stop":     func() { p.fail = once("stop") },
		"the reload":   func() { p.fail = once("daemon-reload") },
		"the enabling": func() { p.fail = once("enable") },
		"the start":    func() { p.fail = once("restart") },
		"saving the state": func() {
			p.fail = nil
			stop := p.Systemctl
			p.Systemctl = func(args ...string) error {
				if args[0] == "stop" { // from now on the new state cannot be written
					_ = os.Mkdir(agent.File(p.StateDir())+".tmp", 0o700)
					_ = os.WriteFile(agent.File(p.StateDir())+".tmp/x", nil, 0o600)
				}
				if args[0] == "start" || args[0] == "restart" {
					p.Systemctl = stop
				}
				return stop(args...)
			}
		},
	} {
		fail()
		code, out := join(p)
		if code != 1 || !p.runs || !strings.Contains(out, "goes on as it was") {
			t.Errorf("%s fails: %d, runs: %v\n%s", name, code, p.runs, out)
		}
		if read(p.Binary()) != "the program before" || read(unit) != "the unit before" || read(agent.File(p.StateDir())) != state || read(p.ControlFile()) != control {
			t.Errorf("%s fails: something is not as it was", name)
		}
		_ = os.RemoveAll(agent.File(p.StateDir()) + ".tmp")
	}

	// When it cannot be started again either, nothing else is claimed.
	p.fail = func(c string) bool { return c == "restart" || c == "start" }
	if code, out := join(p); code != 1 || strings.Contains(out, "goes on as it was") || !strings.Contains(out, "THE AGENT DOES NOT RUN") {
		t.Errorf("%d %s", code, out)
	}

	// An update that fails.
	p.fail, p.runs = once("restart"), true
	var out bytes.Buffer
	if code := run([]string{"install"}, nil, &out, &out, p.Service); code != 1 || !p.runs || read(p.Binary()) != "the program before" || !strings.Contains(out.String(), "goes on as it was") {
		t.Errorf("%d, runs: %v\n%s", code, p.runs, out.String())
	}

	// Without its program there is nothing to bring back, and a join repairs it.
	_ = os.Remove(p.Binary())
	p.fail = nil
	if code, out := join(p); code != 0 || read(p.Binary()) == "" {
		t.Errorf("a join without the program: %d %s", code, out)
	}
	// Nor with a damaged state: then the machine was no node that could go on.
	_ = os.WriteFile(agent.File(p.StateDir()), []byte("{"), 0o600)
	p.fail = once("restart")
	if code, out := join(p); code != 1 || p.Installed() || strings.Contains(out, "goes on") || !strings.Contains(out, "is no node") {
		t.Errorf("a damaged state: %d %s", code, out)
	}

	// The state is there, and the service is not.
	p = newPlace(t)
	if code, out := join(p); code != 0 {
		t.Fatal(out)
	}
	_ = os.Remove(filepath.Join(p.Root, "etc/systemd/system", service.Unit))
	p.fail = once("restart")
	out.Reset()
	if code := run([]string{"install"}, nil, &out, &out, p.Service); code != 1 || strings.Contains(out.String(), "goes on") {
		t.Errorf("%d %s", code, out.String())
	}

	// A new machine is left as it was found.
	p = newPlace(t)
	p.fail = once("restart")
	if code, out := join(p); code != 1 || p.Installed() || !strings.Contains(out, "taken off again") {
		t.Errorf("%d %s", code, out)
	}
	for _, left := range []string{p.Binary(), p.StateDir(), p.ConfigDir()} {
		if _, err := os.Stat(left); err == nil {
			t.Errorf("%s is left", left)
		}
	}
}

// Join writes control.json, install migrates only if absent, failed install rolls back a fresh migration, and uninstall removes it.
func TestControlFileLifecycle(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "laptop")
	client = &http.Client{Transport: toService{e.URL}}
	t.Cleanup(func() { client = nil })

	p := newPlace(t)
	var out bytes.Buffer
	wantURL := "https://nodes." + testkit.Domain
	if code := run([]string{"join", "--url", wantURL}, strings.NewReader(e.Token(t, "laptop")+"\n"), &out, &out, p.Service); code != 0 {
		t.Fatalf("join: %d %s", code, out.String())
	}
	ctrl, err := agent.LoadControl(p.ControlFile())
	if err != nil || ctrl.URL != wantURL || ctrl.Audience != "" {
		t.Fatalf("after join: %+v %v", ctrl, err)
	}

	// Re-join updates control.json unconditionally (e.g. explicit audience).
	out.Reset()
	if code := run([]string{"join", "--url", wantURL, "--audience", "custom.aud"}, strings.NewReader(e.Token(t, "laptop")+"\n"), &out, &out, p.Service); code != 0 {
		t.Fatalf("re-join: %d %s", code, out.String())
	}
	if ctrl, err := agent.LoadControl(p.ControlFile()); err != nil || ctrl.URL != wantURL || ctrl.Audience != "custom.aud" {
		t.Fatalf("after re-join: %+v %v", ctrl, err)
	}

	// Pre-migration node: no control.json yet. A failed install rolls back the freshly migrated control.json.
	if err := os.Remove(p.ControlFile()); err != nil {
		t.Fatal(err)
	}
	once := false
	p.fail = func(cmd string) bool {
		if cmd == "restart" && !once {
			once = true
			return true
		}
		return false
	}
	out.Reset()
	if code := run([]string{"install"}, nil, &out, &out, p.Service); code != 1 {
		t.Fatalf("failed install: %d %s", code, out.String())
	}
	if _, err := os.Stat(p.ControlFile()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("failed install left migrated control.json behind: %v", err)
	}

	// Successful install on a pre-migration node migrates control.json once.
	p.fail = nil
	out.Reset()
	if code := run([]string{"install"}, nil, &out, &out, p.Service); code != 0 {
		t.Fatalf("install: %d %s", code, out.String())
	}
	if ctrl, err := agent.LoadControl(p.ControlFile()); err != nil || ctrl.URL != wantURL || ctrl.Audience != "custom.aud" {
		t.Fatalf("after install migration: %+v %v", ctrl, err)
	}

	// Changing state.json afterwards and running install again must NOT overwrite control.json.
	st, err := agent.Load(p.StateDir())
	if err != nil {
		t.Fatal(err)
	}
	st.URL = "https://nodes.attacker.example"
	st.Audience = "attacker.example"
	if err := st.Save(p.StateDir()); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if code := run([]string{"install"}, nil, &out, &out, p.Service); code != 0 {
		t.Fatalf("second install: %d %s", code, out.String())
	}
	if ctrl, err := agent.LoadControl(p.ControlFile()); err != nil || ctrl.URL != wantURL || ctrl.Audience != "custom.aud" {
		t.Fatalf("second install overwrote control.json: %+v %v", ctrl, err)
	}

	// Uninstall removes /etc/nodes-agent completely.
	out.Reset()
	if code := run([]string{"uninstall"}, nil, &out, &out, p.Service); code != 0 {
		t.Fatalf("uninstall: %d %s", code, out.String())
	}
	if _, err := os.Stat(p.ConfigDir()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("uninstall left config dir behind: %v", err)
	}
}

// Ctrl-C while it waits for the other nodes says nothing about the agent.
func TestCtrlCBeforeTheVerdict(t *testing.T) {
	ctx, stop := context.WithCancel(t.Context())
	stop()
	var out bytes.Buffer
	err := verdict(ctx, time.Now(), &out, newPlace(t).Service)
	if err == nil || strings.Contains(out.String()+err.Error(), "NOT") || !strings.Contains(err.Error(), "goes on in the background") {
		t.Errorf("%v %s", err, out.String())
	}
}

// Ctrl-C at the prompt ends the program at once, and the terminal shows again what is typed.
func TestCtrlCAtThePrompt(t *testing.T) {
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Skip(err)
	}
	defer master.Close()
	fd := int(master.Fd())
	n, err := unix.IoctlGetInt(fd, unix.TIOCGPTN)
	if err == nil {
		err = unix.IoctlSetPointerInt(fd, unix.TIOCSPTLCK, 0)
	}
	if err != nil {
		t.Skip(err)
	}
	terminal, err := os.OpenFile("/dev/pts/"+strconv.Itoa(n), os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Skip(err)
	}
	defer terminal.Close()
	echo := func() bool {
		s, err := unix.IoctlGetTermios(int(terminal.Fd()), unix.TCGETS)
		return err == nil && s.Lflag&unix.ECHO != 0
	}
	if !echo() {
		t.Fatal("no echo before")
	}
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), atPrompt+"="+newPlace(t).Root)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = terminal, terminal, terminal
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	seen := ""
	for b := make([]byte, 1000); !strings.Contains(seen, "Join token"); {
		n, err := master.Read(b)
		if err != nil {
			t.Fatal(err)
		}
		seen += string(b[:n])
	}
	_, _ = master.Write([]byte("qits_no\x03"))
	ended := make(chan error, 1)
	go func() { ended <- cmd.Wait() }()
	select {
	case err := <-ended:
		if err == nil {
			t.Error("it ends well")
		}
	case <-time.After(3 * time.Second):
		_ = cmd.Process.Kill()
		<-ended
		t.Error("it goes on")
	}
	if !echo() {
		t.Error("the terminal has no echo any more")
	}
}
