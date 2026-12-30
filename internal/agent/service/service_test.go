package service

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func tree(t *testing.T, root string) (files []string) {
	t.Helper()
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			files = append(files, strings.TrimPrefix(p, root))
		}
		return err
	})
	return files
}

func TestInstallAndUninstall(t *testing.T) {
	root := t.TempDir()
	for _, dir := range []string{"dev/net", "run/systemd/system", "etc/systemd/system", "usr/local/bin", "var/lib/private/another-service"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	program := filepath.Join(t.TempDir(), "nodes-agent")
	_ = os.WriteFile(program, []byte("one"), 0o700)
	_ = os.WriteFile(filepath.Join(root, "etc/systemd/system/other.service"), nil, 0o600)
	s0 := Service{Root: root}
	if err := s0.Possible(); err == nil || !strings.Contains(err.Error(), "tunnel device") {
		t.Errorf("a machine without /dev/net/tun: %v", err)
	}
	_ = os.WriteFile(filepath.Join(root, "dev/net/tun"), nil, 0o600)
	before := tree(t, root)
	var calls []string
	var fail error
	s := Service{Root: root, Systemctl: func(args ...string) error { calls = append(calls, strings.Join(args, " ")); return fail }}

	if err := s.Possible(); err != nil {
		t.Error(err)
	}
	if err := (Service{Root: t.TempDir(), WSL2: true}).Possible(); err == nil || !strings.Contains(err.Error(), "/etc/wsl.conf") {
		t.Errorf("a WSL2 without systemd: %v", err)
	}
	if err := (Service{Root: t.TempDir()}).Possible(); err == nil {
		t.Error("a machine without systemd is taken")
	}
	if err := s.Uninstall(); err != nil {
		t.Errorf("nothing to uninstall: %v", err)
	}
	calls = nil
	if err := s.Stop(); err != nil || len(calls) > 0 {
		t.Errorf("nothing to stop: %v, %q", err, calls)
	}
	if err := os.MkdirAll(s.StateDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(s.StateDir(), "state.json"), []byte("{}"), 0o600)
	if err := s.Install(program); err != nil {
		t.Fatal(err)
	}
	if want := []string{"daemon-reload", "enable nodes-agent.service", "restart nodes-agent.service",
		"daemon-reload", "enable nodes-agent-docker.service", "restart nodes-agent-docker.service",
		"stop nodes-agent-update-trial.service", "daemon-reload", "start nodes-agent-update-trial.service", "daemon-reload", "restart --no-block nodes-agent-update.service"}; !slices.Equal(calls, want) {
		t.Errorf("%q", calls)
	}
	if info, err := os.Stat(s.Binary()); err != nil || info.Mode().Perm() != 0o755 {
		t.Errorf("%v, %v", info, err)
	}
	if err := s.Install(s.Binary()); err != nil { // by the installed program itself
		t.Error(err)
	}
	if raw, _ := os.ReadFile(s.Binary()); string(raw) != "one" {
		t.Errorf("the program is %q", raw)
	}
	calls = nil
	if err := s.Limit(256); err != nil || calls[0] != "set-property --runtime nodes-agent.service MemoryMax=256M" {
		t.Errorf("%q, %v", calls, err)
	}
	_ = os.MkdirAll(filepath.Join(root, "run/systemd/system.control/nodes-agent.service.d"), 0o755)
	_ = os.WriteFile(filepath.Join(root, "run/systemd/system.control/nodes-agent.service.d/50-MemoryMax.conf"), nil, 0o600)
	_ = os.MkdirAll(s.RuntimeDir(), 0o700)
	_ = os.WriteFile(filepath.Join(s.RuntimeDir(), "status.json"), nil, 0o600)
	for _, dir := range []string{s.DockerStateDir(), s.DockerRuntimeDir(), s.ConfigDir()} {
		_ = os.MkdirAll(dir, 0o700)
		_ = os.WriteFile(filepath.Join(dir, "x"), nil, 0o600)
	}
	_ = os.Symlink("private/nodes-agent", filepath.Join(root, "var/lib/nodes-agent"))
	for _, p := range []string{s.dockerUnitFile() + ".old", s.dockerUnitFile() + ".absent"} { // what the runner keeps
		_ = os.WriteFile(p, nil, 0o600)
	}

	fail = errors.New("no")
	if err := s.Uninstall(); err == nil || !s.Installed() || !s.DockerInstalled() {
		t.Error("a service that does not stop is taken apart")
	}
	fail = nil
	if err := s.Uninstall(); err != nil {
		t.Error(err)
	}
	if after := tree(t, root); !slices.Equal(after, before) {
		t.Errorf("left behind: %q, before %q", after, before)
	}
}

// The routes go before anything is written, and come back only when that worked.
func TestUseOff(t *testing.T) {
	root := t.TempDir()
	var calls []string
	s := Service{Root: root, Systemctl: func(args ...string) error { calls = append(calls, strings.Join(args, " ")); return nil }}
	forget := func(err error) func(string) error {
		return func(dir string) error {
			calls = append(calls, "forget")
			if dir != s.StateDir() {
				t.Error(dir)
			}
			return err
		}
	}
	if _, err := s.UseOff(forget(nil)); err == nil || calls != nil {
		t.Errorf("without a service: %q", calls)
	}
	if err := write(s.unitFile(), strings.NewReader(""), 0o644); err != nil {
		t.Fatal(err)
	}
	for was, starts := range map[string]bool{"active": true, "activating": true, "failed": true, "inactive": false} {
		calls = nil
		s.Systemctl = func(args ...string) error {
			calls = append(calls, strings.Join(args, " "))
			if args[0] == "is-active" && was != "active" {
				return errors.New("systemctl is-active nodes-agent.service: exit status 3: " + was)
			}
			return nil
		}
		want := []string{"is-active nodes-agent.service", "stop nodes-agent.service", "forget"}
		if starts {
			want = append(want, "restart nodes-agent.service")
		}
		if started, err := s.UseOff(forget(nil)); err != nil || started != starts || !slices.Equal(calls, want) {
			t.Errorf("%s: %v, %v, %q", was, started, err, calls)
		}
	}
	calls = nil
	if _, err := s.UseOff(forget(errors.New("a full disk"))); err == nil || !slices.Equal(calls, []string{"is-active nodes-agent.service", "stop nodes-agent.service", "forget"}) {
		t.Errorf("%v, %q", err, calls)
	}
}

func TestNotify(t *testing.T) {
	path := filepath.Join(t.TempDir(), "notify")
	t.Setenv("NOTIFY_SOCKET", path)
	if Notify(true) {
		t.Error("nobody listens")
	}
	c, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: path, Net: "unixgram"})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	buf := make([]byte, 100)
	for watch, want := range map[bool]string{true: "WATCHDOG_USEC=30000000\nWATCHDOG=1", false: "WATCHDOG_USEC=0"} {
		if !Notify(watch) {
			t.Error("it was not told")
		}
		if n, err := c.Read(buf); err != nil || string(buf[:n]) != want {
			t.Errorf("%q, %v", buf[:n], err)
		}
	}
	t.Setenv("NOTIFY_SOCKET", "") // the unit of before
	if Notify(true) {
		t.Error("without a watchdog")
	}
}

// A program that does not ask for the watchdog has none: after a way back, the old one may run in this unit.
func TestTheUnitHasNoWatchdogOfItsOwn(t *testing.T) {
	text := "\n" + string(unit)
	if strings.Contains(text, "\nWatchdogSec") || !strings.Contains(text, "\nNotifyAccess=main\n") {
		t.Error(text)
	}
}

// TestTheProgramOfTheTrial is no test: docs/trials/node-trial.sh runs it as a service.
func TestTheProgramOfTheTrial(t *testing.T) {
	mode := os.Getenv("NODES_TRIAL")
	if mode == "" {
		t.Skip("docs/trials/node-trial.sh runs this under a real systemd")
	}
	if mode == "once" { // the first start asks for the watchdog, the later ones are a program of before
		marker := filepath.Join(os.Getenv("STATE_DIRECTORY"), "started")
		if _, err := os.Stat(marker); err == nil {
			mode = "silent"
		} else if err := os.WriteFile(marker, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if mode == "ended" { // the last route is gone: nothing is said after that
		Notify(true)
		time.Sleep(time.Second)
		Notify(false)
		mode = "silent"
	}
	for {
		if mode != "silent" {
			Notify(true)
		}
		time.Sleep(Watchdog / 3)
	}
}

// The rights of the service: more than these need a reason.
func TestTheUnitHasOneRight(t *testing.T) {
	text := "\n" + string(unit)
	for _, line := range []string{
		"DynamicUser=yes", "AmbientCapabilities=CAP_NET_ADMIN", "CapabilityBoundingSet=CAP_NET_ADMIN", "NoNewPrivileges=yes", "DevicePolicy=closed",
		"DeviceAllow=/dev/net/tun rw", "ProtectSystem=strict", "StateDirectoryMode=0700", "Restart=always", "ProtectKernelTunables=yes",
	} {
		if strings.Count(text, "\n"+line+"\n") != 1 {
			t.Errorf("without %s", line)
		}
	}
	if strings.Count(text, "=+") != 1 || !strings.Contains(text, "\nExecStartPre=+/usr/local/bin/nodes-agent limit\n") ||
		strings.Count(text, "=-+") != 1 || !strings.Contains(text, "\nExecStartPre=-+/usr/local/bin/nodes-agent update --install\n") || strings.Count(text, "\nExecStart") != 3 {
		t.Error("another command as root")
	}
}

// Taking it off has to work on each machine that has it, whatever has become of the machine since.
func TestUninstallAlwaysWorks(t *testing.T) {
	const wants = "etc/systemd/system/multi-user.target.wants"
	for _, c := range []struct {
		name string
		lost string
		want []string
	}{
		{"no tunnel device any more", "dev/net", []string{"disable --now nodes-agent-update.service", "revert nodes-agent-update.service", "disable --now nodes-agent.service", "revert nodes-agent.service",
			"stop nodes-agent-update-install.service", "reset-failed nodes-agent-update-install.service",
			"disable --now nodes-agent-docker.service", "revert nodes-agent-docker.service", "daemon-reload"}},
		{"systemd is off, as in a WSL2", "run/systemd", nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			root := t.TempDir()
			for _, dir := range []string{"dev/net", "run/systemd/system", wants, "usr/local/bin", "var/lib/private/nodes-agent", "var/lib/nodes-agent-docker", "var/lib/nodes-agent-update", "etc/nodes-agent"} {
				if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			for _, file := range []string{"dev/net/tun", "etc/systemd/system/nodes-agent.service", "usr/local/bin/nodes-agent", "var/lib/private/nodes-agent/state.json",
				"etc/nodes-agent/control.json",
				"etc/systemd/system/nodes-agent-docker.service", "var/lib/nodes-agent-docker/sealing.key",
				"usr/local/bin/nodes-agent.old", "usr/local/bin/nodes-agent.new", "usr/local/bin/nodes-agent.swap", "etc/systemd/system/nodes-agent.service.old", "etc/systemd/system/nodes-agent.service.new",
				"etc/systemd/system/nodes-agent-docker.service.old", "etc/systemd/system/nodes-agent-docker.service.absent",
				"etc/systemd/system/nodes-agent-update.service", "var/lib/nodes-agent-update/nodes-agent", "var/lib/nodes-agent-update/state.json", "var/lib/nodes-agent-update/lock", "etc/systemd/system/nodes-agent-update-trial.service",
				"usr/local/bin/nodes-agent.back", "usr/local/bin/nodes-agent.tmp", "etc/systemd/system/nodes-agent.service.back", "etc/systemd/system/nodes-agent-docker.service.back"} {
				if err := os.WriteFile(filepath.Join(root, file), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			link := func(unit string) string { return filepath.Join(root, wants, unit) }
			for _, unit := range []string{Unit, DockerUnit, UpdateUnit} {
				if err := os.Symlink("/etc/systemd/system/"+unit, link(unit)); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.RemoveAll(filepath.Join(root, c.lost)); err != nil {
				t.Fatal(err)
			}
			var calls []string
			s := Service{Root: root, Systemctl: func(args ...string) error {
				calls = append(calls, strings.Join(args, " "))
				if args[0] == "disable" {
					return os.Remove(link(args[2]))
				}
				if c.want == nil {
					return errors.New("System has not been booted with systemd as init system")
				}
				return nil
			}}
			if err := s.Uninstall(); err != nil {
				t.Error(err)
			}
			if !slices.Equal(calls, c.want) {
				t.Errorf("systemctl %q", calls)
			}
			for _, left := range tree(t, root) {
				if strings.Contains(left, "nodes-agent") {
					t.Errorf("left behind: %s", left)
				}
			}
		})
	}
}

// What it may do, being root: more than this needs a reason. And neither unit may stop with the other.
func TestTheRightsOfTheDockerUnit(t *testing.T) {
	text := "\n" + string(DockerUnitFile())
	for _, line := range []string{
		"CapabilityBoundingSet=CAP_DAC_READ_SEARCH CAP_CHOWN", "NoNewPrivileges=yes", "DevicePolicy=closed", "ProtectSystem=strict", "ProtectHome=yes", "PrivateTmp=yes",
		"RestrictAddressFamilies=AF_INET AF_INET6 AF_UNIX", "MemoryMax=128M", "Environment=GOMEMLIMIT=96MiB", "Restart=always", "RestartSec=2", "StartLimitIntervalSec=0",
		"StateDirectory=nodes-agent-docker", "StateDirectoryMode=0700", "RuntimeDirectory=nodes-agent-docker", "RuntimeDirectoryMode=0700",
		"ConfigurationDirectory=nodes-agent", "ConfigurationDirectoryMode=0700", "ReadWritePaths=/etc/nodes-agent /srv",
		"After=network.target docker.service nodes-agent.service", "ExecStart=/usr/local/bin/nodes-agent docker",
	} {
		if strings.Count(text, "\n"+line+"\n") != 1 {
			t.Errorf("without %s", line)
		}
	}
	for _, not := range []string{"\nDeviceAllow", "\nPrivateDevices", "\nAmbientCapabilities", "=+", "\nUser="} {
		if strings.Contains(text, not) {
			t.Errorf("with %q", not)
		}
	}
	if strings.Count(text, "\nCapabilityBoundingSet") != 1 || strings.Count(text, "\nExec") != 1 || strings.Count(text, "\nReadWritePaths") != 1 {
		t.Error("more capabilities, another command, or another write path")
	}
	// Verify Install creates /srv (0755) so ProtectSystem=strict + ReadWritePaths=/srv starts on a fresh host.
	root := t.TempDir()
	for _, dir := range []string{"run/systemd/system", "usr/local/bin"} {
		_ = os.MkdirAll(filepath.Join(root, dir), 0o755)
	}
	program := filepath.Join(t.TempDir(), "nodes-agent")
	_ = os.WriteFile(program, []byte("bin"), 0o755)
	if err := (Service{Root: root, Systemctl: func(...string) error { return nil }}).Install(program); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if info, err := os.Stat(filepath.Join(root, "srv")); err != nil || !info.IsDir() {
		t.Fatalf("/srv not created on Install: %v", err)
	}
	for _, unit := range []string{string(UnitFile()), text, string(UpdateUnitFile())} {
		for _, bound := range []string{"Requires", "Requisite", "BindsTo", "PartOf", "Upholds", "Conflicts", "Wants=", "PropagatesStopTo", "StopPropagatedFrom", "JoinsNamespaceOf"} {
			if strings.Contains(unit, "\n"+bound) {
				t.Errorf("one unit depends on the other: %s", bound)
			}
		}
	}
}

// The deployed runner of qits-system compares and replaces this file: a change of it restarts the tunnels of every node.
// The last one: for the start of the third unit, and the limit of the start (nodes-17).
func TestTheFirstUnitStays(t *testing.T) {
	if sum := fmt.Sprintf("%x", sha256.Sum256(UnitFile())); sum != "f587e007267ffea83b7eeaf71c5b2462fdd1f495ba42b606417db32badce2666" {
		t.Errorf("the unit of the tunnels is another one: %s", sum)
	}
}

// The tunnels never suffer from what goes wrong with the second unit.
func TestAFailureOfTheSecondUnit(t *testing.T) {
	root := t.TempDir()
	for _, dir := range []string{"run/systemd/system", "usr/local/bin"} {
		_ = os.MkdirAll(filepath.Join(root, dir), 0o755)
	}
	program := filepath.Join(t.TempDir(), "nodes-agent")
	_ = os.WriteFile(program, []byte("one"), 0o700)
	var calls, warnings []string
	bad := ""
	s := Service{Root: root, Warn: func(err error) { warnings = append(warnings, err.Error()) }, Systemctl: func(args ...string) error {
		calls = append(calls, strings.Join(args, " "))
		if args[0] == bad && slices.Contains(args, DockerUnit) {
			return errors.New("no")
		}
		return nil
	}}
	for _, bad = range []string{"enable", "restart"} {
		calls, warnings = nil, nil
		if err := s.Install(program); err != nil || len(warnings) != 1 || !slices.Contains(calls, "restart nodes-agent.service") || !s.Installed() {
			t.Errorf("%s fails: %v, %q, %q", bad, err, warnings, calls)
		}
	}
	// Its file cannot be written.
	_ = os.Remove(s.dockerUnitFile())
	_ = os.MkdirAll(filepath.Join(s.dockerUnitFile(), "x"), 0o755)
	bad, warnings = "", nil
	if err := s.Install(program); err != nil || len(warnings) != 1 {
		t.Errorf("no file: %v, %q", err, warnings)
	}
	warnings = nil
	if _, err := s.Backup(); err != nil || len(warnings) != 1 {
		t.Errorf("a backup without it: %v, %q", err, warnings)
	}
	_ = os.RemoveAll(s.dockerUnitFile())

	// The backup has both, and puts both back.
	_ = s.Install(program)
	_ = os.WriteFile(s.dockerUnitFile(), []byte("the unit before"), 0o600)
	restore, err := s.Backup()
	if err != nil {
		t.Fatal(err)
	}
	_ = s.Install(program)
	bad, calls, warnings = "restart", nil, nil
	if err := restore(); err != nil || len(warnings) != 1 {
		t.Errorf("%v, %q", err, warnings)
	}
	if raw, _ := os.ReadFile(s.dockerUnitFile()); string(raw) != "the unit before" {
		t.Errorf("it is %q", raw)
	}
	if want := []string{"daemon-reload", "restart nodes-agent.service", "daemon-reload", "restart nodes-agent-docker.service"}; !slices.Equal(calls, want) {
		t.Errorf("%q", calls)
	}
	_ = os.Remove(s.dockerUnitFile())
	restore, _ = s.Backup()
	calls = nil
	if err := restore(); err != nil || slices.Contains(calls, "restart nodes-agent-docker.service") {
		t.Errorf("one that was not there: %v, %q", err, calls)
	}

	// It does not stop: the tunnels are gone, and the program is there to try again.
	_ = s.Install(program)
	_ = os.MkdirAll(s.DockerStateDir(), 0o700)
	bad = "disable"
	if err := s.Uninstall(); err == nil || s.Installed() || !s.DockerInstalled() {
		t.Errorf("%v, installed: %t, the second: %t", err, s.Installed(), s.DockerInstalled())
	}
	for _, p := range []string{s.Binary(), s.DockerStateDir()} {
		if _, err := os.Stat(p); err != nil {
			t.Error(err)
		}
	}
	bad = ""
	if err := s.Uninstall(); err != nil || s.DockerInstalled() {
		t.Error(err)
	}
	if _, err := os.Stat(s.Binary()); err == nil {
		t.Error("the program is left")
	}
}

func TestBackupRestoresOrRemovesControlFile(t *testing.T) {
	root := t.TempDir()
	for _, dir := range []string{"run/systemd/system", "usr/local/bin"} {
		_ = os.MkdirAll(filepath.Join(root, dir), 0o755)
	}
	program := filepath.Join(t.TempDir(), "nodes-agent")
	_ = os.WriteFile(program, []byte("one"), 0o700)
	s := Service{Root: root, Systemctl: func(...string) error { return nil }}
	if err := s.Install(program); err != nil {
		t.Fatal(err)
	}

	// Case 1: control.json did not exist before Backup (pre-migration node); restore removes any newly written one.
	restore, err := s.Backup()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(s.ConfigDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.ControlFile(), []byte(`{"version":1,"url":"https://nodes.new.example"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := restore(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(s.ControlFile()); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("control.json was not removed on restore: %v", err)
	}

	// Case 2: control.json existed before Backup; restore puts back the original bytes.
	orig := `{"version":1,"url":"https://nodes.before.example"}`
	if err := os.WriteFile(s.ControlFile(), []byte(orig), 0o600); err != nil {
		t.Fatal(err)
	}
	restore, err = s.Backup()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.ControlFile(), []byte(`{"version":1,"url":"https://nodes.after.example"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := restore(); err != nil {
		t.Fatal(err)
	}
	if raw, err := os.ReadFile(s.ControlFile()); err != nil || string(raw) != orig {
		t.Errorf("control.json after restore: %q %v", raw, err)
	}
}
