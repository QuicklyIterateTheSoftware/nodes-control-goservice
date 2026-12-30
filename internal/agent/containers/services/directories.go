package services

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
)

const defaultSrvRoot = "/srv"

// ensureDirectories creates any missing /srv/<project>/<component>/<name> directories on this node
// using O_NOFOLLOW at every segment, without assuming /srv is a single filesystem, and sets initial
// ownership (from d.User or the pulled image's Config.User) only on newly created leaf directories.
func (l *Loop) ensureDirectories(ctx context.Context, s *situation, im engine.Image) error {
	d := s.want.Definition
	if len(d.Directories) == 0 {
		return nil
	}
	srvRoot := l.o.SrvRoot
	if srvRoot == "" {
		srvRoot = defaultSrvRoot
	}
	fchown := l.o.Fchown
	if fchown == nil {
		fchown = unix.Fchown
	}
	uid, gid, needChown, nonNumeric := resolveServiceUser(d.User, im.User)
	if nonNumeric != "" {
		l.log.WarnContext(ctx, "non-numeric user on service with directories; skipping initial directory chown", "service", s.id, "user", nonNumeric)
	}
	for _, dir := range d.Directories {
		if _, err := ensureServiceDirectory(srvRoot, dir.Source, uid, gid, needChown, fchown); err != nil {
			return err
		}
	}
	return nil
}

// resolveServiceUser resolves the numeric (uid, gid) to apply to newly created service directories.
// d.User takes precedence over image Config.User. "uid" resolves to uid:0; root/empty skips chown;
// non-numeric names return nonNumeric so the caller can log a warning and skip chown.
func resolveServiceUser(specUser, imageUser string) (uid, gid int, ok bool, nonNumeric string) {
	raw := strings.TrimSpace(specUser)
	if raw == "" {
		raw = strings.TrimSpace(imageUser)
	}
	if raw == "" {
		return 0, 0, false, ""
	}
	u, g, hasGroup := strings.Cut(raw, ":")
	if u == "root" && (!hasGroup || g == "" || g == "root" || g == "0") {
		return 0, 0, false, ""
	}
	uidVal, err := strconv.ParseUint(u, 10, 31)
	if err != nil {
		return 0, 0, false, raw
	}
	var gidVal uint64
	if hasGroup && g != "" {
		gidVal, err = strconv.ParseUint(g, 10, 31)
		if err != nil {
			return 0, 0, false, raw
		}
	}
	if uidVal == 0 && gidVal == 0 {
		return 0, 0, false, ""
	}
	return int(uidVal), int(gidVal), true, ""
}

// ensureServiceDirectory walks <srvRoot>/<project>/<component>/<name> segment-by-segment using
// openat(..., O_RDONLY|O_DIRECTORY|O_NOFOLLOW|O_CLOEXEC) and mkdirat. Parent segments are created
// with 0755 and the leaf with 0750; fchmod and fchown are called only when mkdirat created the
// directory (never modifying an existing directory).
func ensureServiceDirectory(srvRoot, source string, uid, gid int, chown bool, fchown func(fd, uid, gid int) error) (created bool, err error) {
	if !strings.HasPrefix(source, "/srv/") {
		return false, fmt.Errorf("the directory %s is not under /srv/", source)
	}
	parts := strings.Split(strings.TrimPrefix(source, "/srv/"), "/")
	if len(parts) != 3 {
		return false, fmt.Errorf("the directory %s must have three segments below /srv/", source)
	}
	for _, seg := range parts {
		if seg == "" || seg == "." || seg == ".." {
			return false, fmt.Errorf("the directory %s has an invalid segment %q", source, seg)
		}
	}

	parentFD, err := unix.Open(srvRoot, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		var st unix.Stat_t
		switch {
		case errors.Is(err, unix.ELOOP), errors.Is(err, unix.ENOTDIR) && unix.Lstat(srvRoot, &st) == nil && st.Mode&unix.S_IFMT == unix.S_IFLNK:
			return false, fmt.Errorf("the directory %s cannot be used: %s is a symlink", source, srvRoot)
		case errors.Is(err, unix.ENOTDIR):
			return false, fmt.Errorf("the directory %s cannot be used: %s is no directory", source, srvRoot)
		default:
			return false, fmt.Errorf("the directory %s cannot be opened at %s: %w", source, srvRoot, err)
		}
	}
	defer func() {
		if parentFD >= 0 {
			_ = unix.Close(parentFD)
		}
	}()

	for i, seg := range parts {
		isLeaf := i == len(parts)-1
		mode := uint32(0o755)
		if isLeaf {
			mode = 0o750
		}
		mkdirErr := unix.Mkdirat(parentFD, seg, mode)
		segCreated := mkdirErr == nil
		if mkdirErr != nil && !errors.Is(mkdirErr, unix.EEXIST) {
			return false, fmt.Errorf("the directory %s cannot be created at %s: %w", source, seg, mkdirErr)
		}
		childFD, openErr := unix.Openat(parentFD, seg, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if openErr != nil {
			var st unix.Stat_t
			switch {
			case errors.Is(openErr, unix.ELOOP), errors.Is(openErr, unix.ENOTDIR) && unix.Fstatat(parentFD, seg, &st, unix.AT_SYMLINK_NOFOLLOW) == nil && st.Mode&unix.S_IFMT == unix.S_IFLNK:
				return false, fmt.Errorf("the directory %s leads through the symlink %s", source, seg)
			case errors.Is(openErr, unix.ENOTDIR):
				return false, fmt.Errorf("the directory %s leads through %s, which is no directory", source, seg)
			default:
				return false, fmt.Errorf("the directory %s cannot be opened at %s: %w", source, seg, openErr)
			}
		}
		if segCreated {
			// Apply the exact mode regardless of the process UMask=0077.
			if chmodErr := unix.Fchmod(childFD, mode); chmodErr != nil {
				_ = unix.Close(childFD)
				return false, fmt.Errorf("the directory %s mode cannot be set at %s: %w", source, seg, chmodErr)
			}
		}
		_ = unix.Close(parentFD)
		parentFD = childFD
		if isLeaf {
			created = segCreated
			if segCreated && chown {
				if chownErr := fchown(parentFD, uid, gid); chownErr != nil {
					return false, fmt.Errorf("the directory %s ownership cannot be set to %d:%d: %w", source, uid, gid, chownErr)
				}
			}
		}
	}
	return created, nil
}
