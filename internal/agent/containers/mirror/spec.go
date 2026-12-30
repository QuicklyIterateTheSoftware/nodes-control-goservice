package mirror

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/containers"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
)

const (
	// label is on each container of the mirror that this agent makes, its value what it was made as: with one there, the runner of qits-system leaves the mirror alone.
	label = "qits.nodes.mirror"
	// labelSettings is the same without the image, labelHelper is on what works for a moment, and labelUntil on the volume that holds image builds.
	labelSettings = "qits.nodes.mirror.settings"
	labelHelper   = "qits.nodes.mirror.helper"
	labelUntil    = "qits.nodes.mirror.until"
	labelData     = "qits.nodes.mirror.data"
	labelClient   = "qits.nodes.mirror.client"
	// labelRoutes says to the runner of qits-system that the agent writes what leads workspaces to the mirror (routes.go), so that the runner does not as long as a container with it is there.
	labelRoutes = "qits.nodes.mirror.routes"
	// labelClaim is on the volume with which the runner answers, beside labelRunnerVersion.
	labelClaim = "qits.nodes.mirror.claim"
	// labelNode is on what the agent makes for others, containers of the control service.
	labelNode = "qits.nodes.id"
	// labelConsumer is beside it, who has requested the container, and releases is qits-release there (internal/releasefiles in qits-release-service).
	labelConsumer = "qits.nodes.consumer"
	releases      = "qits-release"

	labelRunnerMirror  = "qits.system.runner.mirror"
	labelRunnerProcess = "qits.system.runner.process"
	labelRunnerVersion = "qits.system.runner.version"
	labelLease         = "qits.system.runner.lease"
	labelSlotType      = "qits.system.runner.slot-type"

	port, imagesPort = 47380, 47381
	memory           = 512 << 20

	// hostRoot and directory are paths of the machine: workspaces mount hostRoot and hard-link repositories from directory.
	// mirrorRoot holds the mirror's package/image caches and status/routing files, all marked with CACHEDIR.TAG.
	hostRoot            = "/srv/qits/qits-workspaces/node-work"
	directory           = hostRoot + "/mirror/githost"
	workspacesDirectory = hostRoot + "/workspaces"
	mirrorRoot          = "/srv/qits/qits-mirror"
	packagesDirectory = mirrorRoot + "/artifacts"
	imagesDirectory   = mirrorRoot + "/images"
	toldDirectory     = mirrorRoot + "/node-git"
	mirrorUser        = "1000:1000"

	gitTarget, packagesTarget, imagesTarget = "/var/lib/qits-mirror-node", "/var/lib/qits-mirror-node-artifacts", "/var/lib/qits-mirror-node-images"
	toldTarget                              = "/node-git"
)

// objects are the names of what the mirror is in Docker. The runner of qits-system has given them, and leases, workspaces and the image builder use them: they stay.
type objects struct {
	base, next, before      string
	git, packages, images   string // the volumes with the data
	told                    string // the volume with what steps are told
	guest, hold             string // the volumes with the runner's answer and the agent's hold
	leases, build, helperOf string
	writer                  string // begins the names of the helpers with which the runner writes the files of routes.go
}

func objectsOf(node string) objects {
	id := node[:min(8, len(node))]
	name := func(purpose string) string { return "qits-system-runner-" + purpose + "-" + id }
	base := name("mirror")
	return objects{base: base, next: base + "-next", before: base + "-before", git: name("mirror-git"), packages: name("mirror-artifacts"), images: name("mirror-images"),
		told: name("node-git"), guest: name("mirror-guest"), hold: name("mirror-hold"), leases: name("leases"), build: name("build"), helperOf: base + "-helper-", writer: name("node-git-write")}
}

// gateways are the addresses of this machine that the mirror listens on: containers of every network reach them.
type gateways struct{ main, images netip.Addr }

func (g gateways) addresses() *control.MirrorAddresses {
	if !g.main.IsValid() || !g.images.IsValid() {
		return nil
	}
	at := "http://" + netip.AddrPortFrom(g.main, port).String()
	return &control.MirrorAddresses{Git: at + "/git/", Packages: at + "/artifacts/registry/", Images: "http://" + netip.AddrPortFrom(g.images, imagesPort).String()}
}

func (l *Loop) gateways(ctx context.Context, o objects) (g gateways, err error) {
	for _, one := range []struct {
		network string
		into    *netip.Addr
	}{{o.leases, &g.main}, {o.build, &g.images}} {
		n, err := l.docker.Network(ctx, one.network)
		if engine.IsNotFound(err) {
			return g, fmt.Errorf("the network %s is not there, whose gateway the mirror listens on", one.network)
		}
		if err != nil {
			return g, err
		}
		at, ok := n.Gateway()
		if !ok {
			return g, fmt.Errorf("the network %s has no IPv4 gateway", one.network)
		}
		*one.into = at
	}
	return g, nil
}

// made is a mirror as it is to be.
type made struct {
	spec engine.Spec
	// stamp stands for all of it, settings for all but the image.
	stamp, settings string
	image           string
}

func (l *Loop) made(w *control.WantedMirror, o objects, secrets map[string]string, g gateways) made {
	env := maps.Clone(w.Environment)
	if env == nil {
		env = map[string]string{}
	}
	maps.Copy(env, secrets)
	for name, value := range map[string]string{
		"GIT": "true", "ARTIFACTS": "true", "IMAGES": "true",
		"DATA_DIR": gitTarget, "ARTIFACTS_DIR": packagesTarget, "IMAGES_DIR": imagesTarget,
		"BIND_ADDRESS": g.main.String(), "PORT": strconv.Itoa(port), "IMAGES_BIND_ADDRESS": g.images.String(), "IMAGES_PORT": strconv.Itoa(imagesPort),
	} {
		env[control.MirrorEnvironment+name] = value
	}
	s := engine.Spec{Name: o.next, User: mirrorUser, NetworkMode: "host", Memory: memory,
		Restart: engine.RestartPolicy{Name: "unless-stopped"}, // so it is there after a restart of the machine before anybody asks for it
		Mounts: []engine.Mount{
			{Directory: directory, Target: gitTarget},
			{Directory: packagesDirectory, Target: packagesTarget},
			{Directory: imagesDirectory, Target: imagesTarget},
		}}
	for _, name := range slices.Sorted(maps.Keys(env)) {
		s.Env = append(s.Env, name+"="+env[name])
	}
	raw, _ := json.Marshal(s) // the secrets are in it, so only its hash is shown
	m := made{spec: s, image: w.Image, settings: hash(string(raw))}
	m.stamp = hash(m.settings, w.Image)
	m.spec.Image, m.spec.Labels = w.Image, map[string]string{label: m.stamp, labelSettings: m.settings, labelClient: env[control.MirrorEnvironment+"CLIENT_ID"], labelRoutes: "agent"}
	return m
}

func hash(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\n")))
	return hex.EncodeToString(sum[:])[:16]
}

// view is what Docker has of the mirror at one moment.
type view struct {
	main, next, before *engine.Container
	// runners are the containers of the runner of qits-system itself, also those that do not run.
	runners []engine.Container
	helpers []engine.Container
}

func mine(c *engine.Container) bool { return c != nil && c.Labels[label] != "" }
func ofTheRunner(c *engine.Container) bool {
	return c != nil && !mine(c) && c.Labels[labelRunnerMirror] != ""
}
func runs(c *engine.Container) bool { return c != nil && c.State == engine.StateRunning }

func (l *Loop) view(ctx context.Context, node string, o objects) (v view, err error) {
	all, err := l.docker.Containers(ctx)
	if err != nil {
		return v, err
	}
	for i := range all {
		c := &all[i]
		switch {
		case slices.Contains(c.Names, o.base):
			v.main = c
		case slices.Contains(c.Names, o.next):
			v.next = c
		case slices.Contains(c.Names, o.before):
			v.before = c
		case c.Labels[labelHelper] == o.base:
			v.helpers = append(v.helpers, *c)
		case c.Labels[labelRunnerProcess] == node:
			v.runners = append(v.runners, *c)
		}
	}
	return v, nil
}

var mirrorDirectories = []string{directory, workspacesDirectory, packagesDirectory, imagesDirectory, toldDirectory}

var workspacesFiles = []string{".lock", ".fill.gitconfig", containers.CacheDirTagName}

// ensureDirectories creates/verifies the mirror's /srv bind-mount directories using O_NOFOLLOW at every segment,
// sets initial ownership to mirrorUser (1000:1000) on newly created leaves, writes CACHEDIR.TAG,
// and reconciles workspacesDirectory and its lock/config/tag files to 1000:1000.
func (l *Loop) ensureDirectories() error {
	uid, gid, needChown, _ := containers.ResolveUser(mirrorUser, "")
	for _, dir := range mirrorDirectories {
		if _, err := containers.EnsureDirectory(l.o.SrvRoot, dir, 3, 0, true, uid, gid, needChown, true, l.o.Fchown); err != nil {
			return err
		}
	}
	if needChown {
		if err := containers.ReconcileDirectory(l.o.SrvRoot, workspacesDirectory, 3, 0, uid, gid, 0o755, 0o644, workspacesFiles, l.o.Fchown); err != nil {
			return err
		}
	}
	return nil
}

// create makes the container that is to come, with everything that it needs. It does not run yet.
func (l *Loop) create(ctx context.Context, o objects, m made) error {
	if err := l.ensureDirectories(); err != nil {
		return err
	}
	if err := l.helper(ctx, m.image, helper{script: prepareScript, hostRoot: true, within: helperMax}, o); err != nil {
		return fmt.Errorf("the directory %s could not be made: %w", directory, err)
	}
	if err := l.helper(ctx, m.image, helper{script: prepareMirrorScript, mirrorRoot: true, within: helperMax}, o); err != nil {
		return fmt.Errorf("the mirror cache directories under %s could not be made: %w", mirrorRoot, err)
	}
	id, _, err := l.docker.Create(ctx, m.spec)
	if err != nil {
		return err
	}
	l.log.Info("the next mirror of the node is made", "container", id, "image", m.image, "stamp", m.stamp)
	return nil
}

// answered is whether the runner of qits-system leaves the mirror to the container that is to come: "" or what is missing. Without a runner nobody has to.
func (l *Loop) answered(ctx context.Context, o objects, v view) (waits string, err error) {
	if len(v.runners) == 0 {
		return "", nil
	}
	const waiting = "it waits until the runner of qits-system leaves the mirror to it"
	guest, err := l.docker.Volume(ctx, o.guest)
	if engine.IsNotFound(err) {
		return waiting, nil
	}
	if err != nil {
		return "", err
	}
	claim := guest.Labels[labelClaim]
	if len(claim) < 12 || !strings.HasPrefix(v.next.ID, claim) {
		return waiting, nil
	}
	running := 0
	for i := range v.runners {
		if c := &v.runners[i]; runs(c) {
			running++
			if c.Labels[labelRunnerVersion] != guest.Labels[labelRunnerVersion] {
				return waiting + ": another version of it runs than the one that answered", nil
			}
		}
	}
	if running == 0 {
		return waiting + ", which does not run", nil
	}
	return "", nil
}

var errNotOurs = errors.New("a container of somebody else has the name of the mirror: it is left alone")
