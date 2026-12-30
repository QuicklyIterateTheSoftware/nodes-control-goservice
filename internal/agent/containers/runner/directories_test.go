package runner

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
)

const source = "/srv/qits/workspaces/17"

// with is a container with a directory.
func with(id string, d control.Directory) control.WantedContainer {
	c := wanted(id, 1)
	if d.Path = "/w"; d.Source == "" {
		d.Source = source
	}
	c.Spec.Directories = []control.Directory{d}
	return c
}

func (w *world) failsWith(id, text string) {
	w.t.Helper()
	w.reaches(id, control.StateFailed, w.want[id].Generation)
	if p := problem(w.report(id)); p != text {
		w.t.Errorf("%q, not %q", p, text)
	}
}

func TestDirectories(t *testing.T) {
	w := newWorld(t)
	w.d.SetDirectories(source)
	c := with(one, control.Directory{ReadOnly: true})
	c.Spec.Volumes = []control.Mount{{ID: vol, Name: "work", DockerName: "nodes-w", Path: "/work"}}
	w.ask(c)
	w.ask(with(two, control.Directory{})) // the same one, at the same time
	w.reaches(one, control.StateRunning, 1)
	w.reaches(two, control.StateRunning, 1)
	m := w.container(one).Config.HostConfig.Mounts
	if len(m) != 2 || m[1].Type != "bind" || m[1].Source != source || m[1].Target != "/w" || !m[1].ReadOnly || m[1].BindOptions != nil {
		t.Errorf("%+v", m)
	}
	if m := w.container(two).Config.HostConfig.Mounts; len(m) != 1 || m[0].ReadOnly {
		t.Errorf("%+v", m)
	}
	w.rests()
	w.r.mu.Lock()
	if m := w.r.items[one].mounts; !slices.Equal(m, []string{"nodes-w"}) {
		t.Errorf("its volumes are %q", m)
	}
	w.r.mu.Unlock()

	// Everything goes but the directory.
	before := w.d.Directories()
	w.change(one, func(c *control.WantedContainer) { c.Wanted = control.WantedEnded })
	w.carriedOut()
	delete(w.want, one)
	delete(w.want, two)
	w.removals = []control.Removal{{Kind: control.RemoveVolume, ID: vol}, {Kind: control.RemoveContainer, ID: two}}
	w.tell()
	w.carriedOut()
	if w.there(one) || w.there(two) || len(w.d.VolumeNames()) != 0 || !slices.Equal(w.d.Directories(), before) {
		t.Errorf("volumes %q, directories %q", w.d.VolumeNames(), w.d.Directories())
	}
}

func TestADirectoryIsMade(t *testing.T) {
	w := newWorld(t)
	w.ask(with(one, control.Directory{Create: true}))
	w.reaches(one, control.StateRunning, 1)
	if m := w.container(one).Config.HostConfig.Mounts; m[0].BindOptions == nil || !m[0].BindOptions.CreateMountpoint || !slices.Contains(w.d.Directories(), source) {
		t.Errorf("%+v, %q", m, w.d.Directories())
	}
}

func TestADirectoryThatCannotBeMounted(t *testing.T) {
	for name, test := range map[string]struct {
		path    string
		mode    fs.FileMode
		create  bool
		problem string
	}{
		"missing":                 {"/srv/qits", fs.ModeDir, false, "the directory " + source + " is missing on this node"},
		"a symlink":               {source, fs.ModeSymlink, false, "the directory " + source + " is a symlink"},
		"a symlink above":         {"/srv/qits", fs.ModeSymlink, false, "the directory " + source + " leads through the symlink /srv/qits"},
		"/srv is a symlink":       {"/srv", fs.ModeSymlink, false, "the directory " + source + " leads through the symlink /srv"},
		"a file":                  {source, fs.ModeIrregular, false, source + " is no directory"},
		"a file above":            {"/srv/qits", fs.ModeIrregular, false, "the directory " + source + " leads through /srv/qits, which is no directory"},
		"made through a symlink":  {"/srv/qits", fs.ModeSymlink, true, "the directory " + source + " leads through the symlink /srv/qits"},
		"made in place of a file": {source, fs.ModeIrregular, true, source + " is no directory"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.d.SetPath(test.path, test.mode)
			w.ask(with(one, control.Directory{Create: test.create}))
			w.failsWith(one, test.problem)
			w.later(2 * lookEvery)
			w.rests()
			if w.count("POST /containers/create") != 0 {
				t.Error("a container was made")
			}
			// Only a new generation helps.
			w.d.SetDirectories(source)
			w.change(one, func(c *control.WantedContainer) { c.Generation = 2 })
			w.reaches(one, control.StateRunning, 2)
		})
	}
}

func TestADirectoryThatCannotBeLookedAt(t *testing.T) {
	w := silence(t)
	w.lookErr = &fs.PathError{Op: "lstat", Path: "/srv", Err: fs.ErrPermission}
	w.start()
	w.ask(with(one, control.Directory{Create: true}))
	w.failsWith(one, "the directory "+source+" cannot be looked at: lstat /srv: permission denied")
}

func TestASymlinkBeforeTheStart(t *testing.T) {
	for how, down := range goesDown {
		t.Run(how, func(t *testing.T) {
			w := newWorld(t)
			w.d.SetDirectories(source)
			w.ask(with(one, control.Directory{}))
			w.reaches(one, control.StateRunning, 1)
			w.rests()
			starts := w.starts()
			w.d.SetPath("/srv/qits/workspaces", fs.ModeSymlink)
			down(w)
			w.later(lookEvery)
			w.failsWith(one, "the directory "+source+" leads through the symlink /srv/qits/workspaces")
			if w.starts() != starts || w.container(one).State.Running {
				t.Error("it was started")
			}
		})
	}
	t.Run("after the create", func(t *testing.T) {
		w := silence(t)
		w.d.SetDirectories(source)
		// The look before the start is the second one.
		looks := 0
		w.looked = func(path string) {
			if path != source {
				return
			}
			if looks++; looks == 1 {
				w.d.SetPath(source, fs.ModeSymlink)
			}
		}
		w.start()
		w.ask(with(one, control.Directory{}))
		w.failsWith(one, "the directory "+source+" is a symlink")
		if w.count("POST /containers/create") != 1 || w.starts() != 0 {
			t.Errorf("%q", w.d.Calls())
		}
	})
}

func TestCheckDirectories(t *testing.T) {
	root := t.TempDir()
	for _, err := range []error{os.MkdirAll(filepath.Join(root, "srv/p/a/b"), 0o755), os.WriteFile(filepath.Join(root, "srv/p/file"), nil, 0o644),
		os.Symlink("a", filepath.Join(root, "srv/p/link")), os.Symlink("nowhere", filepath.Join(root, "srv/p/dangling")), os.Symlink("srv", filepath.Join(root, "other"))} {
		if err != nil {
			t.Fatal(err)
		}
	}
	lstat := func(path string) (fs.FileInfo, error) { return os.Lstat(filepath.Join(root, path)) }
	for _, test := range []struct {
		source string
		create bool
		say    string // "" is good
	}{
		{"/srv/p", false, ""},
		{"/srv/p/a/b", false, ""},
		{"/srv/p/a/b", true, ""},
		{"/srv/p/a/new/er", true, ""},
		{"/srv/p/a/new/er", false, "is missing"},
		{"/srv/p/link", false, "is a symlink"},
		{"/srv/p/link/b", false, "through the symlink /srv/p/link"},
		{"/srv/p/link/new", true, "through the symlink /srv/p/link"},
		{"/srv/p/dangling", true, "is a symlink"},
		{"/other/p/a", false, "through the symlink /other"},
		{"/srv/p/file", true, "is no directory"},
		{"/srv/p/file/x", true, "through /srv/p/file, which is no directory"},
	} {
		good := control.Directory{Source: "/srv/p"}
		err := checkDirectories(lstat, []control.Directory{good, {Source: test.source, Create: test.create}})
		if (err == nil) != (test.say == "") || err != nil && !strings.Contains(err.Error(), test.say) {
			t.Errorf("%s, create %t: %v", test.source, test.create, err)
		}
	}
	broken := errors.New("input/output error")
	if err := checkDirectories(func(string) (fs.FileInfo, error) { return nil, broken }, []control.Directory{{Source: "/srv/p", Create: true}}); !errors.Is(err, broken) {
		t.Error(err)
	}
	if err := checkDirectories(func(string) (fs.FileInfo, error) { return nil, broken }, nil); err != nil {
		t.Error(err)
	}
}

func TestManagedAndCacheDirectories(t *testing.T) {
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
	w.d.SetDirectories("/srv/qits/qits-release/go-cache", "/srv/qits/qits-release/work")
	w.start()

	c := wanted(one, 1)
	c.Spec.User = "1000:1001"
	c.Spec.Directories = []control.Directory{
		{Source: "/srv/qits/qits-release/go-cache", Path: "/go-cache", Create: true, Managed: true, Cache: true},
		{Source: "/srv/qits/qits-release/work", Path: "/work", Create: true, Managed: true},
	}
	w.ask(c)
	w.reaches(one, control.StateRunning, 1)

	// Both directories and the cache dir's CACHEDIR.TAG are chowned to 1000:1001; only cache dir gets CACHEDIR.TAG.
	if len(chowned) != 3 || chowned[0] != [2]int{1000, 1001} || chowned[1] != [2]int{1000, 1001} || chowned[2] != [2]int{1000, 1001} {
		t.Fatalf("unexpected chown calls: %+v", chowned)
	}
	raw, err := os.ReadFile(filepath.Join(srv, "qits/qits-release/go-cache/CACHEDIR.TAG"))
	if err != nil || !strings.HasPrefix(string(raw), "Signature: 8a477f597d28d172789f06886806bc55\n") {
		t.Fatalf("missing CACHEDIR.TAG: %v %q", err, raw)
	}
	if _, err := os.Stat(filepath.Join(srv, "qits/qits-release/work/CACHEDIR.TAG")); !os.IsNotExist(err) {
		t.Fatalf("non-cache dir should not have CACHEDIR.TAG: %v", err)
	}
	// Docker CreateMountpoint is false because the agent already created them safely.
	mounts := w.container(one).Config.HostConfig.Mounts
	if len(mounts) != 2 || mounts[0].BindOptions != nil || mounts[1].BindOptions != nil {
		t.Fatalf("unexpected mounts: %+v", mounts)
	}
}
