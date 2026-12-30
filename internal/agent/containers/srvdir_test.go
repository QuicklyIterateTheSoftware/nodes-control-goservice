package containers

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

func TestEnsureDirectoryCacheTag(t *testing.T) {
	oldMask := syscall.Umask(0o077)
	defer syscall.Umask(oldMask)

	srv := filepath.Join(t.TempDir(), "srv")
	if err := os.Mkdir(srv, 0o755); err != nil {
		t.Fatal(err)
	}
	type chownCall struct {
		isDir bool
		uid   int
		gid   int
	}
	var chowned []chownCall
	tagPath := filepath.Join(srv, "qits/qits-release/go-cache", CacheDirTagName)
	fakeChown := func(fd, uid, gid int) error {
		var st unix.Stat_t
		if err := unix.Fstat(fd, &st); err != nil {
			t.Fatalf("fstat fd in fakeChown: %v", err)
		}
		isDir := st.Mode&unix.S_IFMT == unix.S_IFDIR
		if isDir {
			// CACHEDIR.TAG must already exist before the directory is chowned away from the agent.
			if _, err := os.Stat(tagPath); err != nil {
				t.Errorf("CACHEDIR.TAG missing when directory was chowned: %v", err)
			}
		}
		chowned = append(chowned, chownCall{isDir: isDir, uid: uid, gid: gid})
		return nil
	}

	created, err := EnsureDirectory(srv, "/srv/qits/qits-release/go-cache", 3, 3, true, 1000, 1000, true, true, fakeChown)
	if err != nil || !created {
		t.Fatalf("first ensure: created=%v err=%v", created, err)
	}
	wantChown := []chownCall{
		{isDir: false, uid: 1000, gid: 1000},
		{isDir: true, uid: 1000, gid: 1000},
	}
	if len(chowned) != len(wantChown) || chowned[0] != wantChown[0] || chowned[1] != wantChown[1] {
		t.Fatalf("expected chown calls %+v, got %+v", wantChown, chowned)
	}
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
	if len(chowned) != 2 {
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

func TestEnsureDirectoryCacheTagRecoversOnEACCES(t *testing.T) {
	srv := filepath.Join(t.TempDir(), "srv")
	existing := filepath.Join(srv, "qits/qits-workspaces/node-work/mirror/githost")
	if err := os.MkdirAll(existing, 0o755); err != nil {
		t.Fatal(err)
	}
	var origStat unix.Stat_t
	if err := unix.Stat(existing, &origStat); err != nil {
		t.Fatal(err)
	}
	origUID, origGID := int(origStat.Uid), int(origStat.Gid)

	// Simulate an existing directory owned by another UID where the first openat hits EACCES
	// until fchown temporarily grants ownership to the current process.
	prevOpenat := openatFunc
	t.Cleanup(func() { openatFunc = prevOpenat })

	dirOwnedBySelf := false
	openAttempts := 0
	openatFunc = func(dirfd int, path string, flags int, mode uint32) (int, error) {
		openAttempts++
		if !dirOwnedBySelf {
			return -1, unix.EACCES
		}
		return unix.Openat(dirfd, path, flags, mode)
	}

	type chownCall struct {
		isDir bool
		uid   int
		gid   int
	}
	var calls []chownCall
	fakeChown := func(fd, uid, gid int) error {
		var st unix.Stat_t
		if err := unix.Fstat(fd, &st); err != nil {
			t.Fatalf("fstat fd in fakeChown: %v", err)
		}
		isDir := st.Mode&unix.S_IFMT == unix.S_IFDIR
		if isDir {
			dirOwnedBySelf = len(calls) == 0 && uid == os.Getuid() && gid == os.Getgid()
		}
		calls = append(calls, chownCall{isDir: isDir, uid: uid, gid: gid})
		return nil
	}

	created, err := EnsureDirectory(srv, "/srv/qits/qits-workspaces/node-work/mirror/githost", 3, 0, true, 1000, 1000, true, true, fakeChown)
	if err != nil || created {
		t.Fatalf("ensure existing dir with EACCES: created=%v err=%v", created, err)
	}
	if openAttempts != 2 {
		t.Fatalf("openAttempts = %d, want 2", openAttempts)
	}
	want := []chownCall{
		{isDir: true, uid: os.Getuid(), gid: os.Getgid()},
		{isDir: false, uid: origUID, gid: origGID},
		{isDir: true, uid: origUID, gid: origGID},
	}
	if len(calls) != len(want) {
		t.Fatalf("chown calls = %+v, want %+v", calls, want)
	}
	for i := range want {
		if calls[i] != want[i] {
			t.Errorf("chown[%d] = %+v, want %+v", i, calls[i], want[i])
		}
	}
	tagPath := filepath.Join(existing, CacheDirTagName)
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
}

func TestReconcileDirectory(t *testing.T) {
	srv := filepath.Join(t.TempDir(), "srv")
	wsDir := filepath.Join(srv, "qits/qits-workspaces/node-work/workspaces")
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(wsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(wsDir, ".lock")
	if err := os.WriteFile(lockPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	gitconfigPath := filepath.Join(wsDir, ".fill.gitconfig")
	if err := os.WriteFile(gitconfigPath, []byte("[safe]\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	type chownCall struct {
		ino uint64
		uid int
		gid int
	}
	var calls []chownCall
	fakeChown := func(fd, uid, gid int) error {
		var st unix.Stat_t
		if err := unix.Fstat(fd, &st); err != nil {
			t.Fatalf("fstat fd in fakeChown: %v", err)
		}
		calls = append(calls, chownCall{ino: st.Ino, uid: uid, gid: gid})
		return nil
	}

	files := []string{".lock", ".fill.gitconfig", CacheDirTagName}
	if err := ReconcileDirectory(srv, "/srv/qits/qits-workspaces/node-work/workspaces", 3, 0, 1000, 1000, 0o755, 0o644, files, fakeChown); err != nil {
		t.Fatalf("ReconcileDirectory: %v", err)
	}

	info, err := os.Stat(wsDir)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o755 {
		t.Errorf("workspaces dir perm = %04o, want 0755", perm)
	}
	for _, p := range []string{lockPath, gitconfigPath} {
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if perm := fi.Mode().Perm(); perm != 0o644 {
			t.Errorf("%s perm = %04o, want 0644", p, perm)
		}
	}

	// Missing CACHEDIR.TAG was skipped; dir + .lock + .fill.gitconfig were chowned to 1000:1000.
	if len(calls) != 3 {
		t.Fatalf("expected 3 chown calls, got %+v", calls)
	}
	var wsSt, lockSt, gitSt unix.Stat_t
	_ = unix.Stat(wsDir, &wsSt)
	_ = unix.Stat(lockPath, &lockSt)
	_ = unix.Stat(gitconfigPath, &gitSt)
	want := []chownCall{
		{ino: wsSt.Ino, uid: 1000, gid: 1000},
		{ino: lockSt.Ino, uid: 1000, gid: 1000},
		{ino: gitSt.Ino, uid: 1000, gid: 1000},
	}
	for i := range want {
		if calls[i] != want[i] {
			t.Errorf("chown[%d] = %+v, want %+v", i, calls[i], want[i])
		}
	}

	// Symlink file inside workspaces/ is refused via O_NOFOLLOW without modifying target.
	victim := filepath.Join(t.TempDir(), "victim")
	if err := os.WriteFile(victim, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(lockPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, lockPath); err != nil {
		t.Fatal(err)
	}
	calls = nil
	err = ReconcileDirectory(srv, "/srv/qits/qits-workspaces/node-work/workspaces", 3, 0, 1000, 1000, 0o755, 0o644, files, fakeChown)
	if err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("expected symlink error for .lock, got %v", err)
	}
	if fi, err := os.Stat(victim); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("victim was modified: err=%v perm=%v", err, fi.Mode().Perm())
	}

	// Non-regular file (directory named .lock) is refused.
	if err := os.Remove(lockPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(lockPath, 0o755); err != nil {
		t.Fatal(err)
	}
	err = ReconcileDirectory(srv, "/srv/qits/qits-workspaces/node-work/workspaces", 3, 0, 1000, 1000, 0o755, 0o644, files, fakeChown)
	if err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("expected non-regular file error for .lock dir, got %v", err)
	}

	// Symlink directory in path is refused via O_NOFOLLOW.
	symSrv := filepath.Join(t.TempDir(), "srv")
	if err := os.MkdirAll(filepath.Join(symSrv, "qits/qits-workspaces/node-work"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(symSrv, "qits/qits-workspaces/node-work/workspaces")); err != nil {
		t.Fatal(err)
	}
	err = ReconcileDirectory(symSrv, "/srv/qits/qits-workspaces/node-work/workspaces", 3, 0, 1000, 1000, 0o755, 0o644, files, fakeChown)
	if err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("expected symlink error for workspaces dir, got %v", err)
	}
}
