package service

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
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
	if want := []string{"daemon-reload", "enable nodes-agent.service", "restart nodes-agent.service"}; !slices.Equal(calls, want) {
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
	_ = os.Symlink("private/nodes-agent", filepath.Join(root, "var/lib/nodes-agent"))

	fail = errors.New("no")
	if err := s.Uninstall(); err == nil || !s.Installed() {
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
	if strings.Count(text, "=+") != 1 || !strings.Contains(text, "\nExecStartPre=+/usr/local/bin/nodes-agent limit\n") {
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
		{"no tunnel device any more", "dev/net", []string{"disable --now nodes-agent.service", "revert nodes-agent.service", "daemon-reload"}},
		{"systemd is off, as in a WSL2", "run/systemd", nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			root := t.TempDir()
			for _, dir := range []string{"dev/net", "run/systemd/system", wants, "usr/local/bin", "var/lib/private/nodes-agent"} {
				if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			for _, file := range []string{"dev/net/tun", "etc/systemd/system/nodes-agent.service", "usr/local/bin/nodes-agent", "var/lib/private/nodes-agent/state.json",
				"usr/local/bin/nodes-agent.old", "usr/local/bin/nodes-agent.new", "etc/systemd/system/nodes-agent.service.old", "etc/systemd/system/nodes-agent.service.new"} {
				if err := os.WriteFile(filepath.Join(root, file), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			link := filepath.Join(root, wants, "nodes-agent.service")
			if err := os.Symlink("/etc/systemd/system/nodes-agent.service", link); err != nil {
				t.Fatal(err)
			}
			if err := os.RemoveAll(filepath.Join(root, c.lost)); err != nil {
				t.Fatal(err)
			}
			var calls []string
			s := Service{Root: root, Systemctl: func(args ...string) error {
				calls = append(calls, strings.Join(args, " "))
				if args[0] == "disable" {
					return os.Remove(link)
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
