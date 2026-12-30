package services

import (
	"context"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/containers"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
)

// ensureDirectories creates any missing /srv/<project>/<component>/<name> directories on this node
// using O_NOFOLLOW at every segment, without assuming /srv is a single filesystem, sets initial
// ownership (from d.User or the pulled image's Config.User) only on newly created leaf directories,
// and writes CACHEDIR.TAG when dir.Cache is true.
func (l *Loop) ensureDirectories(ctx context.Context, s *situation, im engine.Image) error {
	d := s.want.Definition
	if len(d.Directories) == 0 {
		return nil
	}
	uid, gid, needChown, nonNumeric := containers.ResolveUser(d.User, im.User)
	if nonNumeric != "" {
		l.log.WarnContext(ctx, "non-numeric user on service with directories; skipping initial directory chown", "service", s.id, "user", nonNumeric)
	}
	for _, dir := range d.Directories {
		if _, err := containers.EnsureDirectory(l.o.SrvRoot, dir.Source, 3, 3, true, uid, gid, needChown, dir.Cache, l.o.Fchown); err != nil {
			return err
		}
	}
	return nil
}

func resolveServiceUser(specUser, imageUser string) (uid, gid int, ok bool, nonNumeric string) {
	return containers.ResolveUser(specUser, imageUser)
}

func ensureServiceDirectory(srvRoot, source string, uid, gid int, chown bool, fchown func(fd, uid, gid int) error) (created bool, err error) {
	return containers.EnsureDirectory(srvRoot, source, 3, 3, true, uid, gid, chown, false, fchown)
}
