package statefile_test

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/statefile"
)

// Root writes and reads in a directory of the service's user, who can put anything there.
func TestNoLinkIsFollowed(t *testing.T) {
	top := t.TempDir()
	victim, dir := filepath.Join(top, "victim"), filepath.Join(top, "state")
	path := filepath.Join(dir, "state.json")
	_ = os.Mkdir(dir, 0o700)
	_ = os.WriteFile(victim, []byte("secret"), 0o600)
	for _, target := range []string{victim, filepath.Join(top, "new")} {
		_ = os.Remove(path)
		_ = os.Symlink(target, path+statefile.TempSuffix)
		if err := statefile.Write(path, []byte("one"), []byte("two")); err != nil {
			t.Errorf("a link in the way: %v", err)
		}
		if raw, _ := os.ReadFile(victim); string(raw) != "secret" {
			t.Fatalf("written through the link: %q", raw)
		}
		if _, err := os.Stat(filepath.Join(top, "new")); err == nil {
			t.Error("made through the link")
		}
		if raw, err := statefile.Read(path, 100); err != nil || string(raw) != "onetwo" {
			t.Errorf("%q %v", raw, err)
		}
	}

	_ = os.Remove(path)
	_ = os.Symlink(victim, path)
	if raw, err := statefile.Read(path, 100); err == nil {
		t.Errorf("read through the link: %q", raw)
	}
	if err := statefile.Write(path, []byte("x")); err != nil {
		t.Error(err)
	}
	if info, _ := os.Lstat(path); !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		t.Errorf("%s", info.Mode())
	}
	if _, err := statefile.Read(path, 0); err == nil {
		t.Error("a file over the limit is read")
	}

	_ = os.Remove(path)
	_ = syscall.Mkfifo(path, 0o600)
	done := make(chan error, 1)
	go func() { _, err := statefile.Read(path, 100); done <- err }()
	select {
	case err := <-done:
		if err == nil {
			t.Error("a pipe is read")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("it waits at a pipe")
	}
}
