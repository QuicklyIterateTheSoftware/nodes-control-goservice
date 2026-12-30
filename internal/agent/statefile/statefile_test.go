package statefile_test

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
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

func TestWriteOnce(t *testing.T) {
	top := t.TempDir()
	dir := filepath.Join(top, "etc")
	path := filepath.Join(dir, "control.json")

	created, err := statefile.WriteOnce(path, []byte("first"))
	if err != nil || !created {
		t.Fatalf("first WriteOnce: created=%t err=%v", created, err)
	}
	if info, err := os.Stat(dir); err != nil || info.Mode().Perm() != 0o700 {
		t.Errorf("dir mode: %v %v", info, err)
	}
	if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		t.Errorf("file mode: %v %v", info, err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Errorf("leftover temp files: %v", entries)
	}

	// Second call must not overwrite.
	created, err = statefile.WriteOnce(path, []byte("second"))
	if err != nil || created {
		t.Fatalf("second WriteOnce: created=%t err=%v", created, err)
	}
	if raw, _ := os.ReadFile(path); string(raw) != "first" {
		t.Errorf("overwritten: %q", raw)
	}

	// Existing symlink at target (both to a victim and dangling) must not be followed or overwritten.
	victim := filepath.Join(top, "victim")
	_ = os.WriteFile(victim, []byte("secret"), 0o600)
	for _, target := range []string{victim, filepath.Join(top, "dangling")} {
		linkDir := t.TempDir()
		linkPath := filepath.Join(linkDir, "control.json")
		if err := os.Symlink(target, linkPath); err != nil {
			t.Fatal(err)
		}
		created, err := statefile.WriteOnce(linkPath, []byte("payload"))
		if err != nil || created {
			t.Errorf("symlink to %s: created=%t err=%v", target, created, err)
		}
		if raw, _ := os.ReadFile(victim); string(raw) != "secret" {
			t.Fatalf("wrote through symlink: %q", raw)
		}
		if _, err := os.Lstat(filepath.Join(top, "dangling")); err == nil {
			t.Error("created dangling symlink target")
		}
		if info, err := os.Lstat(linkPath); err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Errorf("symlink replaced: %v %v", info, err)
		}
		if entries, _ := os.ReadDir(linkDir); len(entries) != 1 {
			t.Errorf("leftover temp files: %v", entries)
		}
	}

	// Symlinked parent directory must be refused.
	realDir := filepath.Join(top, "real")
	_ = os.Mkdir(realDir, 0o700)
	symDir := filepath.Join(top, "symdir")
	if err := os.Symlink(realDir, symDir); err != nil {
		t.Fatal(err)
	}
	if created, err := statefile.WriteOnce(filepath.Join(symDir, "control.json"), []byte("x")); err == nil || created {
		t.Errorf("symlinked parent dir was accepted: created=%t err=%v", created, err)
	}
	if entries, _ := os.ReadDir(realDir); len(entries) != 0 {
		t.Errorf("wrote into symlinked dir: %v", entries)
	}
}

func TestWriteOnceConcurrent(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "etc")
	path := filepath.Join(dir, "control.json")
	const workers = 32
	start := make(chan struct{})
	var wins atomic.Int32
	var winner atomic.Value
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := range workers {
		wg.Go(func() {
			<-start
			payload := fmt.Sprintf(`{"version":1,"url":"https://nodes.worker-%02d.example"}`, i)
			created, err := statefile.WriteOnce(path, []byte(payload))
			if err != nil {
				errs <- err
				return
			}
			if created {
				wins.Add(1)
				winner.Store(payload)
			}
		})
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("concurrent WriteOnce error: %v", err)
	}
	if wins.Load() != 1 {
		t.Fatalf("expected exactly 1 creator, got %d", wins.Load())
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if want, _ := winner.Load().(string); string(got) != want {
		t.Errorf("file content %q does not match winner %q", got, want)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Errorf("leftover temp files: %v", entries)
	}
}

func TestWriteRuntime(t *testing.T) {
	top := t.TempDir()
	victim, dir := filepath.Join(top, "victim"), filepath.Join(top, "run")
	path := filepath.Join(dir, "status.json")
	_ = os.WriteFile(victim, []byte("secret"), 0o600)

	if err := statefile.WriteRuntime(path, []byte("one"), []byte("two")); err != nil {
		t.Fatalf("first WriteRuntime: %v", err)
	}
	if info, err := os.Stat(dir); err != nil || info.Mode().Perm() != 0o700 {
		t.Errorf("dir mode: %v %v", info, err)
	}
	if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		t.Errorf("file mode: %v %v", info, err)
	}
	if raw, err := statefile.Read(path, 100); err != nil || string(raw) != "onetwo" {
		t.Errorf("%q %v", raw, err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Errorf("leftover temp files: %v", entries)
	}

	// Symlinks at the temp path must not be followed.
	for _, target := range []string{victim, filepath.Join(top, "new")} {
		_ = os.Remove(path)
		_ = os.Symlink(target, path+statefile.TempSuffix)
		if err := statefile.WriteRuntime(path, []byte("three"), []byte("four")); err != nil {
			t.Errorf("a link in the way: %v", err)
		}
		if raw, _ := os.ReadFile(victim); string(raw) != "secret" {
			t.Fatalf("written through the link: %q", raw)
		}
		if _, err := os.Stat(filepath.Join(top, "new")); err == nil {
			t.Error("made through the link")
		}
		if raw, err := statefile.Read(path, 100); err != nil || string(raw) != "threefour" {
			t.Errorf("%q %v", raw, err)
		}
	}

	// Symlink at the target path is replaced with a regular 0o600 file without touching the victim.
	_ = os.Remove(path)
	_ = os.Symlink(victim, path)
	if err := statefile.WriteRuntime(path, []byte("five")); err != nil {
		t.Errorf("replace symlink: %v", err)
	}
	if raw, _ := os.ReadFile(victim); string(raw) != "secret" {
		t.Fatalf("victim overwritten: %q", raw)
	}
	if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		t.Errorf("replaced file mode: %v %v", info, err)
	}
	if raw, err := statefile.Read(path, 100); err != nil || string(raw) != "five" {
		t.Errorf("%q %v", raw, err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Errorf("leftover temp files: %v", entries)
	}
}
