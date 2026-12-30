package enginetest

import (
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// SetDirectories are those that the machine has from now on, with the ones above them, and nothing else. At first it is /srv.
func (e *Engine) SetDirectories(paths ...string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.paths = map[string]fs.FileMode{}
	for _, p := range paths {
		e.addPath(p, fs.ModeDir)
	}
}

// SetPath puts something at a path: fs.ModeDir, fs.ModeSymlink, or fs.ModeIrregular for something else. What is missing above it are directories then.
func (e *Engine) SetPath(path string, mode fs.FileMode) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.addPath(path, mode)
}

// addPath is SetPath with the lock held.
func (e *Engine) addPath(path string, mode fs.FileMode) {
	e.paths[path] = mode
	for up := filepath.Dir(path); up != "/" && up != "."; up = filepath.Dir(up) {
		if e.paths[up] == 0 {
			e.paths[up] = fs.ModeDir
		}
	}
}

// ReplaceDirectory is a directory that was moved away or removed, with another one made at its path. What is mounted already stays on the old one.
func (e *Engine) ReplaceDirectory(path string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.addPath(path, fs.ModeDir)
	e.replaced[path]++
}

// mountDirectory mounts the directory that a volume is, for a container that starts. Docker does that once for all containers: while another one runs with the volume, the mount of that
// one is used, and when its directory is gone, the start fails. The lock is held.
func (e *Engine) mountDirectory(v *volume, c *container) error {
	device := v.options["device"]
	if device == "" {
		return nil
	}
	for _, id := range e.mounting(v.name) {
		if other := e.containers[id]; other != c && other.state.Running && !other.state.Restarting {
			if v.mounted != e.replaced[device] {
				return refuse(400, "failed to create task for container: failed to create shim task: OCI runtime create failed: runc create failed: unable to start container process: "+
					"error during container init: error mounting \"/var/lib/docker/volumes/%s/_data\": no such file or directory", v.name)
			}
			return nil
		}
	}
	v.mounted = e.replaced[device]
	return nil
}

// Directories are the paths of all directories of the machine, sorted.
func (e *Engine) Directories() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.DeleteFunc(slices.Sorted(maps.Keys(e.paths)), func(p string) bool { return !e.paths[p].IsDir() })
}

// Lstat is os.Lstat on the machine.
func (e *Engine) Lstat(path string) (fs.FileInfo, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	mode := e.paths[path]
	if mode == 0 {
		return nil, &fs.PathError{Op: "lstat", Path: path, Err: fs.ErrNotExist}
	}
	return info{filepath.Base(path), mode}, nil
}

type info struct {
	name string
	mode fs.FileMode
}

func (i info) Name() string       { return i.name }
func (i info) Size() int64        { return 0 }
func (i info) Mode() fs.FileMode  { return i.mode }
func (i info) ModTime() time.Time { return time.Time{} }
func (i info) IsDir() bool        { return i.mode.IsDir() }
func (i info) Sys() any           { return nil }

// checkBind refuses a bind whose source is missing and is not to be made. What a test has in its own directory is there, too. The lock is held.
func (e *Engine) checkBind(m Mount) error {
	if _, err := os.Stat(m.Source); err == nil && strings.HasPrefix(m.Source, os.TempDir()+"/") {
		return nil
	}
	if m.Type == "bind" && e.srvRoot != "" && strings.HasPrefix(m.Source, "/srv/") {
		if _, err := os.Stat(filepath.Join(e.srvRoot, strings.TrimPrefix(m.Source, "/srv/"))); err == nil {
			return nil
		}
	}
	if m.Type != "bind" || e.paths[m.Source] != 0 || m.BindOptions != nil && m.BindOptions.CreateMountpoint {
		return nil
	}
	return refuse(400, "invalid mount config for type \"bind\": bind source path does not exist: %s", m.Source)
}
