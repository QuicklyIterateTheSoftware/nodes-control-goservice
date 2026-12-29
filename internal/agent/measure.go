package agent

import (
	"context"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/resources"
)

// measured are the current values of the machine, and nothing older. agent.mu guards them.
type measured struct {
	memory  *control.Memory
	cpu     *control.CPU
	load    *control.Load
	storage *resources.Storage
	at      time.Time // of memory, cpu and load
}

// resources are the values to send and show, once memory and processors were read.
func (m measured) resources() (control.Resources, bool) {
	if m.memory == nil || m.cpu == nil {
		return control.Resources{}, false
	}
	r := control.Resources{Memory: *m.memory, CPU: *m.cpu, Load: m.load, FileSystems: []control.FileSystem{}, UnmeasurableMountPoints: []string{}}
	if m.storage != nil {
		r.FileSystems, r.UnmeasurableMountPoints = m.storage.FileSystems, m.storage.Unmeasurable()
	}
	return r, true
}

// measure reads the machine until ctx ends, and writes the status often enough that `nodes-agent status` shows values of
// at most half a minute. It never waits for the control service.
func (a *agent) measure(ctx context.Context, m Measure) {
	told := map[string]bool{} // what was logged, once each
	once := func(key, message string, args ...any) {
		if !told[key] {
			told[key] = true
			a.o.Log.Warn(message, args...)
		}
	}
	often := func() {
		memory, err := m.Reader.Memory()
		if err != nil {
			once("memory", "the memory of the machine cannot be read", "error", err)
		}
		cpu, err2 := m.Reader.CPU()
		if err2 != nil {
			once("cpu", "the processors of the machine cannot be read", "error", err2)
		}
		var load control.Load
		if err2 == nil {
			load = m.Reader.Load()
		}
		a.mu.Lock()
		defer a.mu.Unlock()
		if err == nil && err2 == nil {
			a.measured.memory, a.measured.cpu, a.measured.load, a.measured.at = &memory, &cpu, &load, a.o.Now().UTC()
		} else {
			a.measured.memory, a.measured.cpu, a.measured.load = nil, nil, nil // only current values
		}
	}
	seldom := func() {
		storage, err := m.Reader.Storage()
		if err != nil {
			once("storage", "the file systems of the machine cannot be read", "error", err)
		}
		for _, p := range storage.Hidden {
			once("hidden "+p, "a file system is covered by another mount where the agent runs, so it is not measured", "mountPoint", p)
		}
		for p, failed := range storage.Failed {
			once("failed "+p, "a file system cannot be measured", "mountPoint", p, "error", failed)
		}
		a.mu.Lock()
		defer a.mu.Unlock()
		a.measured.storage = nil
		if err == nil {
			a.measured.storage = &storage
		}
	}
	often()
	seldom()
	a.writeStatus()
	quick, slow, write := time.NewTicker(m.Often), time.NewTicker(m.Seldom), time.NewTicker(m.Send)
	defer quick.Stop()
	defer slow.Stop()
	defer write.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-quick.C:
			often()
		case <-slow.C:
			seldom()
			a.writeStatus()
		case <-write.C:
			a.writeStatus()
		}
	}
}

// sendMeasured sends the current values every so often, each time in a call of its own. A failure is logged quietly:
// the next time sends what is current then.
func (a *agent) sendMeasured(ctx context.Context, every time.Duration) {
	failing := false
	ticks := time.NewTicker(every)
	defer ticks.Stop()
	for {
		a.mu.Lock()
		r, ok := a.measured.resources()
		a.mu.Unlock()
		if ok {
			err := a.client.Resources(ctx, r)
			if ctx.Err() != nil {
				return
			}
			switch {
			case err != nil && !failing:
				a.o.Log.Info("the measured resources did not arrive; they are sent again later", "error", err)
			case err != nil:
				a.o.Log.Debug("the measured resources did not arrive", "error", err)
			case failing:
				a.o.Log.Info("the measured resources arrive again")
			}
			failing = err != nil
		}
		select {
		case <-ctx.Done():
			return
		case <-ticks.C:
		}
	}
}
