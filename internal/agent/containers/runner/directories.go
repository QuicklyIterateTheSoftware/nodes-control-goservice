package runner

import (
	"context"
	"errors"
	"fmt"
	"io/fs"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/containers"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
)

// checkDirectories says why the non-managed, non-cache directories of a container cannot be mounted. Docker follows links, and one could lead out of
// the project's own directory: each part of a source, /srv too, has to be a real directory. The sources are in shortest form.
func checkDirectories(lstat func(string) (fs.FileInfo, error), all []control.Directory) error {
	for _, d := range all {
		if d.Managed || d.Cache {
			continue
		}
		if err := checkDirectory(lstat, d); err != nil {
			return err
		}
	}
	return nil
}

// ensureDirectories creates/verifies any managed or cache-tagged directories on this node using
// O_NOFOLLOW at every segment, sets initial ownership (from Spec.User or the pulled image's Config.User)
// only on newly created leaf directories, and writes CACHEDIR.TAG when d.Cache is true.
func (r *Runner) ensureDirectories(ctx context.Context, w *control.WantedContainer, im engine.Image, create bool) error {
	hasAny := false
	for _, d := range w.Spec.Directories {
		if d.Managed || d.Cache {
			hasAny = true
			break
		}
	}
	if !hasAny {
		return nil
	}
	uid, gid, needChown, nonNumeric := containers.ResolveUser(w.Spec.User, im.User)
	if create && nonNumeric != "" {
		r.log.WarnContext(ctx, "non-numeric user on container with managed directories; skipping initial directory chown", "container", w.ID, "user", nonNumeric)
	}
	for _, d := range w.Spec.Directories {
		if !d.Managed && !d.Cache {
			continue
		}
		minSeg, maxSeg := 2, 0
		if d.Managed {
			minSeg, maxSeg = 3, 3
		}
		shouldCreate := create && (d.Managed || d.Create)
		if _, err := containers.EnsureDirectory(r.o.SrvRoot, d.Source, minSeg, maxSeg, shouldCreate, uid, gid, needChown, d.Cache, r.o.Fchown); err != nil {
			return err
		}
	}
	return nil
}

func checkDirectory(lstat func(string) (fs.FileInfo, error), d control.Directory) error {
	for end := 1; end <= len(d.Source); end++ {
		if end < len(d.Source) && d.Source[end] != '/' {
			continue
		}
		part := d.Source[:end]
		info, err := lstat(part)
		switch {
		case errors.Is(err, fs.ErrNotExist) && d.Create:
			return nil // nor is there anything below it
		case errors.Is(err, fs.ErrNotExist):
			return fmt.Errorf("the directory %s is missing on this node", d.Source)
		case err != nil:
			return fmt.Errorf("the directory %s cannot be looked at: %w", d.Source, err)
		case info.Mode()&fs.ModeSymlink != 0 && part == d.Source:
			return fmt.Errorf("the directory %s is a symlink", d.Source)
		case info.Mode()&fs.ModeSymlink != 0:
			return fmt.Errorf("the directory %s leads through the symlink %s", d.Source, part)
		case !info.IsDir() && part == d.Source:
			return fmt.Errorf("%s is no directory", d.Source)
		case !info.IsDir():
			return fmt.Errorf("the directory %s leads through %s, which is no directory", d.Source, part)
		}
	}
	return nil
}
