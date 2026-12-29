package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Container is one in the list.
type Container struct {
	ID string
	// Names are without the slash that the API puts before them.
	Names []string
	// Image is what it was created with, or the image's ID once that name went to another image.
	Image, ImageID string
	Labels         map[string]string
	// State is as State.Status, Status a sentence like "Up 3 minutes (healthy)".
	State, Status string
	Created       time.Time
	// Networks are the names and the IDs of those that it has, also when it does not run. One that was never started has only names.
	Networks []string
}

// Containers lists all, also those that do not run. Each label is "name" or "name=value"; a container has to have all of them.
func (c *Client) Containers(ctx context.Context, labels ...string) ([]Container, error) {
	query := url.Values{"all": {"1"}}
	if len(labels) > 0 {
		query.Set("filters", filters(map[string][]string{"label": labels}))
	}
	var list []struct {
		ID             string `json:"Id"`
		Names          []string
		Image, ImageID string
		Labels         map[string]string
		State, Status  string
		Created        int64
		HostConfig     struct{ NetworkMode string }

		NetworkSettings struct {
			Networks map[string]struct{ NetworkID string }
		}
	}
	if _, err := c.call(ctx, c.within(callTimeout), request{op: "list containers", method: http.MethodGet, path: "/containers/json", query: query}, maxList, &list); err != nil {
		return nil, err
	}
	out := make([]Container, 0, len(list))
	for _, l := range list {
		for i := range l.Names {
			l.Names[i] = strings.TrimPrefix(l.Names[i], "/")
		}
		networks := []string{l.HostConfig.NetworkMode}
		for name, n := range l.NetworkSettings.Networks {
			networks = append(networks, name, n.NetworkID)
		}
		slices.Sort(networks)
		networks = slices.DeleteFunc(slices.Compact(networks), func(n string) bool { return n == "" })
		out = append(out, Container{ID: l.ID, Networks: networks, Names: l.Names, Image: l.Image, ImageID: l.ImageID, Labels: l.Labels,
			State: l.State, Status: l.Status, Created: time.Unix(l.Created, 0).UTC()})
	}
	return out, nil
}

// The states of a container.
const (
	StateCreated    = "created"
	StateRunning    = "running"
	StatePaused     = "paused"
	StateRestarting = "restarting"
	StateRemoving   = "removing"
	StateExited     = "exited"
	// StateDead: its removal failed halfway. It can only be removed again.
	StateDead = "dead"
)

// State is that of a container.
type State struct {
	// Status is one of the State constants.
	Status string
	// Running is also true for one that is paused, or waits for its next restart.
	Running, Paused, Restarting, Dead bool
	// OOMKilled: the kernel killed one of its processes for memory, not always the first one. A start clears it.
	OOMKilled bool
	// ExitCode is that of the last end, and 0 while it runs. 255 when Docker did not see the end, as after a crash of the machine.
	ExitCode int
	// Error is why the last start failed.
	Error string
	// StartedAt is zero when it never ran. FinishedAt stays that of the run before while it runs. When Docker did not see the end,
	// FinishedAt is the time at which it found out: AFTER its own start.
	StartedAt, FinishedAt time.Time
	// Health is starting, healthy or unhealthy; "" without a health check. It only counts while it runs: Docker sets it to unhealthy at the end.
	Health string
}

// Details is what Docker knows of one container.
type Details struct {
	ID, Name string
	Created  time.Time
	// Image is what it was created with, ImageID what that was then.
	Image, ImageID string
	Labels         map[string]string
	TTY            bool
	State          State
	// RestartCount is how often the restart policy started it again since the last start by hand.
	RestartCount       int
	Memory, MemorySwap int64
	NetworkMode        string
	Restart            RestartPolicy
	Mounts             []MountPoint
	// Raw is the whole document. It has the environment.
	Raw json.RawMessage
}

// String leaves out Raw.
func (d Details) String() string { return "container " + d.ID }

// GoString too.
func (d Details) GoString() string { return d.String() }

// MountPoint is something mounted into a container.
type MountPoint struct {
	// Type is volume, bind, tmpfs or others; Name is a volume's.
	Type, Name, Source, Destination string
	RW                              bool
}

// Inspect reads one container, by its ID or name.
func (c *Client) Inspect(ctx context.Context, id string) (Details, error) {
	const op = "inspect container"
	if err := checkName(op, id); err != nil {
		return Details{}, err
	}
	var raw json.RawMessage
	if _, err := c.call(ctx, c.within(callTimeout), request{op: op, method: http.MethodGet, path: "/containers/" + id + "/json"}, maxInspect, &raw); err != nil {
		return Details{}, err
	}
	d, err := parseDetails(raw)
	if err != nil {
		return Details{}, c.unread(ctx, op, err)
	}
	return d, nil
}

// WrittenBytes is what a container has written into its own layer, not into volumes; -1 when Docker does not know it. Docker may have to read the whole layer for it.
func (c *Client) WrittenBytes(ctx context.Context, id string) (int64, error) {
	const op = "measure container"
	if err := checkName(op, id); err != nil {
		return -1, err
	}
	var doc struct{ SizeRw *int64 }
	if _, err := c.call(ctx, c.within(workTimeout), request{op: op, method: http.MethodGet, path: "/containers/" + id + "/json", query: url.Values{"size": {"1"}}}, maxInspect, &doc); err != nil {
		return -1, err
	}
	if doc.SizeRw == nil || *doc.SizeRw < 0 {
		return -1, nil
	}
	return *doc.SizeRw, nil
}

func parseDetails(raw json.RawMessage) (Details, error) {
	var doc struct {
		ID           string `json:"Id"`
		Name         string
		Created      moment
		Image        string
		RestartCount int
		State        struct {
			Status                                       string
			Running, Paused, Restarting, OOMKilled, Dead bool
			ExitCode                                     int
			Error                                        string
			StartedAt, FinishedAt                        moment
			Health                                       *struct{ Status string }
		}
		Config struct {
			Image  string
			Labels map[string]string
			Tty    bool
		}
		HostConfig struct {
			Memory, MemorySwap int64
			NetworkMode        string
			RestartPolicy      RestartPolicy
		}
		Mounts []MountPoint
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return Details{}, err
	}
	s := doc.State
	d := Details{ID: doc.ID, Name: strings.TrimPrefix(doc.Name, "/"), Created: doc.Created.Time, Image: doc.Config.Image, ImageID: doc.Image,
		Labels: doc.Config.Labels, TTY: doc.Config.Tty, RestartCount: doc.RestartCount,
		State: State{Status: s.Status, Running: s.Running, Paused: s.Paused, Restarting: s.Restarting, Dead: s.Dead, OOMKilled: s.OOMKilled,
			ExitCode: s.ExitCode, Error: s.Error, StartedAt: s.StartedAt.Time, FinishedAt: s.FinishedAt.Time},
		Memory: doc.HostConfig.Memory, MemorySwap: doc.HostConfig.MemorySwap, NetworkMode: doc.HostConfig.NetworkMode,
		Restart: doc.HostConfig.RestartPolicy, Mounts: doc.Mounts, Raw: raw}
	if s.Health != nil && s.Health.Status != "none" {
		d.State.Health = s.Health.Status
	}
	return d, nil
}

// Start starts a container. started is false when it runs already.
//
// A 404 may be about its network or the subpath of a volume: Docker looks for these only now. A 400 is a program that cannot be
// executed. The container stays there after a failure, as created or exited with State.Error.
func (c *Client) Start(ctx context.Context, id string) (started bool, err error) {
	const op = "start container"
	if err := checkName(op, id); err != nil {
		return false, err
	}
	return c.call(ctx, c.within(workTimeout), request{op: op, method: http.MethodPost, path: "/containers/" + id + "/start"}, 0, nil)
}

// Stop asks a container to end, and kills it after the timeout, which counts in whole seconds. stopped is false when it did not run. Docker goes on with
// it when ctx ends. A restart policy does not start it again, except "always" when the daemon starts.
func (c *Client) Stop(ctx context.Context, id string, timeout time.Duration) (stopped bool, err error) {
	const op = "stop container"
	if err := checkName(op, id); err != nil {
		return false, err
	}
	seconds := int(math.Ceil(max(timeout, 0).Seconds()))
	query := url.Values{"t": {strconv.Itoa(seconds)}}
	return c.call(ctx, time.Duration(seconds)*time.Second+c.within(stopExtra), request{op: op, method: http.MethodPost, path: "/containers/" + id + "/stop", query: query}, 0, nil)
}

// Removal says how to remove a container.
type Removal struct {
	// Force kills it when it runs; without it that is a 409.
	Force bool
	// AnonymousVolumes removes those too that Docker made for VOLUME lines of the image. Volumes with a name always stay.
	AnonymousVolumes bool
}

// Remove removes a container.
func (c *Client) Remove(ctx context.Context, id string, how Removal) error {
	const op = "remove container"
	if err := checkName(op, id); err != nil {
		return err
	}
	query := url.Values{}
	if how.Force {
		query.Set("force", "1")
	}
	if how.AnonymousVolumes {
		query.Set("v", "1")
	}
	_, err := c.call(ctx, c.within(workTimeout), request{op: op, method: http.MethodDelete, path: "/containers/" + id, query: query}, 0, nil)
	return err
}

// UpdateMemory changes the limits of a container, while it runs too. Both are always given: Docker refuses a memory above the swap limit
// that is set. The warnings are Docker's, such as that the kernel has no limit for swap.
//
// With cgroup v2 a limit below what is used now is taken: the kernel reclaims what it can, and kills a process when that is not enough. Look at
// Stats before (nodes-69). With v1 it is refused.
func (c *Client) UpdateMemory(ctx context.Context, id string, memory, memorySwap int64) (warnings []string, err error) {
	const op = "update container"
	if err := checkName(op, id); err != nil {
		return nil, err
	}
	if memory <= 0 || memorySwap <= 0 {
		// 0 would be "leave it" to Docker.
		return nil, &Error{Op: op, Message: fmt.Sprintf("%d and %d are not limits", memory, memorySwap)}
	}
	var out struct{ Warnings []string }
	// No RestartPolicy in it: that leaves it as it is.
	body := map[string]int64{"Memory": memory, "MemorySwap": memorySwap}
	_, err = c.call(ctx, c.within(callTimeout), request{op: op, method: http.MethodPost, path: "/containers/" + id + "/update", body: body}, maxInspect, &out)
	return out.Warnings, err
}

// Rename gives a container another name, also while it runs. 409: that name is taken.
func (c *Client) Rename(ctx context.Context, id, name string) error {
	const op = "rename container"
	if err := checkName(op, id); err != nil {
		return err
	}
	if err := checkName(op, name); err != nil {
		return err
	}
	_, err := c.call(ctx, c.within(callTimeout), request{op: op, method: http.MethodPost, path: "/containers/" + id + "/rename", query: url.Values{"name": {name}}}, 0, nil)
	return err
}

// Top lists the processes of a running container: the machine's ps with these columns, such as "pid,ppid,args", of which only the last may have spaces in it.
// A row has as many fields as there are columns. An argument of a process may be a secret: show none.
func (c *Client) Top(ctx context.Context, id, columns string) ([][]string, error) {
	const op = "list processes"
	if err := checkName(op, id); err != nil {
		return nil, err
	}
	var doc struct{ Titles, Processes json.RawMessage }
	if _, err := c.call(ctx, c.within(callTimeout), request{op: op, method: http.MethodGet, path: "/containers/" + id + "/top", query: url.Values{"ps_args": {"-eo " + columns}}}, maxInspect, &doc); err != nil {
		return nil, err
	}
	var titles []string
	var rows [][]string
	if json.Unmarshal(doc.Titles, &titles) != nil || json.Unmarshal(doc.Processes, &rows) != nil || len(titles) != strings.Count(columns, ",")+1 {
		return nil, &Error{Op: op, Message: "the answer cannot be understood"}
	}
	for _, row := range rows {
		if len(row) != len(titles) {
			return nil, &Error{Op: op, Message: "the answer cannot be understood"}
		}
	}
	return rows, nil
}
