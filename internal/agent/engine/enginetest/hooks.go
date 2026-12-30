package enginetest

import (
	"slices"
	"sync"
	"time"
)

// with calls do with a container that has to be there.
func (e *Engine) with(name string, do func(c *container)) {
	e.t.Helper()
	e.mu.Lock()
	defer e.mu.Unlock()
	c, err := e.find(name)
	if err != nil {
		e.t.Errorf("the fake Docker: %v", err)
		return
	}
	do(c)
}

// withRunning is for one that runs.
func (e *Engine) withRunning(name string, do func(c *container)) {
	e.t.Helper()
	e.with(name, func(c *container) {
		e.t.Helper()
		if !c.state.Running || c.state.Restarting {
			e.t.Errorf("the fake Docker: container %s is %s, not running", name, c.status())
			return
		}
		do(c)
	})
}

// Container is one by its ID or name; false when it is not there.
func (e *Engine) Container(name string) (Container, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	c, err := e.find(name)
	if err != nil {
		return Container{}, false
	}
	return c.view(), true
}

// Containers are all, the newest first.
func (e *Engine) Containers() []Container {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := []Container{}
	for _, c := range e.sorted() {
		out = append(out, c.view())
	}
	return out
}

func (c *container) view() Container {
	v := Container{ID: c.id, Name: c.name, Config: c.config, Body: c.body, State: c.state, RestartCount: c.restartCount}
	v.State.Status = c.status()
	v.Config.HostConfig.Mounts = slices.Clone(v.Config.HostConfig.Mounts)
	return v
}

// Exit ends a running container by itself. Its restart policy may start it again.
func (e *Engine) Exit(name string, code int) {
	e.t.Helper()
	e.withRunning(name, func(c *container) { e.end(c, code, true) })
}

// ExitIfRunning ends a running container by itself if it is still there, running, and not restarting.
// It returns whether the container was ended without failing the test otherwise. Its restart policy may start it again.
func (e *Engine) ExitIfRunning(name string, code int) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	c, err := e.find(name)
	if err != nil || !c.state.Running || c.state.Restarting {
		return false
	}
	e.end(c, code, true)
	return true
}

// OutOfMemory lets the kernel kill it.
func (e *Engine) OutOfMemory(name string) {
	e.t.Helper()
	e.withRunning(name, func(c *container) {
		c.state.OOMKilled = true
		e.tell(c, "oom")
		e.end(c, 137, true)
	})
}

// SetHealth is the result of its health check: healthy or unhealthy. Its image needs a HealthCheck.
func (e *Engine) SetHealth(name, health string) {
	e.t.Helper()
	e.withRunning(name, func(c *container) {
		if c.state.Health == "" {
			e.t.Errorf("the fake Docker: container %s has no health check", name)
			return
		}
		if c.state.Health != health {
			c.state.Health = health
			e.tell(c, "health_status: "+health)
		}
	})
}

// SetMemory is what it uses now, and how much of that is file cache which can be dropped. It stays over restarts. As with cgroup v2 a limit that
// the rest does not fit in kills it.
func (e *Engine) SetMemory(name string, usage, inactiveFile int64) {
	e.t.Helper()
	e.with(name, func(c *container) { c.usage, c.cache = usage, inactiveFile })
}

// SetTmpfs is how much of what it uses is in tmpfs. As in the kernel, the group counts that as "file", and not among the pages of files that it can drop.
func (e *Engine) SetTmpfs(name string, bytes int64) {
	e.t.Helper()
	e.with(name, func(c *container) { c.shared = bytes })
}

// SetUnwritten is how much of its file cache is not on disk yet.
func (e *Engine) SetUnwritten(name string, bytes int64) {
	e.t.Helper()
	e.with(name, func(c *container) { c.unwritten = bytes })
}

// HoldStats lets the next measurement of a container last until release is called.
func (e *Engine) HoldStats(name string) (release func()) {
	e.t.Helper()
	hold := make(chan struct{})
	e.with(name, func(c *container) { c.holdStats = hold })
	return sync.OnceFunc(func() { close(hold) })
}

// SetTTY gives it a terminal: its log is then one stream without frames.
func (e *Engine) SetTTY(name string, tty bool) {
	e.t.Helper()
	e.with(name, func(c *container) { c.tty = tty })
}

// SlowStop lets it take so long to end after a stop. Beyond the stop's timeout it is killed then.
func (e *Engine) SlowStop(name string, takes time.Duration) {
	e.t.Helper()
	e.with(name, func(c *container) { c.stopTakes = takes })
}

// Vanish removes a container behind the client's back, whether it runs or not. Its volumes stay.
func (e *Engine) Vanish(name string) {
	e.t.Helper()
	e.with(name, func(c *container) {
		if c.state.Running {
			e.end(c, 137, false)
		}
		e.drop(c)
	})
}

// HoldRemoval lets the next removal of a container last until release is called; meanwhile it is removing.
func (e *Engine) HoldRemoval(name string) (release func()) {
	e.t.Helper()
	hold := make(chan struct{})
	e.with(name, func(c *container) { c.hold = hold })
	return func() {
		e.mu.Lock()
		defer e.mu.Unlock()
		select {
		case <-hold:
		default:
			close(hold)
		}
	}
}

// HoldUpdate lets the next change of a container's limits last until release is called. As with the real one an inspect has the
// new limits already, though the kernel does not have them yet, a later change waits behind it, and it goes on when the caller is gone.
func (e *Engine) HoldUpdate(name string) (release func()) {
	e.t.Helper()
	hold := make(chan struct{})
	e.with(name, func(c *container) { c.holdUpdate = hold })
	return sync.OnceFunc(func() { close(hold) })
}

// SetWritten is how much it has written into its own layer.
func (e *Engine) SetWritten(name string, bytes int64) {
	e.t.Helper()
	e.with(name, func(c *container) { c.written = bytes })
}

// SetProcesses is what docker top says of it: rows with the columns that the caller asks for. Without it there is one process.
func (e *Engine) SetProcesses(name string, rows ...[]string) {
	e.t.Helper()
	e.with(name, func(c *container) { c.processes = rows })
}
