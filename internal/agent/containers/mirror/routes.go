package mirror

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
)

// What leads the reads of a workspace to the mirror: two files beside those of tell.go, in the volume that every workspace mounts at /run/qits-node. Git includes gitconfig in each
// command, and npm, Maven and Go get their addresses from artifacts.env (qits-workspace-oci). Empty files lead to the platform. Whoever has the mirror writes them: the agent from the
// moment at which the runner of qits-system has answered its claim, until its last container is gone. The contents are, byte for byte, those of the runner (internal/nodemirror/routing.go
// there), so one from before this agreement, which writes them as a guest too, writes nothing else.
const (
	routeScript = `set -e
umask 022
chmod 0755 ` + toldTarget + `
put() {
  printf '%s' "$2" > ` + toldTarget + `/$1.agent.tmp
  chmod 0644 ` + toldTarget + `/$1.agent.tmp
  mv -f ` + toldTarget + `/$1.agent.tmp ` + toldTarget + `/$1
}
put gitconfig "$GITCONFIG"
put artifacts.env "$ARTIFACTS"
`
	// A command that has read the files goes to the mirror for a moment yet. So the mirror stays for at least leaveLeast after they were emptied, until nobody was connected for
	// leaveQuiet, and for leaveMost at most.
	leaveLeast = 5 * time.Second
	leaveQuiet = 2 * time.Second
	leaveMost  = time.Minute
)

// routes are the contents of the two files. The zero value leads to the platform.
type routes struct{ git, artifacts string }

// environment is that of a container. It has secrets.
func (l *Loop) environment(ctx context.Context, c *engine.Container) (map[string]string, error) {
	if l.env.id == c.ID {
		return l.env.values, nil
	}
	d, err := l.docker.Inspect(ctx, c.ID)
	if err != nil {
		return nil, err
	}
	var doc struct{ Config struct{ Env []string } }
	if err := json.Unmarshal(d.Raw, &doc); err != nil {
		return nil, errors.New("the environment of the mirror cannot be read") // the text of err may have some of it
	}
	all := map[string]string{}
	for _, one := range doc.Config.Env {
		name, value, _ := strings.Cut(one, "=")
		all[name] = value
	}
	l.env.id, l.env.values = c.ID, all
	return all, nil
}

// routesTo lead to a mirror, as far as it has the parts.
func (l *Loop) routesTo(ctx context.Context, c *engine.Container) (r routes, err error) {
	env, err := l.environment(ctx, c)
	if err != nil {
		return r, err
	}
	at, err := netip.ParseAddr(env["QITS_MIRROR_NODE_BIND_ADDRESS"])
	if err != nil {
		return r, errors.New("the mirror does not say where it listens")
	}
	base := "http://" + netip.AddrPortFrom(at, port).String()
	if githost, err := url.Parse(env["QITS_MIRROR_NODE_GITHOST_URL"]); err == nil && githost.Host != "" && env["QITS_MIRROR_NODE_GIT"] != "false" {
		root := githost.Scheme + "://" + githost.Host + "/"
		r.git = "[url \"" + base + "/git/\"]\n\tinsteadOf = " + strings.TrimRight(githost.String(), "/") + "/\n[url \"" + root + "\"]\n\tpushInsteadOf = " + root + "\n"
	}
	if env["QITS_MIRROR_NODE_ARTIFACTS"] == "true" {
		at := base + "/artifacts/registry/artifacts/"
		r.artifacts = "QITS_NODE_MAVEN_REPOSITORY_URL=" + at + "maven/maven\nQITS_NODE_MAVEN_CENTRAL_URL=" + at + "maven/central\nQITS_NODE_MAVEN_GOOGLE_URL=" + at + "maven/google\n" +
			"QITS_NODE_NPM_REGISTRY_URL=" + at + "npm/npm/\nQITS_NODE_NPM_PROXY_URL=" + at + "npm/npmjs/\nQITS_NODE_GOPROXY=" + at + "go/go," + at + "go/golang,off\n"
	}
	return r, nil
}

// keepRouted has workspaces read through a mirror while it serves, and past it else. After a reset that has ended without all repositories, git goes past it until they are there.
func (l *Loop) keepRouted(ctx context.Context, o objects, c *engine.Container, serves bool) error {
	want := routes{}
	if serves && l.notes.Emptied == nil {
		r, err := l.routesTo(ctx, c)
		if err != nil {
			return err
		}
		if want = r; l.notes.Short != "" {
			want.git = ""
		}
	}
	if l.routed != nil && *l.routed == want {
		return nil
	}
	return l.route(ctx, o, c.ImageID, want)
}

// route writes the files.
func (l *Loop) route(ctx context.Context, o objects, image string, r routes) error {
	l.routed = nil
	if past := r == (routes{}); past != l.notes.Past {
		if past { // before, so that no end of this process leaves a mirror of the runner without its readers
			if err := l.write(func(n *notes) { n.Past = true }); err != nil {
				return err
			}
		} else {
			defer func() {
				if l.routed != nil {
					_ = l.write(func(n *notes) { n.Past = false }) // else they are written once more
				}
			}()
		}
	}
	if _, err := l.docker.CreateVolume(ctx, o.told, map[string]string{labelData: o.base}); err != nil {
		return err
	}
	if err := l.helper(ctx, image, helper{script: routeScript, volume: o.told, env: []string{"GITCONFIG=" + r.git, "ARTIFACTS=" + r.artifacts}, within: tellMax}, o); err != nil {
		return fmt.Errorf("the workspaces could not be told where to read: %w", err)
	}
	l.routed = &r
	return nil
}

// leadsPast is before a mirror is stopped: from here on workspaces read from the platform, and those that read through the mirror come to their end. The hold is there already, which
// keeps the runner of qits-system from writing the files. After an error the mirror is not to be stopped, unless it is not alive.
func (l *Loop) leadsPast(ctx context.Context, o objects, c *engine.Container, alive bool) error {
	if err := l.route(ctx, o, c.ImageID, routes{}); err != nil {
		if alive {
			return err
		}
		l.log.Warn("the mirror is not alive, and workspaces are still led to it", "error", err)
		return nil
	}
	if !alive {
		return nil
	}
	began := l.host.Now()
	quiet, looked, other := began, time.Time{}, false
	for {
		if l.host.Now().Sub(looked) >= time.Second {
			looked = l.host.Now()
			if l.runnerWrites(ctx, o) {
				other = true
			} else if other { // it began before the hold
				if err := l.route(ctx, o, c.ImageID, routes{}); err != nil {
					return err
				}
				other = false
			}
		}
		now := l.host.Now()
		n := l.o.Readers(l.g.main)
		if n > 0 || other {
			quiet = now
		}
		if now.Sub(began) >= leaveLeast && now.Sub(quiet) >= leaveQuiet {
			l.log.Info("workspaces read past the mirror", "after", now.Sub(began).Round(time.Millisecond))
			return nil
		}
		if now.Sub(began) >= leaveMost {
			l.log.Warn("the mirror is stopped although something is still connected to it, which may fail now", "connections", n)
			return nil
		}
		if !l.waits(ctx) {
			return ctx.Err()
		}
	}
}

// runnerWrites is whether a helper of the runner of qits-system writes the files right now.
func (l *Loop) runnerWrites(ctx context.Context, o objects) bool {
	all, err := l.docker.Containers(ctx)
	return err == nil && slices.ContainsFunc(all, func(c engine.Container) bool {
		return (runs(&c) || c.State == engine.StateCreated) && slices.ContainsFunc(c.Names, func(name string) bool { return strings.HasPrefix(name, o.writer) })
	})
}

// readers counts the connections to the mirror at an address of this machine, without those of the machine itself. When the kernel does not tell, there are none.
func readers(at netip.Addr) int {
	f, err := os.Open("/proc/net/tcp")
	if err != nil {
		return 0
	}
	defer f.Close()
	return connections(f, at)
}

// connections reads the kernel's table, whose addresses are 32 bits in the order of the machine: 0100007F:1F90 is 127.0.0.1:8080 on a little-endian one, as all that this agent is for.
func connections(table io.Reader, at netip.Addr) (n int) {
	if !at.Is4() {
		return 0
	}
	b := at.As4()
	machine := fmt.Sprintf("%02X%02X%02X%02X:", b[3], b[2], b[1], b[0])
	local := fmt.Sprintf("%s%04X", machine, port)
	for s := bufio.NewScanner(table); s.Scan(); {
		f := strings.Fields(s.Text()) // sl local remote state
		if len(f) > 3 && f[1] == local && !strings.HasPrefix(f[2], machine) && f[3] == "01" {
			n++
		}
	}
	return n
}
