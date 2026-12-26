package runner

import (
	"context"
	"errors"
	"regexp"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/containers"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
)

// pullPauses are those between the tries when the network fails.
var pullPauses = []time.Duration{5 * time.Second, 20 * time.Second}

// pull is one of an image, for all containers that wait for it. The Runner's lock guards it.
type pull struct {
	login  containers.Login // empty for none
	users  int
	cancel context.CancelFunc
	ended  chan struct{}
	err    error // once it has ended
	now    engine.Progress
}

// pullFailure is of a pull that is not tried again.
type pullFailure struct{ reason string }

func (e *pullFailure) Error() string { return e.reason }

// fetch gets the image of a container. The old container runs on meanwhile.
func (r *Runner) fetch(ctx context.Context, id string, it *item, s *situation, secrets containers.Secrets) result {
	w := s.want
	mine, stop := context.WithCancel(ctx)
	defer stop()
	r.mu.Lock()
	if !stillPulls(r.wanted[id], w.Spec.Image) { // the list has changed since the decision
		r.mu.Unlock()
		return result{more: true}
	}
	it.stopPull, it.pullOf = stop, w.Spec.Image
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		it.stopPull, it.pull = nil, nil
		r.host.Changed()
	}()

	err := r.pullImage(mine, it, w.Spec.Image, secrets.Login)
	var failure *pullFailure
	switch {
	case ctx.Err() != nil:
		return result{}
	case err == nil:
		if _, err := r.docker.Image(ctx, w.Spec.Image); engine.IsNotFound(err) && !r.vanishes(it, w.Generation) {
			return r.fails(ctx, id, w.Generation, "the image "+w.Spec.Image+" was pulled, and Docker does not have it")
		}
		return result{more: true}
	case mine.Err() != nil: // it is not wanted any more
		return result{more: true}
	case errors.As(err, &failure):
		return r.fails(ctx, id, w.Generation, "the image "+w.Spec.Image+" could not be pulled: "+veilOf(secrets).text(failure.reason))
	}
	return r.blame(ctx, "the image cannot be pulled", err)
}

// pullImage waits for the pull of an image, and starts it unless one runs already. That one ends when nobody waits for it any more.
func (r *Runner) pullImage(ctx context.Context, it *item, image string, with *containers.Login) error {
	login := containers.Login{}
	if with != nil {
		login = *with
	}
	key := image
	if ref, err := engine.ParseReference(image); err == nil {
		key = ref.String()
	}
	for {
		r.mu.Lock()
		p := r.pulls[key]
		if p == nil {
			p = r.beginPull(key, image, login)
		}
		joined := p.login == login && p.users >= 0
		if joined {
			p.users++
		}
		it.pull = p
		r.host.Changed()
		r.mu.Unlock()

		select {
		case <-p.ended:
		case <-ctx.Done():
		}
		r.mu.Lock()
		if joined {
			if p.users--; p.users == 0 {
				p.users = -1 // nobody joins any more
				p.cancel()
			}
		}
		err := p.err
		r.mu.Unlock()
		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case joined, err == nil:
			return err
		}
		// Somebody else's pull failed, with another login or because it was not wanted any more.
	}
}

// beginPull starts one. The lock is held.
func (r *Runner) beginPull(key, image string, login containers.Login) *pull {
	ctx, cancel := context.WithCancel(r.ctx)
	p := &pull{login: login, cancel: cancel, ended: make(chan struct{}), err: context.Canceled}
	r.pulls[key] = p
	r.wg.Go(func() {
		err := error(&pullFailure{"the agent of the node has a fault; its log says more"})
		defer func() {
			cancel()
			r.mu.Lock()
			defer r.mu.Unlock()
			p.err = err
			delete(r.pulls, key)
			close(p.ended)
		}()
		r.guard("a pull", func() { err = r.runPull(ctx, p, image, login) })
	})
	return p
}

func (r *Runner) runPull(ctx context.Context, p *pull, image string, login containers.Login) error {
	select {
	case r.slots <- struct{}{}:
		defer func() { <-r.slots }()
	case <-ctx.Done():
		return ctx.Err()
	}
	var with *engine.Login
	if login != (containers.Login{}) {
		with = &engine.Login{Username: login.Username, Password: login.Password}
	}
	r.log.Info("an image is pulled", "image", image)
	for try := 0; ; try++ {
		daemon := r.o.DaemonStart()
		err := r.docker.Pull(ctx, image, with, func(now engine.Progress) { r.progress(p, now) })
		switch {
		case err == nil:
			r.log.Info("an image was pulled", "image", image)
			return nil
		case ctx.Err() != nil:
			return ctx.Err()
		case engine.IsUnreachable(err):
			return err
		}
		if _, gone := r.docker.Version(ctx); gone != nil {
			return gone
		}
		if !r.o.DaemonStart().Equal(daemon) {
			return errOtherDaemon
		}
		network := engine.IsTimeout(err) || badNetwork.MatchString(err.Error())
		reason := words(err)
		if engine.IsTimeout(err) { // Docker answers, so it is the registry that does not
			reason = "nothing came from the registry for too long"
		}
		if !network || try >= len(pullPauses) {
			return &pullFailure{reason}
		}
		r.log.Warn("the pull of an image broke off, it is tried again", "image", image, "error", err)
		if !r.o.Sleep(ctx, pullPauses[try]) {
			return ctx.Err()
		}
	}
}

// badNetwork knows, by the words of Docker and of Go, the failures after which another try can help. Docker has no status for them.
var badNetwork = regexp.MustCompile(`(?i)dial tcp|dial udp|i/o timeout|timed? ?out|deadline exceeded|connection (refused|reset|closed)|broken pipe|unexpected EOF|: EOF$|no such host|` +
	`name resolution|server misbehaving|network is unreachable|no route to host|too ?many ?requests|request canceled|(bad gateway|service unavailable|gateway time-?out)|` +
	`(status|status code|code):? ?(429|500|502|503|504)\b`)

func (r *Runner) progress(p *pull, now engine.Progress) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p.now = now
	if at := r.host.Now(); at.Sub(r.told) >= tellPull {
		r.told = at
		r.host.Changed()
	}
}
