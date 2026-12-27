package relays

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/statefile"
	"qits.wohlben.eu/nodes-control-goservice/internal/relay/wire"
)

// made is what a relay is made as. The one that worked last is kept whole: a new agent may have another program, or another container for the same one.
type made struct {
	Program string `json:"program"` // its hash
	// Spec is without its name, image, network and the place for its status, which are found anew each time.
	Spec engine.Spec `json:"spec"`
}

func (m *made) id() string {
	raw, _ := json.Marshal(m)
	return hash(raw)
}

// key is the label of the container: another one means another container.
func (m *made) key(network string, places []string) string {
	return hash(fmt.Appendln(nil, m.id(), network, places))
}

// spec is the container. It has one right at its start, for the interface of its own that the program makes, and the program gives that up at once. What
// it is for is only data: the socket, a list, and a place to say how it does.
func (l *Loop) spec() engine.Spec {
	mount := func(from, to string, readOnly bool) engine.Mount {
		return engine.Mount{Directory: from, Target: to, ReadOnly: readOnly}
	}
	return engine.Spec{
		Entrypoint: []string{"/" + programName},
		Memory:     memory, MemorySwap: memory,
		Mounts: []engine.Mount{
			mount(filepath.Dir(agent.RelaySocket(l.host.AgentStateDir())), wire.SocketDir, true),
			mount(l.shareDir(), wire.ShareDir, true),
		},
		Devices:     []engine.Device{{PathOnHost: "/dev/net/tun", PathInContainer: "/dev/net/tun", CgroupPermissions: "rw"}},
		Restart:     engine.RestartPolicy{Name: "unless-stopped"},
		CapDrop:     []string{"ALL"},
		CapAdd:      []string{"NET_ADMIN"},
		SecurityOpt: []string{"no-new-privileges"},
		ReadOnly:    true,
		// The log of the connections stays on this node, and may not fill it.
		Log: &engine.LogConfig{Type: "json-file", Config: map[string]string{"max-size": "10m", "max-file": "3"}},
	}
}

// make creates the container, which does not run yet.
func (l *Loop) make(ctx context.Context, w *control.SharedNetwork, n engine.Network, want *made, key string, others []engine.Container, now time.Time) (*engine.Container, error) {
	id, err := l.imageOf(ctx, want.Program)
	if err != nil {
		return nil, err
	}
	if len(others) > 0 {
		// Only one that takes the place of a relay that worked can be worse than it.
		next, was := *l.notes, others[0]
		next.Judged = was.State == engine.StateRunning && now.Sub(l.status(was.Labels[labelRelay]).Worked) < lately
		if next.Judged != l.notes.Judged {
			if err := l.write(next); err != nil {
				return nil, err
			}
		}
	}
	if err := os.MkdirAll(l.statusDir(key), 0o700); err != nil {
		return nil, err
	}
	spec := want.Spec
	spec.Name, spec.Image, spec.NetworkMode, spec.Labels = "nodes-relay-"+w.Network+"-"+short(key), id, n.ID, map[string]string{labelRelay: key}
	spec.Mounts = append(slices.Clone(spec.Mounts), engine.Mount{Directory: l.statusDir(key), Target: wire.StatusDir})
	l.proving = proving{}
	container, _, err := l.docker.Create(ctx, spec)
	if err != nil {
		return nil, err
	}
	l.log.Info("a new relay", "container", container, "network", w.Network, "program", short(want.Program), "image", id)
	return &engine.Container{ID: container, State: engine.StateCreated}, nil
}

// imageOf is the image of a program, made anew when somebody has removed it.
func (l *Loop) imageOf(ctx context.Context, program string) (string, error) {
	if id := l.notes.Images[program]; id != "" {
		_, err := l.docker.Image(ctx, id)
		if err == nil {
			return id, nil
		}
		if !engine.IsNotFound(err) {
			return "", err
		}
	}
	raw, err := l.program(program)
	if err != nil {
		return "", err
	}
	tar, err := image(raw)
	if err != nil {
		return "", err
	}
	id, err := l.docker.Import(ctx, tar, "LABEL "+labelRelay+"="+program)
	if err != nil {
		return "", err
	}
	next := *l.notes
	next.Images = map[string]string{program: id}
	for p, other := range l.notes.Images {
		if p != program {
			next.Images[p] = other
		}
	}
	return id, l.write(next)
}

// proving is a relay that has not worked yet.
type proving struct {
	container string
	socket    string
	since     time.Time
}

// judge looks at a relay that runs.
func (l *Loop) judge(ctx context.Context, m *made, c engine.Container, st wire.Status, socket string, services int, now time.Time) (string, error) {
	if !st.Worked.IsZero() {
		if err := l.good(ctx, m); err != nil {
			return "", err
		}
		if now.Sub(st.Worked) > lately || !st.Check.IsValid() {
			return "", errors.New("it worked before and reaches no service now: " + cmp.Or(st.Problem, "it says nothing any more"))
		}
		return fmt.Sprintf("works: %d services, and %s was reached through it", st.Services, st.Check), nil
	}
	line := "it has not reached a service yet: " + st.Problem
	switch {
	case services == 0:
		return "the network has no service yet", nil
	case socket == "":
		l.proving = proving{}
		return "it waits for the agent of the network", nil
	}
	// A new socket is a new start of the agent beside it, which is no fault of the relay.
	if p := l.proving; p.container != c.ID || p.socket != socket {
		l.proving, l.nextLook = proving{c.ID, socket, now}, now.Add(lookSoon)
		return line, nil
	}
	if now.Sub(l.proving.since) < prove {
		l.nextLook = now.Add(lookSoon)
		return line, nil
	}
	if !l.notes.Judged || l.notes.Good == nil || l.notes.Good.id() == m.id() {
		return line, nil
	}
	l.log.Error("a new relay reaches no service: the last one that did comes back, and this one is not tried again", "program", short(m.Program), "state", c.State, "problem", st.Problem)
	next := *l.notes
	next.Bad = m.id()
	if err := l.write(next); err != nil {
		return "", err
	}
	l.nextLook = now
	return "a new one did not work, the last one comes back", nil
}

// good keeps what has worked, and forgets the one before. The program is on the disk before the notes name it.
func (l *Loop) good(ctx context.Context, m *made) error {
	if l.notes.Good != nil && l.notes.Good.id() == m.id() {
		return nil
	}
	raw, err := l.program(m.Program)
	if err != nil {
		return err
	}
	if err := statefile.Write(l.kept(m.Program), raw); err != nil {
		return err
	}
	next := *l.notes
	next.Good, next.Images = m, map[string]string{m.Program: l.notes.Images[m.Program]}
	old := l.notes.Images
	if err := l.write(next); err != nil {
		return err
	}
	l.log.Info("the relay works", "program", short(m.Program))
	for p, id := range old {
		if p != m.Program {
			if err := l.docker.RemoveImage(ctx, id); err != nil && !engine.IsNotFound(err) {
				l.log.Warn("the image of an old relay stays", "image", id, "error", err)
			}
		}
	}
	files, _ := os.ReadDir(filepath.Dir(l.kept(m.Program)))
	for _, f := range files {
		if f.Name() != m.Program {
			_ = os.Remove(l.kept(f.Name()))
		}
	}
	return nil
}

const (
	notesVersion = 1
	maxNotes     = 1 << 20
)

// notes are what has to outlast this process.
type notes struct {
	Version int `json:"version"`
	// Good is what worked last, nil when nothing ever did.
	Good *made `json:"good"`
	// Bad is the id of one that did not work here, though Good did right before.
	Bad string `json:"bad"`
	// Judged: the present container took the place of one that worked, so it has to work, too.
	Judged bool `json:"judged"`
	// Images are the IDs of Docker's images, by the hash of the program.
	Images map[string]string `json:"images"`
}

func notesFile(dir string) string { return filepath.Join(dir, "notes.json") }

// loadNotes reads them. Without them, or with ones that cannot be read, nothing is known to have worked: the relay of this agent is made then.
func loadNotes(dir string) (*notes, error) {
	raw, err := statefile.Read(notesFile(dir), maxNotes)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	n := &notes{}
	if err != nil || json.Unmarshal(raw, n) != nil || n.Version != notesVersion {
		n = &notes{Version: notesVersion}
	}
	return n, nil
}

// write puts them on the disk. After an error they are as before.
func (l *Loop) write(next notes) error {
	raw, err := json.Marshal(next)
	if err == nil {
		err = statefile.Write(notesFile(l.dir), raw)
	}
	if err == nil {
		l.notes = &next
	}
	return err
}
