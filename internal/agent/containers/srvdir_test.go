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
