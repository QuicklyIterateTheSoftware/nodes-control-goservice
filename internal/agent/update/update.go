// Package update is the third process on each node, `nodes-agent update`: it exchanges the program of the other two for the one that the control service
// offers, watches the new one, and puts the old one back when that does not work, without asking anybody.
//
// It runs from a file of its own, the keeper: a copy of the last program that has proven itself. So whatever becomes of the installed program, this one
// goes on. The design and its reasons are in nodes-17, and docs/contract.md, section 12, has the rules.
//
// Putting back needs no network, no control service and no space on the disk: before anything is exchanged, a copy of each file is beside it, and comes
// back by a renaming. The order is always so that a new program can run with an old unit for a moment, and never an old program with a new unit.
package update

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/service"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/statefile"
)

const (
	every = 5 * time.Minute // between two questions
	// soon is the time before the first question of a run, and between two tries of what has to work in the end.
	soon = 10 * time.Second
	// silent and unknown are the longest pauses after no answer, and after one that is none, as of a control service that does not know the door.
	silent, unknown = 5 * time.Minute, 30 * time.Minute
	// most is how often an offer is tried when nobody knows whether the program was the reason.
	most = 3
	// half is how long an exchange by the runner of qits-system counts as going on.
	half = time.Hour
	// pausing is the timer of a pause of the old VPN.
	pausing = "qits-node-tunnel-back.timer"
)

// Options are what the updater runs with. All but the first three are for tests; nil is the real thing.
type Options struct {
	Service        service.Service
	Version, Build string
	Log            *slog.Logger

	Disk Disk
	HTTP *http.Client
	// Systemctl runs that command and gives its output, and Program runs a program of the agent and gives its output and its exit code.
	Systemctl func(ctx context.Context, args ...string) (string, error)
	Program   func(ctx context.Context, path string, args ...string) (string, int, error)
	// Door gives the control service, as the node that this machine is, and what to call after each use.
	Door  func() (Door, func(), error)
	Now   func() time.Time
	Sleep func(ctx context.Context, d time.Duration) bool
	// Unit has the units of the running program: those of the keeper.
	Unit func(name string) []byte
}

func (o Options) withDefaults() Options {
	if o.Disk == nil {
		o.Disk = disk{}
	}
	if o.Systemctl == nil {
		o.Systemctl = systemctl
	}
	if o.Program == nil {
		o.Program = program
	}
	if o.Door == nil {
		o.Door = door(o.Service, o.HTTP)
	}
	if o.Now == nil {
		o.Now = func() time.Time { return time.Now().Round(0) } // without the monotonic clock, which stops while the machine sleeps
	}
	if o.Sleep == nil {
		o.Sleep = agent.Wait
	}
	if o.Unit == nil {
		o.Unit = func(name string) []byte {
			switch name {
			case service.Unit:
				return service.UnitFile()
			case service.DockerUnit:
				return service.DockerUnitFile()
			}
			return service.UpdateUnitFile()
		}
	}
	return o
}

// units are those that are exchanged with the program, with the arguments that print them. The third one is not: the keeper sees to its own.
var units = []struct {
	name, start string
	args        []string
}{
	{service.Unit, "/usr/local/bin/nodes-agent run", []string{"unit"}},
	{service.DockerUnit, "/usr/local/bin/nodes-agent docker", []string{"unit", "docker"}},
	{service.UpdateUnit, "/var/lib/nodes-agent-update/nodes-agent update", []string{"unit", "update"}},
}

const exchanged = 2 // of units

type updater struct {
	Options
	j      journal
	keeper file // this program

	at    os.FileInfo // of is
	is    file
	said  string
	pause time.Duration
	gone  int  // looks in a row that found no agent
	own   bool // the unit of this one was looked at

	locked bool
}

// lock is Service.Lock, which this program can take while it has it.
func (u *updater) lock(ctx context.Context, patience time.Duration) (unlock func(), err error) {
	if u.locked {
		return func() {}, nil
	}
	free, err := u.Service.Lock(ctx, patience)
	if err != nil {
		return nil, err
	}
	u.locked = true
	return func() { u.locked = false; free() }, nil
}

func (u *updater) staged() string { return filepath.Join(u.Service.UpdateDir(), "new") }

// Run runs until ctx ends, or until systemd has to start another program or another unit in its place.
func Run(ctx context.Context, o Options) error {
	u := &updater{Options: o.withDefaults()}
	var err error
	if u.keeper, err = identify(u.Service.Keeper()); err != nil {
		return fmt.Errorf("the program that this one runs: %w", err)
	}
	u.Log.Info("the updates of the agent start", "version", u.Version, "build", u.keeper.build)
	damaged := u.load()
	next, done := soon, false
	switch {
	case damaged:
		u.Log.Warn("the journal of the updates is damaged, and begins anew")
		done = u.guess(ctx)
	case u.j.Step != "":
		next, done = u.resume(ctx)
	default:
		u.clean()
	}
	if damaged || !exists(u.Service.Journal()) {
		u.note() // from now on systemd alone starts this
	}
	for !done && u.Sleep(ctx, next) {
		next, done = u.round(ctx)
	}
	return nil
}

// Check is what a new program has to do before it becomes the keeper: one question of its own to the control service, with what is true.
func Check(ctx context.Context, o Options) error {
	u := &updater{Options: o.withDefaults()}
	return u.ask(ctx)
}

func platform() string { return runtime.GOOS + "-" + runtime.GOARCH }

// ask is a question whose answer nobody follows, so it does not say that the installed program is proven: during an update it may be the new one.
func (u *updater) ask(ctx context.Context) error {
	is, err := u.installed()
	if err != nil {
		return err
	}
	door, close, err := u.Door()
	if err != nil {
		return err
	}
	defer close()
	_, err = door.Update(ctx, control.UpdateQuestion{Platform: platform(), Installed: is.build})
	return err
}

// installed is the program of the other two, which is read again only when it is another file.
func (u *updater) installed() (file, error) {
	now, err := os.Stat(u.Service.Binary())
	if err != nil {
		return file{}, err
	}
	if u.at != nil && os.SameFile(u.at, now) && u.at.Size() == now.Size() && u.at.ModTime().Equal(now.ModTime()) {
		return u.is, nil
	}
	is, err := identify(u.Service.Binary())
	if err == nil {
		u.at, u.is = now, is
	}
	return is, err
}

// say logs how it goes, once for as long as it stays so. what has nothing in it that is another one each time.
func (u *updater) say(what string, args ...any) {
	if u.said != what {
		u.said = what
		u.Log.Info(what, args...)
	}
}

// clean removes what an update leaves. Nothing is going on, or somebody else is at the files, and then the next time does it.
func (u *updater) clean() {
	unlock, err := u.lock(context.Background(), 0)
	if err != nil {
		return
	}
	defer unlock()
	for _, p := range u.Service.Backs() {
		for _, p := range []string{service.Back(p), service.Back(p) + statefile.TempSuffix, p + statefile.TempSuffix} {
			if exists(p) {
				u.warn("a file of an update is left", u.Disk.Remove(p))
			}
		}
	}
	own := u.Service.UnitPath(service.UpdateUnit)
	for _, p := range []string{u.staged(), u.staged() + statefile.TempSuffix, u.Service.Journal() + statefile.TempSuffix, own + statefile.TempSuffix} {
		if exists(p) {
			u.warn("a file of an update is left", u.Disk.Remove(p))
		}
	}
}

func (u *updater) warn(what string, err error) {
	if err != nil {
		u.Log.Warn(what, "error", err)
	}
}

// rest ends an update, whatever came of it.
func (u *updater) rest() {
	u.j.Step, u.j.Units, u.j.Reason = "", nil, ""
	u.note()
	u.clean()
}

// fails notes that the offer has failed, which the control service is told until there is another one.
func (u *updater) fails(reason string) {
	reason = oneLine(reason)
	u.Log.Warn("the update of the agent has failed", "version", u.j.Offer.Version, "reason", reason)
	u.j.Failed = &control.UpdateFailure{OfferedAt: u.j.Offer.OfferedAt, Reason: reason}
	u.rest()
}

// tried counts a try after which nobody knows whether the offer was the reason.
func (u *updater) tried(reason string) {
	if u.j.Tries++; u.j.Tries >= most {
		u.fails(fmt.Sprintf("%d tries: %s", most, reason))
		return
	}
	u.Log.Warn("the update of the agent is tried again later", "version", u.j.Offer.Version, "reason", oneLine(reason))
	u.rest()
}

// round asks once, and does what the control service says. next is when to come again, unless this program has to end.
func (u *updater) round(ctx context.Context) (next time.Duration, done bool) {
	if !u.own {
		if done := u.ownUnit(ctx); done {
			return 0, true
		}
	}
	is, err := u.installed()
	switch {
	case errors.Is(err, fs.ErrNotExist) && !u.Service.Installed():
		if u.gone++; u.gone > 1 { // else somebody may be at it
			return every, u.leave(ctx, "the agent is not installed here any more")
		}
		return time.Minute, false
	case err != nil:
		u.say("the installed agent cannot be read, and stays as it is", "error", err)
		return every, false
	}
	u.gone = 0
	if u.half(is) {
		u.say("the runner of qits-system is updating the agent")
		return time.Minute, false
	}
	switch p, err := u.look(ctx, service.Unit); {
	case err != nil:
		u.say("systemd does not say how the agent runs", "error", err)
		return every, false
	case p.stopped():
		u.say("somebody has stopped the agent, so it is not updated")
		return every, false
	}
	if is.sum != u.keeper.sum {
		return u.adopt(ctx, is)
	}
	door, close, err := u.Door()
	if err != nil {
		u.say("this machine is no node now", "error", err)
		return every, false
	}
	defer close()
	a, err := door.Update(ctx, control.UpdateQuestion{Platform: platform(), Installed: is.build, Proven: true, Failed: u.j.Failed})
	switch {
	case ctx.Err() != nil:
		return 0, false
	case err != nil:
		return u.unanswered(err), false
	}
	u.pause = 0
	next = every + rand.N(30*time.Second)
	switch {
	case a.Offer == nil && a.State == "current":
		u.say("the agent is up to date")
	case a.Offer == nil:
		u.say("the control service says to wait with updates", "reason", oneLine(a.Reason))
	case a.Offer.Build == is.build:
		u.say("the offered agent is installed already")
	case u.j.Failed != nil && u.j.Failed.OfferedAt.Equal(a.Offer.OfferedAt):
		u.say("the offered update has failed here, and waits for another offer")
	default:
		if u.j.Offer == nil || !same(*u.j.Offer, *a.Offer) {
			u.Log.Info("an update of the agent is offered", "version", a.Offer.Version, "build", a.Offer.Build)
			u.j = journal{Version: journalVersion, Offer: a.Offer}
		}
		if done := u.take(ctx, door); done {
			return 0, true
		}
		if u.j.Failed != nil { // tell it at once
			next = soon
		}
	}
	return next, false
}

// same reports whether it is the same offer: a time has more than one form.
func same(a, b control.UpdateOffer) bool {
	return a.SHA256 == b.SHA256 && a.OfferedAt.Equal(b.OfferedAt)
}

// unanswered is the pause after a question without an answer.
func (u *updater) unanswered(err error) time.Duration {
	longest := silent
	var refusal *control.Refusal
	switch {
	case errors.As(err, &refusal) && refusal.Status == http.StatusNotFound:
		longest = unknown
		u.say("the control service knows no updates of this agent")
	case errors.As(err, &refusal):
		longest = unknown
		u.say(fmt.Sprintf("the control service refuses to say anything of updates: %d %s", refusal.Status, refusal.Code), "error", err)
	case errors.Is(err, control.ErrNoAnswer):
		longest = unknown
		u.say("the control service says nothing of updates that can be read")
	default:
		u.say("the control service does not answer the question about updates", "error", err)
	}
	u.pause = min(max(2*u.pause, time.Minute), longest)
	if refusal != nil {
		return max(u.pause, refusal.RetryAfter)
	}
	return u.pause
}

// half reports whether the runner of qits-system is in the middle of an exchange, by its own rule: its mark names the installed program.
func (u *updater) half(is file) bool {
	mark := u.Service.Binary() + ".swap"
	info, err := os.Stat(mark)
	if err != nil || u.Now().Sub(info.ModTime()) > half {
		return false
	}
	raw, err := statefile.Read(mark, 4096)
	return err != nil || strings.Contains(string(raw), is.sum)
}

// ownUnit puts the unit of this program in the place of the one that it was started with, which is of the keeper before it.
func (u *updater) ownUnit(ctx context.Context) (done bool) {
	path, want := u.Service.UnitPath(service.UpdateUnit), u.Unit(service.UpdateUnit)
	unlock, err := u.lock(ctx, 0)
	if err != nil {
		return false
	}
	defer unlock()
	u.own = true // a failure is not tried again before the next start
	if now, err := statefile.Read(path, 1<<20); err != nil || string(now) == string(want) {
		return false // a missing one, or a link, is of a person
	}
	if err := u.Disk.Replace(path, 0o644, bytesOf(want)); err != nil {
		u.warn("the unit of the updates stays the old one", err)
		return false
	}
	if _, err := u.Systemctl(ctx, "daemon-reload"); err != nil {
		u.warn("the new unit of the updates counts later", err)
		return false
	}
	return true
}

// adopt makes a program that somebody has installed by hand, or that the runner has put there, the keeper, once it works. It is never put back.
func (u *updater) adopt(ctx context.Context, is file) (next time.Duration, done bool) {
	later := func(why string, args ...any) (time.Duration, bool) {
		u.say("somebody has installed another agent, which is not kept yet: "+why, args...)
		u.pause = min(max(2*u.pause, time.Minute), unknown)
		return u.pause, false
	}
	path := u.Service.Binary()
	switch out, code, err := u.Program(ctx, path, "unit", "update"); {
	case err != nil:
		return later("it does not start", "error", err)
	case code == 2: // it does not know that
		if version, code, err := u.Program(ctx, path, "version"); err != nil || code != 0 || version == "" {
			return later("it does not start")
		}
		if now, err := u.installed(); err != nil || now != is || u.half(is) {
			return later("it is another one again")
		}
		return every, u.leave(ctx, "the installed agent is from before the updates by the agent itself")
	case code != 0 || !starts([]byte(out), units[2].start):
		return later("it prints no unit for its updates")
	}
	switch v, why := u.prove(ctx, before{Network: true}, "", is.sum); v {
	case good:
	case ended:
		return 0, false
	case bad:
		return later(why)
	default:
		return time.Minute, false
	}
	if why := u.confirm(ctx, path); why != "" {
		return later(why)
	}
	if ctx.Err() != nil {
		return 0, false
	}
	unlock, err := u.lock(ctx, 0)
	if err != nil {
		return time.Minute, false
	}
	defer unlock()
	if err := u.Disk.Replace(u.staged(), 0o755, copyOf(path)); err != nil {
		return later("it cannot be copied", "error", err)
	}
	if copied, err := identify(u.staged()); err != nil || copied != is {
		return later("it is another one again")
	}
	if err := u.Disk.Rename(u.staged(), u.Service.Keeper()); err != nil {
		return later("it cannot be copied", "error", err)
	}
	u.Log.Info("the installed agent works, and is kept", "build", is.build)
	u.j = journal{Version: journalVersion}
	u.rest()
	return 0, true
}

func starts(unit []byte, command string) bool {
	return len(unit) < 64<<10 && strings.Contains("\n"+string(unit)+"\n", "\nExecStart="+command+"\n")
}

// leave takes the updater off: the installed program does not know it, so nobody else would.
func (u *updater) leave(ctx context.Context, why string) (done bool) {
	unlock, err := u.lock(ctx, 0)
	if err != nil {
		return false
	}
	defer unlock()
	// The unit first: without it, the next program that knows the updater installs it anew. The link alone starts nothing.
	unit := u.Service.UnitPath(service.UpdateUnit)
	for _, p := range []string{unit, filepath.Join(filepath.Dir(unit), "multi-user.target.wants", service.UpdateUnit)} {
		if err := u.Disk.Remove(p); err != nil {
			u.warn("the updates of the agent cannot be taken off", err)
			return false
		}
	}
	u.Log.Info("the updates of the agent take themselves off", "reason", why)
	u.clean()
	u.warn("a file of the updates is left", errors.Join(u.Disk.Remove(u.Service.Journal()), u.Disk.Remove(u.Service.Keeper())))
	_, err = u.Systemctl(ctx, "daemon-reload")
	if err == nil {
		_, err = u.Systemctl(ctx, "stop", "--no-block", service.UpdateUnit)
	}
	u.warn("systemd ends the updates with the next start of the machine", err)
	u.Sleep(ctx, soon) // systemd ends this program meanwhile
	return true
}

// final is of an offer that cannot work, however often it is tried.
type final struct{ error }

// take carries an offer out. It is done when this program is not the keeper any more.
func (u *updater) take(ctx context.Context, door Door) (done bool) {
	if u.paused(ctx) {
		return false
	}
	now, ok := u.notes(ctx)
	switch {
	case !ok:
		return false
	case u.j.Cuts+u.j.Tries > 0 && (u.j.Before.Network && !now.Network || u.j.Before.Docker && now.Runs && !now.Docker):
		u.say("the update of the agent is tried again once the agent has contact")
		return false
	}
	u.j.Before = now
	files, err := u.fetch(ctx, door)
	if ctx.Err() != nil {
		u.clean()
		return false
	}
	var refusal *control.Refusal
	switch {
	case err == nil:
	case errors.As(err, &final{}):
		u.fails(err.Error())
		return false
	case errors.Is(err, control.ErrWrite), errors.Is(err, errOther):
		u.tried(err.Error())
		return false
	default: // the way there: with the next question again, and nothing is counted
		if errors.As(err, &refusal) {
			err = refusal
		}
		u.say("the new agent could not be downloaded", "error", err)
		u.clean()
		return false
	}
	switch why, changed, err := u.exchange(ctx, files); {
	case err != nil && !changed && errors.Is(err, errNotNow):
		u.say("the update of the agent waits: " + err.Error())
		u.clean()
		return false
	case err != nil && !changed:
		u.tried("nothing was changed: " + err.Error())
		return false
	case why != "":
		return u.back(ctx, why)
	}
	return u.watch(ctx)
}

var (
	errOther  = errors.New("the downloaded program is not the offered one")
	errNotNow = errors.New("something else is at the agent")
)

// paused reports whether the old VPN is paused: then this machine is reached through the agent alone, and nothing is exchanged.
func (u *updater) paused(ctx context.Context) bool {
	if out, _ := u.Systemctl(ctx, "is-active", pausing); strings.TrimSpace(out) == "active" {
		u.say("the old VPN is paused, so the agent is not updated now")
		return true
	}
	return false
}

// fetch downloads the offered program and tries it, before anything changes. It returns the units that the program prints.
func (u *updater) fetch(ctx context.Context, door Door) (files map[string][]byte, err error) {
	offer := u.j.Offer
	var refused error
	if err := u.Disk.Replace(u.staged(), 0o755, func(to io.Writer) error {
		refused = door.Program(ctx, platform(), to)
		return refused
	}); err != nil {
		if refused == nil { // the disk
			err = errors.Join(control.ErrWrite, err)
		}
		return nil, err
	}
	is, err := identify(u.staged())
	switch {
	case err != nil:
		return nil, errors.Join(control.ErrWrite, err)
	case is.sum != offer.SHA256:
		return nil, errOther
	case is.build != offer.Build:
		return nil, final{errors.New("the new program names another build")}
	}
	ask := func(args ...string) (string, error) {
		out, code, err := u.Program(ctx, u.staged(), args...)
		switch {
		case err != nil:
			return "", errors.Join(control.ErrWrite, fmt.Errorf("the new program does not run on this machine: %w", err))
		case code != 0:
			return "", final{fmt.Errorf("the new program does not know %s", strings.Join(args, " "))}
		}
		return out, nil
	}
	version, err := ask("version")
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(version) != offer.Version {
		return nil, final{errors.New("the new program names another version")}
	}
	files = map[string][]byte{}
	for _, unit := range units {
		out, err := ask(unit.args...)
		if err != nil {
			return nil, err
		}
		if !starts([]byte(out), unit.start) {
			return nil, final{fmt.Errorf("the new program prints no %s", unit.name)}
		}
		files[unit.name] = []byte(out)
	}
	return files, nil
}

// exchange puts the new files in the place of the old ones, and starts both processes anew. why is what went wrong then. An error is of before:
// changed says whether a file is another one already.
func (u *updater) exchange(ctx context.Context, files map[string][]byte) (why string, changed bool, err error) {
	unlock, err := u.lock(ctx, 0)
	if errors.Is(err, service.ErrBusy) {
		return "", false, errNotNow
	}
	if err != nil {
		return "", false, err
	}
	defer unlock()
	is, err := u.installed()
	if err != nil {
		return "", false, err
	}
	p, err := u.look(ctx, service.Unit)
	if err != nil {
		return "", false, err
	}
	if is.sum != u.keeper.sum || u.half(is) || p.stopped() || p.active == "deactivating" || u.paused(ctx) {
		return "", false, errNotNow
	}
	// Both change nothing. Where this may not do them, it could not put anything back either.
	for _, args := range [][]string{{"daemon-reload"}, {"reset-failed", service.Unit}} {
		if _, err := u.Systemctl(ctx, args...); err != nil {
			return "", false, err
		}
	}
	for _, p := range u.Service.Backs() {
		mode := fs.FileMode(0o644)
		if p == u.Service.Binary() {
			mode = 0o755
		}
		if !regular(p) { // a node without the service for containers, or with a link that masks it
			if p == u.Service.Binary() {
				return "", false, errors.New("the program is a link")
			}
			continue
		}
		if err := u.Disk.Replace(service.Back(p), mode, copyOf(p)); err != nil {
			return "", false, err
		}
	}
	if kept, err := identify(service.Back(u.Service.Binary())); err != nil || kept.sum != u.keeper.sum {
		return "", false, errors.New("the old program could not be kept")
	}
	if ctx.Err() != nil { // the last moment to end
		return "", false, errNotNow
	}
	u.j.Step, u.j.Reason, u.j.Units = exchanging, "", map[string]string{}
	for _, unit := range units[:exchanged] {
		u.j.Units[unit.name] = sumOf(files[unit.name])
	}
	if err := u.save(); err != nil {
		u.j.Step = ""
		return "", false, err
	}
	ctx = context.WithoutCancel(ctx)
	u.Log.Info("the new agent is installed; connections pause for some seconds", "version", u.j.Offer.Version)
	// The program first: it can run with the old unit.
	if err := u.Disk.Replace(u.Service.Binary(), 0o755, copyOf(u.staged())); err != nil {
		return "the new program could not be installed: " + err.Error(), true, nil
	}
	for _, unit := range units[:exchanged] {
		if path := u.Service.UnitPath(unit.name); regular(path) {
			if err := u.Disk.Replace(path, 0o644, bytesOf(files[unit.name])); err != nil {
				return "a new unit could not be installed: " + err.Error(), true, nil
			}
		}
	}
	if err := u.restart(ctx); err != nil {
		return "it could not be started: " + err.Error(), true, nil
	}
	u.j.Step = proving
	u.note()
	return "", true, nil
}

// restart starts both processes with the files that are there, but none that a person has stopped.
func (u *updater) restart(ctx context.Context) error {
	if _, err := u.Systemctl(ctx, "daemon-reload"); err != nil {
		return err
	}
	for _, unit := range units[:exchanged] {
		p, err := u.look(ctx, unit.name)
		if err != nil {
			return err
		}
		if p.stopped() || p.active == "deactivating" {
			continue
		}
		if _, err := u.Systemctl(ctx, "restart", unit.name); err != nil {
			return err
		}
	}
	return nil
}

// watch proves the new program. It becomes the keeper, or the old one comes back.
func (u *updater) watch(ctx context.Context) (done bool) {
	v, why := u.prove(ctx, u.j.Before, u.j.Offer.Version, u.j.Offer.SHA256)
	if v == good {
		if why = u.confirm(ctx, u.Service.Binary()); why != "" {
			v = bad
		} else if ctx.Err() != nil {
			v = ended
		}
	}
	switch v {
	case good:
		if done, why = u.keep(ctx); why != "" {
			return u.back(ctx, why)
		}
		return done
	case bad:
		return u.back(ctx, why)
	case stopped:
		u.Log.Info("somebody has stopped the agent during its update, so the old program is put back, and stays stopped")
		return u.back(ctx, "")
	case other:
		u.abandon(ctx)
	case ended:
		// With the machine: then the proof begins anew. But when a person has switched the updates off, nobody would watch any more.
		if u.Service.UpdaterInstalled() && !u.Service.UpdaterEnabled() {
			return u.back(ctx, "")
		}
	}
	return false
}

// confirm lets a program ask the control service itself: one that cannot do that could never be updated again. It says what is wrong, "" for nothing.
func (u *updater) confirm(ctx context.Context, path string) string {
	failed, silent := 0, 0
	for {
		_, code, err := u.Program(ctx, path, "update", "--check")
		if err == nil && code == 0 {
			return ""
		}
		if u.ask(ctx) == nil { // and this one can
			failed++
		} else {
			silent++
		}
		switch {
		case failed >= most:
			return "it could not ask for its next update"
		case silent >= 2*most:
			return "the control service did not answer its updates"
		}
		if !u.Sleep(ctx, 2*soon) {
			return ""
		}
	}
}

// keep makes the new program the keeper, by one renaming. why is what stands against it, and is "" when somebody has installed another program meanwhile.
func (u *updater) keep(ctx context.Context) (done bool, why string) {
	unlock, err := u.lock(ctx, 2*time.Minute)
	if err != nil {
		return false, "the new program could not be kept: " + err.Error()
	}
	defer unlock()
	is, err := u.installed()
	if err != nil {
		return false, "the new program could not be kept: " + err.Error()
	}
	if is.sum != u.j.Offer.SHA256 {
		u.forget()
		return false, ""
	}
	if again, err := identify(u.staged()); err != nil || again != is { // it was written down, and is another one now
		return false, "the new program could not be kept: its copy is gone"
	}
	if err := u.Disk.Rename(u.staged(), u.Service.Keeper()); err != nil {
		return false, "the new program could not be kept: " + err.Error()
	}
	u.Log.Info("the new agent works, and is kept", "version", u.j.Offer.Version, "build", u.j.Offer.Build)
	u.j = journal{Version: journalVersion}
	u.rest()
	return true, ""
}

// back puts the old files back and starts the old program, as often as it takes. With a reason it then finds out whether the new one was at fault.
func (u *updater) back(ctx context.Context, reason string) (done bool) {
	if reason != "" {
		u.Log.Warn("the new agent does not work, and the old one is put back", "version", u.j.Offer.Version, "reason", oneLine(reason))
	}
	u.j.Step, u.j.Reason = restoring, oneLine(reason)
	u.note() // without space it goes on all the same: whoever begins anew sees that the files do not fit
	for pause := soon; ; pause = min(2*pause, time.Minute) {
		ours, err := u.restore(context.WithoutCancel(ctx))
		if err == nil && !ours {
			u.abandon(ctx)
			return false
		}
		if err == nil {
			break
		}
		u.Log.Error("THE OLD AGENT CANNOT BE PUT BACK YET; this goes on", "error", err)
		if !u.Sleep(ctx, pause) {
			return false
		}
	}
	if reason == "" {
		u.rest()
		return false
	}
	u.j.Step = judging
	u.note()
	return u.judge(ctx)
}

// restore puts the old files back once. ours is false when a person has installed another program meanwhile, or has taken the agent off.
func (u *updater) restore(ctx context.Context) (ours bool, err error) {
	unlock, err := u.lock(ctx, time.Minute)
	if err != nil {
		return true, err
	}
	defer unlock()
	is, err := u.installed()
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return true, err
	}
	if err == nil && is.sum != u.keeper.sum && is.sum != u.j.Offer.SHA256 || !u.Service.Installed() {
		return false, nil
	}
	// The units first, and by renaming, which needs no space.
	for _, unit := range units[:exchanged] {
		path := u.Service.UnitPath(unit.name)
		switch now, err := statefile.Read(path, 1<<20); {
		case errors.Is(err, fs.ErrNotExist): // there was none, or somebody has removed it
		case exists(service.Back(path)):
			if err := u.Disk.Rename(service.Back(path), path); err != nil {
				return true, err
			}
		case err == nil && sumOf(now) == u.j.Units[unit.name] && string(now) != string(u.Unit(unit.name)):
			if err := u.Disk.Replace(path, 0o644, bytesOf(u.Unit(unit.name))); err != nil {
				return true, err
			}
		}
	}
	path := u.Service.Binary()
	if is.sum != u.keeper.sum {
		if kept, err := identify(service.Back(path)); err == nil && kept.sum == u.keeper.sum {
			err = u.Disk.Rename(service.Back(path), path)
			if err != nil {
				return true, err
			}
		} else if err := u.Disk.Replace(path, 0o755, copyOf(u.Service.Keeper())); err != nil {
			return true, err
		}
	}
	return true, u.restart(ctx)
}

// judge watches the old program after a new one that did not work: does it do better, then the new one is at fault. Else it was the network or the
// control service, and the same offer is tried again.
func (u *updater) judge(ctx context.Context) (done bool) {
	reason := u.j.Reason
	switch v, why := u.prove(ctx, u.j.Before, "", u.keeper.sum); v {
	case good:
		for range most {
			if u.ask(ctx) == nil {
				u.fails(reason + "; the old one was put back, and works")
				return false
			}
			if !u.Sleep(ctx, 2*soon) {
				return false
			}
		}
		u.tried(reason + "; the control service does not answer the old one either")
	case bad:
		u.tried(reason + "; the old one was put back, and does no better: " + why)
	case stopped:
		u.rest()
	case other:
		u.abandon(ctx)
	case ended:
	}
	return false
}

// abandon ends an update after which a person has installed another program: that one stays.
func (u *updater) abandon(ctx context.Context) {
	if unlock, err := u.lock(ctx, time.Minute); err == nil {
		defer unlock()
	}
	u.forget()
}

func (u *updater) forget() {
	u.Log.Info("somebody has installed another agent during the update: it stays")
	u.j = journal{Version: journalVersion}
	u.rest()
}

// resume goes on with an update that was cut off.
func (u *updater) resume(ctx context.Context) (next time.Duration, done bool) {
	step := u.j.Step
	is, err := u.installed()
	u.Log.Warn("an update of the agent was cut off", "version", u.j.Offer.Version, "during", step)
	switch {
	case u.keeper.sum == u.j.Offer.SHA256: // this is the new one, so it was complete
		u.j = journal{Version: journalVersion}
		u.rest()
		return soon, false
	case err == nil && is.sum != u.keeper.sum && is.sum != u.j.Offer.SHA256:
		u.abandon(ctx)
		return soon, false
	case step == judging && err == nil && is.sum == u.keeper.sum:
		return soon, u.judge(ctx)
	case step == restoring || step == judging:
		return soon, u.back(ctx, u.j.Reason)
	}
	u.j.Cuts++
	switch {
	case u.j.Cuts >= most:
		done = u.back(ctx, "")
		if !done && u.j.Step == "" && u.j.Offer != nil {
			u.fails(fmt.Sprintf("it was cut off %d times", u.j.Cuts))
		}
	case step == proving && err == nil && is.sum == u.j.Offer.SHA256 && u.fit():
		u.note()
		done = u.watch(ctx)
	default:
		done = u.back(ctx, "")
	}
	return soon, done
}

// fit reports whether the units are those of the offer.
func (u *updater) fit() bool {
	for _, unit := range units[:exchanged] {
		if path := u.Service.UnitPath(unit.name); regular(path) {
			if now, err := statefile.Read(path, 1<<20); err != nil || sumOf(now) != u.j.Units[unit.name] {
				return false
			}
		}
	}
	return true
}

// guess is for a damaged journal. A program that is the one of the last download, and not the keeper, was not proven.
func (u *updater) guess(ctx context.Context) (done bool) {
	is, err := u.installed()
	staged, err2 := identify(u.staged())
	if err == nil && err2 == nil && is.sum == staged.sum && is.sum != u.keeper.sum && exists(service.Back(u.Service.Binary())) {
		u.j.Offer = &control.UpdateOffer{SHA256: staged.sum, Build: staged.build}
		u.j.Units = map[string]string{}
		done = u.back(ctx, "")
		u.j.Offer = nil
		return done
	}
	// Either the old one was just put back, or nothing was going on. Only a start says for sure that it runs.
	if err == nil && is.sum == u.keeper.sum {
		if unlock, err := u.lock(ctx, 0); err == nil {
			u.warn("the agent could not be started again", u.restart(context.WithoutCancel(ctx)))
			unlock()
		}
	}
	u.clean()
	return false
}
