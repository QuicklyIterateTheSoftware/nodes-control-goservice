package containers

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

var openatFunc = unix.Openat

const (
	// DefaultSrvRoot is the host root for managed component directories.
	DefaultSrvRoot = "/srv"
	// CacheDirTagName is the standard cache directory tag filename honored by restic --exclude-caches.
	CacheDirTagName = "CACHEDIR.TAG"
	// CacheDirTagContent is the standard CACHEDIR.TAG payload (https://bford.info/cachedir/spec.html).
	CacheDirTagContent = "Signature: 8a477f597d28d172789f06886806bc55\n# This file is a cache directory tag created by nodes-agent.\n# For information about cache directory tags, see https://bford.info/cachedir/\n"
)

// ResolveUser resolves the numeric (uid, gid) to apply to newly created directories.
// specUser takes precedence over imageUser. "uid" resolves to uid:0; root/empty skips chown;
// non-numeric names return nonNumeric so the caller can log a warning and skip chown.
func ResolveUser(specUser, imageUser string) (uid, gid int, ok bool, nonNumeric string) {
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

// EnsureDirectory walks <srvRoot>/<parts...> segment-by-segment using
// openat(..., O_RDONLY|O_DIRECTORY|O_NOFOLLOW|O_CLOEXEC) and (when create is true) mkdirat.
// Parent segments are created with 0755 and the leaf with 0750; fchmod and fchown are called only
// when mkdirat created the directory (never modifying an existing directory). When cache is true,
// CACHEDIR.TAG is written atomically inside the leaf with O_NOFOLLOW|O_CREAT|O_EXCL and mode 0644
// before fchowning a newly created leaf (existing CACHEDIR.TAG is left untouched). If an existing
// leaf is owned by another user and creating CACHEDIR.TAG returns EACCES, fchown is used to
// temporarily take ownership, create and chown CACHEDIR.TAG, and restore the directory's owner.
func EnsureDirectory(srvRoot, source string, minSegments, maxSegments int, create bool, uid, gid int, chown, cache bool, fchown func(fd, uid, gid int) error) (created bool, err error) {
	if srvRoot == "" {
		srvRoot = DefaultSrvRoot
	}
	if fchown == nil {
		fchown = unix.Fchown
	}
	if !strings.HasPrefix(source, "/srv/") {
		return false, fmt.Errorf("the directory %s is not under /srv/", source)
	}
	parts := strings.Split(strings.TrimPrefix(source, "/srv/"), "/")
	if len(parts) < minSegments || (maxSegments > 0 && len(parts) > maxSegments) {
		if minSegments == maxSegments {
			return false, fmt.Errorf("the directory %s must have %d segments below /srv/", source, minSegments)
		}
		return false, fmt.Errorf("the directory %s must have at least %d segments below /srv/", source, minSegments)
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
		segCreated := false
		if create {
			mkdirErr := unix.Mkdirat(parentFD, seg, mode)
			segCreated = mkdirErr == nil
			if mkdirErr != nil && !errors.Is(mkdirErr, unix.EEXIST) {
				return false, fmt.Errorf("the directory %s cannot be created at %s: %w", source, seg, mkdirErr)
			}
		}
		childFD, openErr := unix.Openat(parentFD, seg, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if openErr != nil {
			var st unix.Stat_t
			switch {
			case errors.Is(openErr, unix.ENOENT):
				return false, fmt.Errorf("the directory %s is missing on this node", source)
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
			if cache {
				if err := writeCacheDirTag(parentFD, source, uid, gid, segCreated && chown, fchown); err != nil {
					return created, err
				}
			}
			if segCreated && chown {
				if chownErr := fchown(parentFD, uid, gid); chownErr != nil {
					return false, fmt.Errorf("the directory %s ownership cannot be set to %d:%d: %w", source, uid, gid, chownErr)
				}
			}
		}
	}
	return created, nil
}

// ReconcileDirectory walks <srvRoot>/<parts...> segment-by-segment using
// openat(..., O_RDONLY|O_DIRECTORY|O_NOFOLLOW|O_CLOEXEC), ensures the leaf directory has
// mode dirMode and ownership uid:gid, and for each named entry that exists inside it verifies
// (with O_NOFOLLOW) that it is a regular file and ensures mode fileMode and ownership uid:gid.
// Missing files are skipped; symlinks and non-regular files return an error.
func ReconcileDirectory(srvRoot, source string, minSegments, maxSegments int, uid, gid int, dirMode, fileMode uint32, files []string, fchown func(fd, uid, gid int) error) error {
	if srvRoot == "" {
		srvRoot = DefaultSrvRoot
	}
	if fchown == nil {
		fchown = unix.Fchown
	}
	if !strings.HasPrefix(source, "/srv/") {
		return fmt.Errorf("the directory %s is not under /srv/", source)
	}
	parts := strings.Split(strings.TrimPrefix(source, "/srv/"), "/")
	if len(parts) < minSegments || (maxSegments > 0 && len(parts) > maxSegments) {
		if minSegments == maxSegments {
			return fmt.Errorf("the directory %s must have %d segments below /srv/", source, minSegments)
		}
		return fmt.Errorf("the directory %s must have at least %d segments below /srv/", source, minSegments)
	}
	for _, seg := range parts {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("the directory %s has an invalid segment %q", source, seg)
		}
	}

	parentFD, err := unix.Open(srvRoot, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		var st unix.Stat_t
		switch {
		case errors.Is(err, unix.ELOOP), errors.Is(err, unix.ENOTDIR) && unix.Lstat(srvRoot, &st) == nil && st.Mode&unix.S_IFMT == unix.S_IFLNK:
			return fmt.Errorf("the directory %s cannot be used: %s is a symlink", source, srvRoot)
		case errors.Is(err, unix.ENOTDIR):
			return fmt.Errorf("the directory %s cannot be used: %s is no directory", source, srvRoot)
		default:
			return fmt.Errorf("the directory %s cannot be opened at %s: %w", source, srvRoot, err)
		}
	}
	defer func() {
		if parentFD >= 0 {
			_ = unix.Close(parentFD)
		}
	}()

	for _, seg := range parts {
		childFD, openErr := unix.Openat(parentFD, seg, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if openErr != nil {
			var st unix.Stat_t
			switch {
			case errors.Is(openErr, unix.ENOENT):
				return fmt.Errorf("the directory %s is missing on this node", source)
			case errors.Is(openErr, unix.ELOOP), errors.Is(openErr, unix.ENOTDIR) && unix.Fstatat(parentFD, seg, &st, unix.AT_SYMLINK_NOFOLLOW) == nil && st.Mode&unix.S_IFMT == unix.S_IFLNK:
				return fmt.Errorf("the directory %s leads through the symlink %s", source, seg)
			case errors.Is(openErr, unix.ENOTDIR):
				return fmt.Errorf("the directory %s leads through %s, which is no directory", source, seg)
			default:
				return fmt.Errorf("the directory %s cannot be opened at %s: %w", source, seg, openErr)
			}
		}
		_ = unix.Close(parentFD)
		parentFD = childFD
	}

	if err := reconcileFD(parentFD, "the directory "+source, uid, gid, dirMode, fchown); err != nil {
		return err
	}

	for _, name := range files {
		if name == "" || name == "." || name == ".." || strings.ContainsRune(name, '/') {
			return fmt.Errorf("invalid file name %q in %s", name, source)
		}
		fileFD, openErr := openatFunc(parentFD, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
		if errors.Is(openErr, unix.ENOENT) {
			continue
		}
		if openErr != nil {
			if errors.Is(openErr, unix.ELOOP) {
				return fmt.Errorf("the file %s in %s is a symlink", name, source)
			}
			return fmt.Errorf("the file %s in %s cannot be opened: %w", name, source, openErr)
		}
		var st unix.Stat_t
		if statErr := unix.Fstat(fileFD, &st); statErr != nil {
			_ = unix.Close(fileFD)
			return fmt.Errorf("the file %s in %s cannot be stated: %w", name, source, statErr)
		}
		if st.Mode&unix.S_IFMT != unix.S_IFREG {
			_ = unix.Close(fileFD)
			return fmt.Errorf("the file %s in %s is not a regular file", name, source)
		}
		reconcileErr := reconcileFD(fileFD, fmt.Sprintf("the file %s in %s", name, source), uid, gid, fileMode, fchown)
		_ = unix.Close(fileFD)
		if reconcileErr != nil {
			return reconcileErr
		}
	}
	return nil
}

func reconcileFD(fd int, what string, uid, gid int, wantMode uint32, fchown func(fd, uid, gid int) error) error {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return fmt.Errorf("%s cannot be stated: %w", what, err)
	}
	if st.Mode&0o7777 != wantMode {
		origUID, origGID := int(st.Uid), int(st.Gid)
		selfUID, selfGID := os.Getuid(), os.Getgid()
		tookOwnership := false
		if origUID != selfUID {
			if err := fchown(fd, selfUID, selfGID); err != nil {
				return fmt.Errorf("%s ownership cannot be taken to set mode %04o: %w", what, wantMode, err)
			}
			tookOwnership = true
		}
		if err := unix.Fchmod(fd, wantMode); err != nil {
			if tookOwnership {
				_ = fchown(fd, origUID, origGID)
			}
			return fmt.Errorf("%s mode cannot be set to %04o: %w", what, wantMode, err)
		}
	}
	if err := fchown(fd, uid, gid); err != nil {
		return fmt.Errorf("%s ownership cannot be set to %d:%d: %w", what, uid, gid, err)
	}
	return nil
}

func writeCacheDirTag(dirFD int, source string, uid, gid int, chownTag bool, fchown func(fd, uid, gid int) error) (retErr error) {
	tagFD, err := openatFunc(dirFD, CacheDirTagName, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o644)
	if errors.Is(err, unix.EEXIST) {
		return nil
	}
	if errors.Is(err, unix.EACCES) {
		var st unix.Stat_t
		if statErr := unix.Fstat(dirFD, &st); statErr != nil {
			return fmt.Errorf("the cache tag in %s cannot be created: %w", source, err)
		}
		origUID, origGID := int(st.Uid), int(st.Gid)
		if chownErr := fchown(dirFD, os.Getuid(), os.Getgid()); chownErr != nil {
			return fmt.Errorf("the cache tag in %s cannot be created: %w", source, err)
		}
		defer func() {
			if restoreErr := fchown(dirFD, origUID, origGID); restoreErr != nil && retErr == nil {
				retErr = fmt.Errorf("the directory %s ownership cannot be restored to %d:%d: %w", source, origUID, origGID, restoreErr)
			}
		}()
		tagFD, err = openatFunc(dirFD, CacheDirTagName, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o644)
		if errors.Is(err, unix.EEXIST) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("the cache tag in %s cannot be created: %w", source, err)
		}
		uid, gid, chownTag = origUID, origGID, true
	} else if err != nil {
		return fmt.Errorf("the cache tag in %s cannot be created: %w", source, err)
	}
	defer func() { _ = unix.Close(tagFD) }()
	// Apply 0644 explicitly so process UMask=0077 does not restrict reading by backup tools or non-root containers.
	if err := unix.Fchmod(tagFD, 0o644); err != nil {
		return fmt.Errorf("the cache tag mode in %s cannot be set: %w", source, err)
	}
	buf := []byte(CacheDirTagContent)
	for len(buf) > 0 {
		n, err := unix.Write(tagFD, buf)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return fmt.Errorf("the cache tag in %s cannot be written: %w", source, err)
		}
		buf = buf[n:]
	}
	if chownTag {
		if err := fchown(tagFD, uid, gid); err != nil {
			return fmt.Errorf("the cache tag ownership in %s cannot be set to %d:%d: %w", source, uid, gid, err)
		}
	}
	return nil
}
