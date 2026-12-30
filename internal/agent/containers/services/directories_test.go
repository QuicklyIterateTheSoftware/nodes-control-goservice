package services

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
)

func TestResolveServiceUser(t *testing.T) {
	cases := []struct {
		name           string
		specUser       string
		imageUser      string
		wantUID        int
		wantGID        int
		wantOK         bool
		wantNonNumeric string
	}{
		{"both empty", "", "", 0, 0, false, ""},
		{"root", "root", "", 0, 0, false, ""},
		{"root:root", "root:root", "", 0, 0, false, ""},
		{"root:0", "root:0", "", 0, 0, false, ""},
		{"0", "0", "", 0, 0, false, ""},
		{"0:0", "0:0", "", 0, 0, false, ""},
		{"spec uid only", "1000", "2000:2000", 1000, 0, true, ""},
		{"spec uid:gid", "1000:1001", "2000:2000", 1000, 1001, true, ""},
		{"image fallback uid:gid", "", "1000:1000", 1000, 1000, true, ""},
		{"image fallback uid only", "", "1000", 1000, 0, true, ""},
		{"0:1000 non-zero gid", "0:1000", "", 0, 1000, true, ""},
		{"non-numeric user", "postgres", "", 0, 0, false, "postgres"},
		{"non-numeric group", "1000:staff", "", 0, 0, false, "1000:staff"},
		{"image non-numeric", "", "nginx", 0, 0, false, "nginx"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			uid, gid, ok, nonNumeric := resolveServiceUser(tc.specUser, tc.imageUser)
			if uid != tc.wantUID || gid != tc.wantGID || ok != tc.wantOK || nonNumeric != tc.wantNonNumeric {
				t.Errorf("got (%d, %d, %v, %q), want (%d, %d, %v, %q)", uid, gid, ok, nonNumeric, tc.wantUID, tc.wantGID, tc.wantOK, tc.wantNonNumeric)
			}
		})
	}
}

func TestEnsureServiceDirectory(t *testing.T) {
	// Verify modes are applied even under restrictive UMask=0077 (matching nodes-agent-docker.service).
	oldMask := syscall.Umask(0o077)
	defer syscall.Umask(oldMask)

	srv := filepath.Join(t.TempDir(), "srv")
	if err := os.Mkdir(srv, 0o755); err != nil {
		t.Fatal(err)
	}

	type chownCall struct{ uid, gid int }
	var calls []chownCall
	fakeChown := func(_, uid, gid int) error {
		calls = append(calls, chownCall{uid, gid})
		return nil
	}

	// First call creates parents (0755) and leaf (0750) and calls fchown once.
	created, err := ensureServiceDirectory(srv, "/srv/qits/my-comp/data", 1000, 1001, true, fakeChown)
	if err != nil || !created {
		t.Fatalf("first ensure: created=%v err=%v", created, err)
	}
	if len(calls) != 1 || calls[0] != (chownCall{1000, 1001}) {
		t.Fatalf("expected 1 chown call to 1000:1001, got %+v", calls)
	}
	for _, check := range []struct {
		rel  string
		want os.FileMode
	}{
		{"qits", 0o755},
		{"qits/my-comp", 0o755},
		{"qits/my-comp/data", 0o750},
	} {
		info, err := os.Stat(filepath.Join(srv, check.rel))
		if err != nil {
			t.Fatalf("stat %s: %v", check.rel, err)
		}
		if got := info.Mode().Perm(); got != check.want {
			t.Errorf("%s mode = %04o, want %04o", check.rel, got, check.want)
		}
	}

	// Modify leaf permissions and call again: existing leaf must NOT be chowned or chmodded.
	leafPath := filepath.Join(srv, "qits/my-comp/data")
	if err := os.Chmod(leafPath, 0o700); err != nil {
		t.Fatal(err)
	}
	created, err = ensureServiceDirectory(srv, "/srv/qits/my-comp/data", 2000, 2000, true, fakeChown)
	if err != nil || created {
		t.Fatalf("second ensure: created=%v err=%v", created, err)
	}
	if len(calls) != 1 {
		t.Fatalf("existing directory was chowned again: %+v", calls)
	}
	info, err := os.Stat(leafPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o700 {
		t.Errorf("existing leaf mode changed to %04o, want 0700", info.Mode().Perm())
	}
}

func TestEnsureServiceDirectoryRefusesSymlinksAndFiles(t *testing.T) {
	noopChown := func(_, _, _ int) error { return nil }

	t.Run("srv root is symlink", func(t *testing.T) {
		base := t.TempDir()
		realDir := filepath.Join(base, "real")
		if err := os.Mkdir(realDir, 0o755); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(base, "srv")
		if err := os.Symlink(realDir, link); err != nil {
			t.Fatal(err)
		}
		if _, err := ensureServiceDirectory(link, "/srv/proj/comp/data", 0, 0, false, noopChown); err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("expected symlink refusal, got %v", err)
		}
	})

	t.Run("project segment is symlink", func(t *testing.T) {
		base := t.TempDir()
		srv := filepath.Join(base, "srv")
		if err := os.Mkdir(srv, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(base, filepath.Join(srv, "proj")); err != nil {
			t.Fatal(err)
		}
		if _, err := ensureServiceDirectory(srv, "/srv/proj/comp/data", 0, 0, false, noopChown); err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("expected symlink refusal, got %v", err)
		}
	})

	t.Run("leaf segment is symlink", func(t *testing.T) {
		base := t.TempDir()
		srv := filepath.Join(base, "srv")
		if err := os.MkdirAll(filepath.Join(srv, "proj/comp"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(base, filepath.Join(srv, "proj/comp/data")); err != nil {
			t.Fatal(err)
		}
		if _, err := ensureServiceDirectory(srv, "/srv/proj/comp/data", 0, 0, false, noopChown); err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("expected symlink refusal, got %v", err)
		}
	})

	t.Run("component segment is regular file", func(t *testing.T) {
		base := t.TempDir()
		srv := filepath.Join(base, "srv")
		if err := os.MkdirAll(filepath.Join(srv, "proj"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(srv, "proj/comp"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := ensureServiceDirectory(srv, "/srv/proj/comp/data", 0, 0, false, noopChown); err == nil || !strings.Contains(err.Error(), "no directory") {
			t.Fatalf("expected non-directory refusal, got %v", err)
		}
	})

	t.Run("invalid paths", func(t *testing.T) {
		srv := t.TempDir()
		for _, bad := range []string{"/etc/foo/bar", "/srv/proj", "/srv/proj/comp", "/srv/proj/comp/a/b", "/srv/proj/../data"} {
			if _, err := ensureServiceDirectory(srv, bad, 0, 0, false, noopChown); err == nil {
				t.Errorf("expected refusal for %q", bad)
			}
		}
	})
}

func TestDeployServiceWithDirectories(t *testing.T) {
	srv := filepath.Join(t.TempDir(), "srv")
	if err := os.Mkdir(srv, 0o755); err != nil {
		t.Fatal(err)
	}
	var chowned [][2]int
	w := silence(t)
	w.srvRoot = srv
	w.fchown = func(_, uid, gid int) error {
		chowned = append(chowned, [2]int{uid, gid})
		return nil
	}
	w.start()
	w.tell()

	first := of(one, 1, "app:1")
	first.Definition.User = "1000:1001"
	first.Definition.Project = "qits"
	first.Definition.Component = "demo"
	first.Definition.Directories = []control.ServiceDirectory{
		{Name: "data", Source: "/srv/qits/demo/data", Path: "/var/lib/app", ReadOnly: false, Shared: false},
		{Name: "cache", Source: "/srv/qits/demo/cache", Path: "/var/cache/app", ReadOnly: false, Shared: false, Cache: true},
	}
	w.runs(first)

	// Directories created on disk and chowned once each to 1000:1001.
	if info, err := os.Stat(filepath.Join(srv, "qits/demo/data")); err != nil || !info.IsDir() {
		t.Fatalf("directory not created: %v", err)
	}
	if _, err := os.Stat(filepath.Join(srv, "qits/demo/data/CACHEDIR.TAG")); !os.IsNotExist(err) {
		t.Fatalf("non-cache directory should not have CACHEDIR.TAG: %v", err)
	}
	rawTag, err := os.ReadFile(filepath.Join(srv, "qits/demo/cache/CACHEDIR.TAG"))
	if err != nil || !strings.HasPrefix(string(rawTag), "Signature: 8a477f597d28d172789f06886806bc55\n") {
		t.Fatalf("cache directory missing CACHEDIR.TAG: %v %q", err, rawTag)
	}
	// Both directories and the cache dir's CACHEDIR.TAG are chowned to 1000:1001.
	if len(chowned) != 3 || chowned[0] != [2]int{1000, 1001} || chowned[1] != [2]int{1000, 1001} || chowned[2] != [2]int{1000, 1001} {
		t.Fatalf("unexpected chown calls: %+v", chowned)
	}

	// Service pinned to acting manager and mounts bind /srv/qits/demo/data -> /var/lib/app and /srv/qits/demo/cache -> /var/cache/app.
	sp := w.spec("dev-one")
	if len(sp.TaskTemplate.ContainerSpec.Mounts) != 2 {
		t.Fatalf("expected 2 mounts, got %+v", sp.TaskTemplate.ContainerSpec.Mounts)
	}
	m := sp.TaskTemplate.ContainerSpec.Mounts[0]
	if m.Type != "bind" || m.Source != "/srv/qits/demo/data" || m.Target != "/var/lib/app" || m.ReadOnly {
		t.Fatalf("unexpected mount: %+v", m)
	}
	if c := constraints(w.service("dev-one")); len(c) != 1 || !strings.HasPrefix(c[0], "node.id==") {
		t.Fatalf("expected node placement constraint, got %v", c)
	}

	// Live mounts report the bind mounts.
	if live := w.report(one).Live; live == nil || len(live.Mounts) != 2 || live.Mounts[0].Type != "bind" || live.Mounts[0].Source != "/srv/qits/demo/data" {
		t.Fatalf("unexpected live mounts: %+v", live)
	}
}
