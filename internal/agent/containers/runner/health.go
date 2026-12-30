package runner

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"time"

	"golang.org/x/sys/unix"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
)

// Whether this machine can take new containers (nodes-145, docs/contract.md section 14.14). The control service gives it none while something here says
// no, and what runs goes on. Nothing is tried out for it: it is what the real containers showed, and how much room the disk has. What is slow, or gives no
// answer in time, is no fault: a machine under load is well.

const (
	// diskLeast is the least room for Docker's files: about one large image. A disk that fell below it is good again only at diskGood, or it would go to and fro.
	diskLeast = 5 << 30
	diskGood  = 8 << 30
	// Docker makes no containers here once faultsAtLeast of them failed by the machine, of at least two images, with none in between that started: one image,
	// or one request, can have the fault itself.
	faultsAtLeast = 3
	// restFor is how long it gets no new ones then. After that the next one shows how it is: if that fails too, it is the same again at once. When none comes for
	// as long again, that is forgotten: a failure days later is one like any other.
	restFor = 10 * time.Minute
	// patience is how long Docker may take too long for its answers before it counts as away. One that refuses the connection is away at once.
	patience = 3 * time.Minute
)

// health is what the runner knows of that. The lock of the runner is over it.
type health struct {
	disk   string // why the disk is no good, "" when it is or nobody knows
	faults []fault
	until  time.Time // no new containers before
	trial  bool      // it was so, and nothing has started since. It holds for restFor after until
	told   []control.HealthProblem
}

type fault struct {
	at          time.Time
	image, text string
}

// notTheMachine are failures of a call to Docker that say nothing of the machine: they are of the request, or of a machine that is only slow.
var notTheMachine = regexp.MustCompile(`(?i)deadline exceeded|time(d )? ?out|context canceled|already in use|already allocated|no such device|no such file|not found|permission denied|executable file|` +
	`OOM-killed|memory limit too low|exec format error|unable to find (user|group)|no matching entries|not a directory`)

// ofTheMachine reports whether a refusal of Docker's is most likely a fault of the machine.
func ofTheMachine(err error) bool {
	var e *engine.Error
	return errors.As(err, &e) && e.Status >= 500 && !notTheMachine.MatchString(e.Message)
}

// noStart notes that Docker could not make or start a container.
func (r *Runner) noStart(image string, err error, text string) {
	if !ofTheMachine(err) {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	h, now := &r.health, r.host.Now()
	h.trial = h.trial && now.Sub(h.until) <= restFor
	h.faults = append(slices.DeleteFunc(h.faults, func(f fault) bool { return now.Sub(f.at) > restFor }), fault{at: now, image: image, text: text})
	h.faults = h.faults[max(0, len(h.faults)-10):]
	another := slices.ContainsFunc(h.faults, func(f fault) bool { return f.image != image })
	if h.trial || len(h.faults) >= faultsAtLeast && another {
		h.until, h.trial = now.Add(restFor), true
	}
	r.tellHealth()
}

// started notes that Docker started a container: it can.
func (r *Runner) started() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.health.faults, r.health.until, r.health.trial = nil, time.Time{}, false
	r.tellHealth()
}

// looksAtDisk measures the room for Docker's files. A directory that this program does not see, as of a Docker in another machine, says nothing.
func (r *Runner) looksAtDisk(root string) {
	least, where := int64(-1), ""
	for _, dir := range []string{root, "/var/lib/containerd"} { // the images are there with Docker's newer store
		if dir == "" {
			continue
		}
		if free, err := r.o.Free(dir); err == nil && (least < 0 || free < least) {
			least, where = free, dir
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	h := &r.health
	switch {
	case least < 0 || least >= diskGood:
		h.disk = ""
	case least < diskLeast || h.disk != "":
		h.disk = fmt.Sprintf("the disk of %s has %d GiB free. Below %d GiB it takes nothing new, until it has %d GiB again", where, least>>30, int64(diskLeast)>>30, int64(diskGood)>>30)
	}
	r.tellHealth()
}

// problems are why the machine takes no new containers now. The lock is held.
func (r *Runner) problems() []control.HealthProblem {
	out := []control.HealthProblem{}
	if r.health.disk != "" {
		out = append(out, control.HealthProblem{Check: control.HealthDisk, Problem: r.health.disk})
	}
	if h := r.health; r.host.Now().Before(h.until) {
		text := "Docker could not make or start the last containers"
		if len(h.faults) > 0 {
			text += ": " + h.faults[len(h.faults)-1].text
		}
		out = append(out, control.HealthProblem{Check: control.HealthStart, Problem: clip(text)})
	}
	return out
}

// tellHealth lets a report go out when something is another. The lock is held.
func (r *Runner) tellHealth() {
	now := r.problems()
	if slices.Equal(now, r.health.told) {
		return
	}
	if len(now) > 0 {
		r.log.Warn("this machine takes no new containers now", "problems", now)
	} else {
		r.log.Info("this machine takes new containers again")
	}
	r.health.told = now
	r.host.Changed()
}

func free(dir string) (int64, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return 0, err
	}
	return int64(st.Bavail) * st.Bsize, nil //nolint:unconvert // of another type on another processor
}

// measureDisk is a part of measure: beside everything else, as a disk that is broken may never answer.
func (r *Runner) measureDisk(ctx context.Context) {
	r.mu.Lock()
	root := r.root
	r.mu.Unlock()
	if ctx.Err() == nil {
		r.looksAtDisk(root)
	}
}
