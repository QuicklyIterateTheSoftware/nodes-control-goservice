package runner

import (
	"context"
	"fmt"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
)

// The look before a memory limit goes down (nodes-69). With cgroup v2 the kernel kills when a new limit is below what is in use and
// cannot be taken back. That counts for the whole container: a server that a step left behind, and files in a tmpfs. The model is
// internal/leases/shrink.go of qits-system-runner-godaemon.

const (
	// lookDeadline is how long Docker may take over one look.
	lookDeadline = 8 * time.Second
	// shrinkMargin is what has to stay free below the lower limit, or a quarter of that when it is less: a limit can be 16 MiB.
	shrinkMargin = 32 << 20
	// shrinkSoon is the pause after the first look that found too much, and shrinkEvery the one after each later look.
	shrinkSoon  = 3 * time.Second
	shrinkEvery = 15 * time.Second
)

// raises reports whether a limit is certainly none below the one that the kernel has.
func (h held) raises(d *engine.Details, want int64) bool {
	return h.known(d) && want >= h.most && want >= d.Memory
}

// mayShrink looks whether the wanted limit can be set without the kernel killing anything. When not, the result is what the worker does
// instead. A change of the list ends the look: a wish for more never waits for it.
func (r *Runner) mayShrink(ctx context.Context, it *item, s *situation, d *engine.Details) (bool, result) {
	want := bytesOf(s.want)
	margin := min(shrinkMargin, want/4)
	look, cancel := context.WithTimeout(ctx, lookDeadline)
	defer cancel()
	r.mu.Lock()
	if it.forced { // the list is another one already
		r.mu.Unlock()
		return false, result{more: true}
	}
	it.stopLook = cancel
	r.mu.Unlock()
	st, err := r.docker.Stats(look, d.ID)
	need := st.MemoryHeld + st.MemoryUnwritten
	fits := err == nil && st.Measured && (st.MemoryLimit > 0 && st.MemoryLimit <= want || need+margin <= want)
	confirmed := false
	if err == nil && st.Measured && !fits && !s.held.is(d) && st.MemoryLimit <= d.Memory {
		confirmed = r.confirm(look, d)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	it.stopLook = nil
	if confirmed {
		it.held = held{d.ID, d.Memory, true}
	}
	if it.forced || ctx.Err() != nil || engine.IsNoContainer(err) {
		return false, result{more: ctx.Err() == nil}
	}
	why := ""
	switch {
	case err != nil && !s.held.known(d) && want > d.Memory:
		return true, result{} // more than Docker shows: that has to be a wish for more, which does not wait
	case err != nil:
		why = "what it uses cannot be read: " + words(err)
	case !st.Measured:
		why = "Docker does not say what it uses"
	case fits:
		return true, result{}
	default:
		why = fmt.Sprintf("%d MiB are in use that cannot be taken back, and %d MiB more have to stay free", mebibytes(need), mebibytes(margin))
		if st.MemoryHeld+margin <= want {
			why = fmt.Sprintf("%d MiB of its files have to be written to disk before", mebibytes(st.MemoryUnwritten))
		}
	}
	looks := 1
	if it.refused.looks > 0 {
		looks += it.refused.looks
	} else {
		r.log.Info("a lower memory limit waits", "container", s.want.ID, "mebibytes", s.want.MemoryMb, "why", why)
	}
	pause := shrinkEvery
	if looks == 1 {
		pause = shrinkSoon
	}
	it.refused = refusal{container: d.ID, bytes: want, until: r.host.Now().Add(pause), looks: looks,
		text: clip(fmt.Sprintf("its memory limit goes down to %d MiB once that kills nothing: %s", s.want.MemoryMb, why))}
	return false, result{more: true}
}

// confirm finds out which limit a container has that keeps it for now: it sends the one that Docker shows once more, which is none below the
// kernel's and so kills nothing. Docker carries the changes of a container out one after the other, so its answer says that none is under
// way any more. That the kernel has what Docker shows does not say so: of two changes without an answer the first can still come (nodes-94).
func (r *Runner) confirm(ctx context.Context, d *engine.Details) bool {
	// The swap is -1 when the kernel has no limit for it.
	_, err := r.docker.UpdateMemory(ctx, d.ID, d.Memory, max(d.MemorySwap, d.Memory))
	return err == nil
}

func mebibytes(n int64) int64 { return (n + 1<<20 - 1) >> 20 }
