package mirror

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
)

// What the steps of releases are told: two files in a volume that every container for releases mounts read-only at /run/qits-node-mirror. The runner of qits-system has begun
// this (qits-5518), and qits-release-service reads them (internal/stepdaemon/mirror.go), so their names and contents stay:
//
//   - release-waits is empty, or {"reason":"<text>","until":"<RFC 3339>"}: no step begins while there is a reason, until then at most.
//   - mirror-stopped is the time just before the mirror was last stopped: a step that ran then and failed runs again.
const (
	waitsFile   = "release-waits"
	stoppedFile = "mirror-stopped"

	holdReason    = "the node mirror is about to be replaced; release steps and image builds wait for that"
	notServedText = "the node mirror does not serve; a release step or an image build reads through it only, so it waits"

	cacheTag = "Signature: 8a477f597d28d172789f06886806bc55\n# This file is a cache directory tag created by nodes-agent.\n# For information about cache directory tags, see https://bford.info/cachedir/\n"

	writeTag = `write_tag() {
  [ -e "$1/CACHEDIR.TAG" ] && return 0
  printf '%s' '` + cacheTag + `' > "$1/CACHEDIR.TAG.tmp"
  chmod 0644 "$1/CACHEDIR.TAG.tmp"
  mv -n "$1/CACHEDIR.TAG.tmp" "$1/CACHEDIR.TAG" 2>/dev/null || rm -f "$1/CACHEDIR.TAG.tmp"
}
`

	// tellScript writes each file whole: a step reads the old content or the new one. "-" leaves a file as it is.
	tellScript = `set -e
umask 022
chmod 0755 ` + toldTarget + `
` + writeTag + `write_tag ` + toldTarget + `
put() {
  [ "$2" != - ] || return 0
  printf '%s' "$2" > ` + toldTarget + `/$1.tmp
  chmod 0644 ` + toldTarget + `/$1.tmp
  mv -f ` + toldTarget + `/$1.tmp ` + toldTarget + `/$1
}
put ` + waitsFile + ` "$WAITS"
put ` + stoppedFile + ` "$STOPPED"
`

	// lockScript has one helper at a time work on the directory, also one of the runner's.
	lockScript = `set -eu
umask 022
cd ` + hostRoot + `
mkdir -p mirror workspaces
chown 1000:1000 mirror workspaces
chmod 0755 mirror workspaces
for f in workspaces/.lock workspaces/.fill.gitconfig workspaces/CACHEDIR.TAG; do
  if [ -f "$f" ] && [ ! -L "$f" ]; then
    chown 1000:1000 "$f"
    chmod 0644 "$f"
  fi
done
exec 9> mirror/.lock
flock 9
rm -rf mirror/.githost.gone
`
	// makeScript makes the directory of the repositories. 1000 is the user of the mirror and workspaces so non-root hard-linking works.
	makeScript = writeTag + `rm -rf mirror/.githost.part
mkdir -p mirror/.githost.part
write_tag mirror/.githost.part
chown 1000:1000 mirror/.githost.part
chmod 0755 mirror/.githost.part
mv -T mirror/.githost.part mirror/githost
`
	prepareScript = lockScript + `if [ ! -d mirror/githost ]; then
` + makeScript + `else
` + writeTag + `chown 1000:1000 mirror/githost
chmod 0755 mirror/githost
write_tag mirror/githost
fi
`
	// prepareMirrorScript prepares the package cache, image cache, and status/routing directories under mirrorRoot with CACHEDIR.TAG.
	prepareMirrorScript = `set -eu
umask 022
cd ` + mirrorRoot + `
` + writeTag + `for d in artifacts images node-git; do
  mkdir -p "$d"
  chown 1000:1000 "$d"
  chmod 0755 "$d"
  write_tag "$d"
done
`
	// emptyGitScript ends the repositories, each at once for whoever looks. What a workspace has linked stays with it. The directory itself stays too, as a container that runs keeps
	// Docker's mount of it: on another one of that name, the mirror could not start beside that container (nodes-96).
	emptyGitScript = lockScript + `if [ ! -d mirror/githost ]; then
` + makeScript + `fi
mkdir mirror/.githost.gone
find mirror/githost -mindepth 1 -maxdepth 1 -exec mv {} mirror/.githost.gone/ ';'
[ -z "$(ls -A mirror/githost)" ]
` + writeTag + `write_tag mirror/githost
`
	// deleteGitScript deletes what emptyGitScript has put aside, which every helper with the lock does first. The repositories are empty without it, so what it leaves is for the next one.
	deleteGitScript = lockScript
	emptyScript     = "set -eu\numask 022\nfind " + toldTarget + " -mindepth 1 -maxdepth 1 -exec rm -rf {} +\n" + writeTag + "write_tag " + toldTarget + "\n"

	helperMax = 2 * time.Minute
	tellMax   = 30 * time.Second
	emptyMax  = 10 * time.Minute
	// notServedFor is how far ahead a wait ends while the mirror does not serve; it is moved on.
	notServedFor = 5 * time.Minute
)

// told is what release-waits says, as far as this process has written it. until is by the clock of the machine alone (Round(0)), as the step daemon reads it: the other clock of a
// time.Time stands still while the machine is suspended (nodes-110).
type told struct {
	known  bool
	reason string
	until  time.Time
}

// tell writes release-waits, and with stops the time of now into mirror-stopped. Every call is a container that runs for a moment, so what is there already is not written again.
func (l *Loop) tell(ctx context.Context, o objects, image, reason string, until time.Time, stops bool) error {
	content, stopped := "", "-"
	if reason != "" {
		raw, _ := json.Marshal(struct { // two strings: it cannot fail
			Reason string `json:"reason"`
			Until  string `json:"until"`
		}{reason, until.UTC().Format(time.RFC3339)})
		content = string(raw)
	}
	if stops {
		stopped = l.host.Now().UTC().Format(time.RFC3339Nano)
	}
	l.told.known = false
	if err := l.helper(ctx, image, helper{script: tellScript, dir: toldDirectory, env: []string{"WAITS=" + content, "STOPPED=" + stopped}, within: tellMax}, o); err != nil {
		return fmt.Errorf("the steps of releases could not be told of the mirror: %w", err)
	}
	l.told = told{known: true, reason: reason, until: until.Round(0)}
	return nil
}

// keepTold has the steps wait while the mirror does not serve or a reset is not at its end, and go on then.
func (l *Loop) keepTold(ctx context.Context, o objects, c *engine.Container, serves bool) error {
	serves = serves && l.notes.Emptied == nil
	now, reason, until := l.host.Now(), "", time.Time{}
	ahead, least := notServedFor, notServedFor/2
	if l.notes.Emptied != nil {
		ahead, least = refillHold, refillLeast
	}
	if !serves {
		reason, until = notServedText, now.Add(ahead)
	}
	if l.told.known && l.told.reason == reason && (serves || l.told.until.Sub(now) > least) {
		return nil
	}
	return l.tell(ctx, o, c.ImageID, reason, until, false)
}

// holdRefill is hold for a reset: the steps wait until the mirror is full again, however long this process is away meanwhile, up to refillHold.
func (l *Loop) holdRefill(ctx context.Context, o objects, image string, stops bool) error {
	now := l.host.Now()
	if err := l.tell(ctx, o, image, holdReason, now.Add(refillHold), stops); err != nil {
		return err
	}
	return l.holdBuilds(ctx, o, now.Add(buildsHold))
}

// hold has no step and no image build begin until then: steps by the file, the runner's builds by a volume that it looks for. stops is that of tell.
func (l *Loop) hold(ctx context.Context, o objects, image string, until time.Time, stops bool) error {
	if err := l.tell(ctx, o, image, holdReason, until, stops); err != nil {
		return err
	}
	return l.holdBuilds(ctx, o, until)
}

// holdBuilds has no image build of the runner begin until then. The runner does not believe one of more than 15 minutes (HoldAhead there).
func (l *Loop) holdBuilds(ctx context.Context, o objects, until time.Time) error {
	if err := l.docker.RemoveVolume(ctx, o.hold); err != nil && !engine.IsNotFound(err) {
		return err
	}
	_, err := l.docker.CreateVolume(ctx, o.hold, map[string]string{labelUntil: until.UTC().Format(time.RFC3339)})
	l.held, l.heldUntil = true, time.Time{}
	if err == nil {
		l.heldUntil = until.Round(0) // as told.until
	}
	return err
}

// staysHeld has steps and image builds wait on while the mirror fills after a reset. The runner knows a mirror that served before as one that still does, so its builds need the volume.
func (l *Loop) staysHeld(ctx context.Context, o objects, c *engine.Container) error {
	err := l.keepTold(ctx, o, c, false)
	if now := l.host.Now(); l.heldUntil.Sub(now) <= buildsLeast {
		err = errors.Join(err, l.holdBuilds(ctx, o, now.Add(buildsHold)))
	}
	return err
}

// release ends a hold. The file is for keepTold.
func (l *Loop) release(ctx context.Context, o objects) {
	if err := l.docker.RemoveVolume(ctx, o.hold); err != nil && !engine.IsNotFound(err) {
		l.log.Warn("the hold of the mirror stays until its time is over", "error", err)
		return
	}
	l.held, l.heldUntil = false, time.Time{}
}

// helper is a script that the image of the mirror runs as root, for what only root in a container can write: this process may not.
type helper struct {
	script     string
	env        []string
	dir        string // mounted at toldTarget
	hostRoot   bool
	mirrorRoot bool
	within     time.Duration
}

func (l *Loop) helper(ctx context.Context, image string, h helper, o objects) (err error) {
	spec := engine.Spec{Name: o.helperOf + random(), Image: image, Entrypoint: []string{"/bin/sh", "-c", h.script}, Env: h.env, User: "0:0", NetworkMode: "none",
		Labels: map[string]string{labelHelper: o.base}}
	if h.dir != "" {
		spec.Mounts = append(spec.Mounts, engine.Mount{Directory: h.dir, Target: toldTarget, Create: true})
	}
	if h.hostRoot {
		spec.Mounts = append(spec.Mounts, engine.Mount{Directory: hostRoot, Target: hostRoot, Create: true})
	}
	if h.mirrorRoot {
		spec.Mounts = append(spec.Mounts, engine.Mount{Directory: mirrorRoot, Target: mirrorRoot, Create: true})
	}
	id, _, err := l.docker.Create(ctx, spec)
	if err != nil {
		return err
	}
	defer func() {
		after, cancel := context.WithTimeout(context.WithoutCancel(ctx), tellMax)
		defer cancel()
		if gone := l.docker.Remove(after, id, engine.Removal{Force: true, AnonymousVolumes: true}); gone != nil && !engine.IsNoContainer(gone) {
			l.log.Warn("a helper of the mirror stays for now", "container", id, "error", gone)
		}
	}()
	if _, err := l.docker.Start(ctx, id); err != nil {
		return err
	}
	for end := time.Now().Add(h.within); ; {
		d, err := l.docker.Inspect(ctx, id)
		switch {
		case err != nil:
			return err
		case !d.State.Running && d.State.ExitCode != 0:
			return fmt.Errorf("the helper ended with %d%s", d.State.ExitCode, l.lastWords(ctx, id))
		case !d.State.Running && d.State.Status != engine.StateCreated:
			return nil
		case time.Now().After(end):
			return errors.New("the helper did not end within " + h.within.String())
		}
		if !l.waits(ctx) {
			return ctx.Err()
		}
	}
}

// lastWords is the last line that a helper has said. It knows no secret.
func (l *Loop) lastWords(ctx context.Context, id string) string {
	logs, err := l.docker.Logs(ctx, id, engine.LogOptions{Tail: 1})
	if err != nil || len(logs.Lines) == 0 {
		return ""
	}
	return ": " + strings.TrimSpace(logs.Lines[len(logs.Lines)-1].Text)
}

func random() string {
	var raw [4]byte
	_, _ = rand.Read(raw[:])
	return hex.EncodeToString(raw[:])
}
