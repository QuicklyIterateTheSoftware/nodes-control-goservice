package containers

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestEnsureDirectoryCacheTag(t *testing.T) {
	oldMask := syscall.Umask(0o077)
	defer syscall.Umask(oldMask)

	srv := filepath.Join(t.TempDir(), "srv")
	if err := os.Mkdir(srv, 0o755); err != nil {
		t.Fatal(err)
	}
	var chowned [][2]int
	fakeChown := func(_, uid, gid int) error {
		chowned = append(chowned, [2]int{uid, gid})
		return nil
	}

	created, err := EnsureDirectory(srv, "/srv/qits/qits-release/go-cache", 3, 3, true, 1000, 1000, true, true, fakeChown)
	if err != nil || !created {
		t.Fatalf("first ensure: created=%v err=%v", created, err)
	}
	if len(chowned) != 1 || chowned[0] != [2]int{1000, 1000} {
		t.Fatalf("expected 1 chown call, got %+v", chowned)
	}
	tagPath := filepath.Join(srv, "qits/qits-release/go-cache", CacheDirTagName)
	info, err := os.Stat(tagPath)
	if err != nil {
		t.Fatalf("stat CACHEDIR.TAG: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o644 {
		t.Errorf("CACHEDIR.TAG perm = %04o, want 0644", perm)
	}
	raw, err := os.ReadFile(tagPath)
	if err != nil || !strings.HasPrefix(string(raw), "Signature: 8a477f597d28d172789f06886806bc55\n") {
		t.Fatalf("unexpected CACHEDIR.TAG content: %v %q", err, raw)
	}

	// Existing CACHEDIR.TAG is never overwritten.
	custom := "Signature: 8a477f597d28d172789f06886806bc55\n# custom\n"
	if err := os.WriteFile(tagPath, []byte(custom), 0o644); err != nil {
		t.Fatal(err)
	}
	created, err = EnsureDirectory(srv, "/srv/qits/qits-release/go-cache", 3, 3, true, 2000, 2000, true, true, fakeChown)
	if err != nil || created {
		t.Fatalf("second ensure: created=%v err=%v", created, err)
	}
	if len(chowned) != 1 {
		t.Fatalf("existing dir chowned again: %+v", chowned)
	}
	if raw, err := os.ReadFile(tagPath); err != nil || string(raw) != custom {
		t.Errorf("existing CACHEDIR.TAG was modified: %v %q", err, raw)
	}

	// Symlink CACHEDIR.TAG is never followed (O_CREAT|O_EXCL|O_NOFOLLOW returns EEXIST).
	victim := filepath.Join(t.TempDir(), "victim")
	if err := os.WriteFile(victim, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(srv, "qits/qits-release/sym"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, filepath.Join(srv, "qits/qits-release/sym", CacheDirTagName)); err != nil {
		t.Fatal(err)
	}
	if _, err := EnsureDirectory(srv, "/srv/qits/qits-release/sym", 3, 3, true, 0, 0, false, true, fakeChown); err != nil {
		t.Fatalf("ensure with symlink tag: %v", err)
	}
	if raw, err := os.ReadFile(victim); err != nil || string(raw) != "keep" {
		t.Fatalf("symlink target was modified: %v %q", err, raw)
	}

	// create=false refuses missing directory, but writes CACHEDIR.TAG on existing directory.
	if _, err := EnsureDirectory(srv, "/srv/qits/qits-release/missing", 2, 0, false, 0, 0, false, true, fakeChown); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("expected missing error, got %v", err)
	}
	existing := filepath.Join(srv, "qits/qits-release/existing/sub")
	if err := os.MkdirAll(existing, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := EnsureDirectory(srv, "/srv/qits/qits-release/existing/sub", 2, 0, false, 0, 0, false, true, fakeChown); err != nil {
		t.Fatalf("existing create=false cache=true: %v", err)
	}
	if raw, err := os.ReadFile(filepath.Join(existing, CacheDirTagName)); err != nil || !strings.HasPrefix(string(raw), "Signature: 8a477f597d28d172789f06886806bc55\n") {
		t.Fatalf("cache tag not written on existing dir: %v %q", err, raw)
	}
}
